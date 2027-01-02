package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshaccess"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// guestsTime is how long pve guests reads for. It asks each director, and
// then reads the config of each guest.
const guestsTime = 60 * time.Second

// maxStateBytes is the most bytes of a create-env state that pve guests
// reads.
const maxStateBytes = 1 << 20

// pveGuestsDeps are what pve guests reads from: the bloc's Proxmox VE with
// the name of the token it uses, what marks a guest as the bloc's, the
// --bloc flag, the bloc the host resolves without one, the clock, and how
// long it may read.
type pveGuestsDeps struct {
	open     func(bloc string) (leftover.Getter, string, error)
	identity func(ctx context.Context, bloc string) (guests.Identity, error)
	flagBloc func() string
	resolve  func() string
	now      func() time.Time
	limit    time.Duration
}

// hostGuestsDeps reads Proxmox VE with the bloc's own config, and the
// bloc's directors through the genesis on PATH.
func hostGuestsDeps() pveGuestsDeps {
	return pveGuestsDeps{
		open: openBlocPVE,
		identity: func(ctx context.Context, bloc string) (guests.Identity, error) {
			path, err := hostGenesis(ctx)
			if err != nil {
				return guests.Identity{}, err
			}

			id, err := readGuestIdentity(ctx, bloc, boshinventory.HostDeploymentsDir(), boshinventory.GenesisReader{Path: path},
				jobexec.MgmtPending(config.StateHome()))
			id.MACs = hostMACs()

			return id, err
		},
		flagBloc: func() string { return viper.GetString("bloc") },
		resolve:  inventoryBloc,
		now:      time.Now,
		limit:    guestsTime,
	}
}

// openBlocPVE is a client for the bloc's Proxmox VE, and the name of the
// token or the user it logs in with.
func openBlocPVE(bloc string) (leftover.Getter, string, error) {
	cfg, err := config.LoadWithParams("", bloc)
	if err != nil {
		return nil, "", fmt.Errorf("load the bloc's config: %w", err)
	}

	g, err := leftover.Dial(cfg)
	if err != nil {
		return nil, "", fmt.Errorf("open Proxmox VE: %w", err)
	}

	if cfg.AuthToken != "" {
		return g, cfg.AuthToken, nil
	}

	return g, cfg.Username, nil
}

// readGuestIdentity reads what marks a guest as bloc's from the
// repositories under root. A deployed director gives its own UUID. The
// director of the mgmt env is made by create-env, which marks that one VM
// with the ID in its state file.
func readGuestIdentity(ctx context.Context, bloc, root string, r boshinventory.ExodusReader,
	pending func(dir, env string) bool,
) (guests.Identity, error) {
	found, unread, err := boshaccess.ReadUUIDs(ctx, boshaccess.Options{
		DeploymentsDir: root, Reader: r, Keep: blocEnvs(bloc), Pending: pending,
	})
	if err != nil {
		return guests.Identity{}, fmt.Errorf("read the bloc's directors: %w", err)
	}

	id := guests.Identity{Bloc: bloc, Unread: unread}
	for _, d := range found {
		id.Directors = append(id.Directors, guests.Director{Name: d.Name, UUID: d.UUID})
	}

	mgmt := bloc + blocenv.MgmtSuffix

	envs, err := boshinventory.DirectorEnvs(root, func(env string) bool { return env == mgmt })
	if err != nil {
		return guests.Identity{}, fmt.Errorf("list the bloc's directors: %w", err)
	}

	for _, e := range envs {
		if uuid := createEnvID(e.Dir, e.Name); uuid != "" {
			id.CreateEnv = append(id.CreateEnv, guests.Director{Name: e.Name, UUID: uuid})
		} else if !slices.Contains(id.Unread, e.Name) {
			id.Unread = append(id.Unread, e.Name)
		}
	}

	slices.Sort(id.Unread)

	return id, nil
}

// createEnvID is the director ID in the create-env state that Genesis keeps
// for env in the repository at dir, or nothing when it keeps none there or
// the state can't be read.
func createEnvID(dir, env string) string {
	for _, ext := range []string{".json", ".yml"} {
		f, err := os.OpenInRoot(dir, filepath.Join(".genesis", "manifests", env+"-state"+ext))
		if err != nil {
			continue
		}

		raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes))
		_ = f.Close()

		if err != nil {
			continue
		}

		if st, err := leftover.ParseState(raw); err == nil && st.DirectorID != "" {
			return st.DirectorID
		}
	}

	return ""
}

// hostMACs are the addresses of this host's network cards, in lower case.
func hostMACs() []string {
	cards, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var out []string

	for _, c := range cards {
		if len(c.HardwareAddr) > 0 {
			out = append(out, c.HardwareAddr.String())
		}
	}

	return out
}

// newPVEGuestsCmd creates the pve guests command.
func newPVEGuestsCmd(deps pveGuestsDeps) *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "guests [bloc]",
		Short: "List the bloc's own VMs as Proxmox VE sees them, and their recent work",
		Long: `Print, as one line of JSON, each VM and template on Proxmox VE that is the
bloc's own, with its state, node, CPU, memory, disks, and tags, and what
Proxmox VE did to it lately. It reads and changes nothing else.

A cluster can hold other blocs, and the bloc's token may see them all. A
guest is the bloc's own when its tags carry the UUID of one of the bloc's
directors, or when ocfp made it for the bloc and it is the bastion this
command runs on or the artifacts VM beside it. A guest that only looks like
the bloc's is counted under "unclear" and not named, and any other guest is
neither.

"directorsUnread" names each director that could not say which guests are
its own, and "everyGuest" and "everyTask" say whether the token may see all
of them, so nobody takes a partial list for the whole.

The output and the errors never hold a token, or what Proxmox VE said of
work that failed. The command writes no log file. When the guests cannot be
read, it writes nothing to stdout and a line with a code, such as
PVE_UNREACHABLE, to stderr, and exits 2.`,
		Example: `  ocfp pve guests
  ocfp pve guests lab --output json`,
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPVEGuests(cmd, deps, output, args)
		},
	}

	cmd.Flags().StringVar(&output, "output", "json", "output format: json")

	return cmd
}

func runPVEGuests(cmd *cobra.Command, deps pveGuestsDeps, output string, args []string) error {
	if output != "json" {
		return fmt.Errorf("pve guests: %w: %q (want json)", errBoshOutput, output)
	}

	bloc, err := accessBloc(args, deps.flagBloc, deps.resolve)
	if err != nil {
		return fmt.Errorf("pve guests: %w", err)
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), deps.limit)
	defer cancel()

	got, err := readPVEGuests(ctx, deps, bloc)
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "pve guests: %v\n", err)

		return &ExitError{Code: 2, Err: err}
	}

	b, err := json.Marshal(got)
	if err != nil {
		return fmt.Errorf("pve guests: encode the answer: %w", err)
	}

	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))

	return err
}

// readPVEGuests reads the bloc's guests. Its error is a *guests.Error,
// whose text repeats nothing of the config or of the server.
func readPVEGuests(ctx context.Context, deps pveGuestsDeps, bloc string) (guests.Result, error) {
	g, user, err := deps.open(bloc)
	if err != nil {
		return guests.Result{}, &guests.Error{Code: guests.CodeConfigMissing}
	}

	id, err := deps.identity(ctx, bloc)
	if err != nil {
		return guests.Result{}, &guests.Error{Code: guests.CodeBlocUnreadable}
	}

	got, err := guests.Read(ctx, g, id, user, deps.now())
	if err != nil {
		var coded *guests.Error
		if errors.As(err, &coded) {
			return guests.Result{}, coded
		}

		return guests.Result{}, &guests.Error{Code: guests.CodeReadFailed}
	}

	return got, nil
}
