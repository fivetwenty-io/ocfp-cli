package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestid"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// guestsTime is how long pve guests reads for. It asks each director, and
// then reads the config of each guest.
const guestsTime = 60 * time.Second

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

			id, err := guestid.Read(ctx, bloc, boshinventory.HostDeploymentsDir(), boshinventory.GenesisReader{Path: path},
				jobexec.MgmtPending(config.StateHome()))
			id.MACs = guestid.HostMACs()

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

	return g, guestid.Login(cfg), nil
}

// newPVEGuestsCmd creates the pve guests command.
func newPVEGuestsCmd(deps pveGuestsDeps) *cobra.Command {
	var (
		output string
		nodes  bool
	)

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

With --nodes the line also has "nodes", which lists each node of the
cluster and whether it is online. How busy a node is stands there only for
one that holds guests of the bloc. The member is null when the nodes could
not be read.

The output and the errors never hold a token, or what Proxmox VE said of
work that failed. The command writes no log file. When the guests cannot be
read, it writes nothing to stdout and a line with a code, such as
PVE_UNREACHABLE, to stderr, and exits 2.`,
		Example: `  ocfp pve guests
  ocfp pve guests lab --output json
  ocfp pve guests lab --nodes`,
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPVEGuests(cmd, deps, output, nodes, args)
		},
	}

	cmd.Flags().StringVar(&output, "output", "json", "output format: json")
	cmd.Flags().BoolVar(&nodes, "nodes", false, "also list the nodes of the cluster")

	return cmd
}

func runPVEGuests(cmd *cobra.Command, deps pveGuestsDeps, output string, nodes bool, args []string) error {
	if output != "json" {
		return fmt.Errorf("pve guests: %w: %q (want json)", errBoshOutput, output)
	}

	bloc, err := accessBloc(args, deps.flagBloc, deps.resolve)
	if err != nil {
		return fmt.Errorf("pve guests: %w", err)
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), deps.limit)
	defer cancel()

	got, err := readPVEGuests(ctx, deps, bloc, nodes)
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

// withNodes is the answer that also lists the nodes of the cluster. They are
// null when they could not be read.
type withNodes struct {
	guests.Result

	Nodes []guests.Node `json:"nodes"`
}

// readPVEGuests reads the bloc's guests, and the cluster's nodes when nodes
// is set. Without it the answer has no member for them, because a reader may
// refuse one that it doesn't know. Its error holds a *guests.Error and starts
// with its code. The text repeats nothing of the server, and of the config
// at most the path of a CA file that can't be used.
func readPVEGuests(ctx context.Context, deps pveGuestsDeps, bloc string, nodes bool) (any, error) {
	g, user, err := deps.open(bloc)
	if err != nil {
		return nil, openFailed(err)
	}

	id, err := deps.identity(ctx, bloc)
	if err != nil {
		return nil, &guests.Error{Code: guests.CodeBlocUnreadable}
	}

	got, err := guests.Read(ctx, g, id, user, deps.now())
	if err != nil {
		var coded *guests.Error
		if errors.As(err, &coded) {
			return nil, coded
		}

		return nil, &guests.Error{Code: guests.CodeReadFailed}
	}

	if !nodes {
		return got, nil
	}

	out := withNodes{Result: got}

	// The guests are an answer without the nodes.
	out.Nodes, err = guests.ReadNodes(ctx, g, got.Guests)
	if err != nil {
		out.Nodes = nil
	}

	return out, nil
}

// openFailed is the failure to open the bloc's Proxmox VE. A CA file that
// can't be used is a reason that the code alone doesn't tell.
func openFailed(err error) error {
	missing := &guests.Error{Code: guests.CodeConfigMissing}
	if why := cafile.Reason(err); why != "" {
		return fmt.Errorf("%w; %s", missing, why)
	}

	return missing
}
