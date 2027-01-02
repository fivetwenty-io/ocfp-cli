package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestid"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestpower"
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
		also   pveGuestsAlso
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

With --move and the VMID of one of the bloc's guests, the line has "nodes"
and also "move", which says what holds that guest on its node, or else which
of the other nodes it can go to and what rules out the rest. The member is
null when that could not be read or the guest is not the bloc's. This is a
read too, and it moves nothing.

With --backups and the VMID of the artifacts VM, the line has "backups",
which says whether a backup of it runs, how the last one went that the
bloc's token asked for, which backups there are, and which storages may take
another. The member is null for any other guest, and when this one could not
be read.

The output and the errors never hold a token, or what Proxmox VE said of
work that failed. The command writes no log file. When the guests cannot be
read, it writes nothing to stdout and a line with a code, such as
PVE_UNREACHABLE, to stderr, and exits 2.`,
		Example: `  ocfp pve guests
  ocfp pve guests lab --output json
  ocfp pve guests lab --nodes
  ocfp pve guests lab --move 3201
  ocfp pve guests lab --backups 101`,
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPVEGuests(cmd, deps, output, also, args)
		},
	}

	cmd.Flags().StringVar(&output, "output", "json", "output format: json")
	cmd.Flags().BoolVar(&also.nodes, "nodes", false, "also list the nodes of the cluster")
	cmd.Flags().IntVar(&also.move, "move", 0, "also list the nodes, and say where the guest with this VMID can go")
	cmd.Flags().IntVar(&also.backups, "backups", 0, "also tell of the backups of the artifacts VM, which has this VMID")

	return cmd
}

func runPVEGuests(cmd *cobra.Command, deps pveGuestsDeps, output string, also pveGuestsAlso, args []string) error {
	if output != "json" {
		return fmt.Errorf("pve guests: %w: %q (want json)", errBoshOutput, output)
	}

	bloc, err := accessBloc(args, deps.flagBloc, deps.resolve)
	if err != nil {
		return fmt.Errorf("pve guests: %w", err)
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), deps.limit)
	defer cancel()

	got, err := readPVEGuests(ctx, deps, bloc, also)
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

// pveGuestsAlso is what pve guests reads beside the guests. move and backups
// are the VMID of the guest that each asks about, and 0 when none does.
type pveGuestsAlso struct {
	nodes         bool
	move, backups int
}

// pveGuestsAnswer is the guests and what was asked for beside them. A member
// that wasn't asked for isn't there, and one that could not be read, or
// whose guest is not the bloc's, points to a null.
type pveGuestsAnswer struct {
	guests.Result

	Nodes   *[]guests.Node   `json:"nodes,omitempty"`
	Move    **guests.Move    `json:"move,omitempty"`
	Backups **guests.Backups `json:"backups,omitempty"`
}

// readPVEGuests reads the bloc's guests and what also asks for. The answer
// has no member for what it doesn't ask for, because a reader may refuse one
// that it doesn't know. Its error holds a *guests.Error and starts with its
// code. The text repeats nothing of the server, and of the config at most
// the path of a CA file that can't be used.
func readPVEGuests(ctx context.Context, deps pveGuestsDeps, bloc string, also pveGuestsAlso) (any, error) {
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

	out := pveGuestsAnswer{Result: got}

	if also.nodes || also.move != 0 {
		// The guests are an answer without the nodes.
		nodes, err := guests.ReadNodes(ctx, g, got.Guests)
		if err != nil {
			nodes = nil
		}

		out.Nodes = &nodes
	}

	if also.move != 0 {
		out.Move = new(readMove(ctx, g, got.Guests, also.move))
	}

	if also.backups != 0 {
		out.Backups = new(readBackups(ctx, g, got, user, also.backups))
	}

	return out, nil
}

// readBackups is what is known of the backups of the guest vmid in got, or
// nil when nobody knows.
func readBackups(ctx context.Context, g leftover.Getter, got guests.Result, user string, vmid int) *guests.Backups {
	i := slices.IndexFunc(got.Guests, func(g guests.Guest) bool { return g.VMID == vmid })
	if i < 0 || guestpower.Refusal(got.Guests[i].Kind, guestpower.Backup) != "" {
		return nil
	}

	out, err := guests.ReadBackups(ctx, g, got.Bloc, user, got.Guests[i])
	if err != nil {
		return nil
	}

	return &out
}

// readMove is where the guest vmid among own can go, or nil when nobody
// knows.
func readMove(ctx context.Context, g leftover.Getter, own []guests.Guest, vmid int) *guests.Move {
	i := slices.IndexFunc(own, func(g guests.Guest) bool { return g.VMID == vmid })
	if i < 0 {
		return nil
	}

	if guestpower.Refusal(own[i].Kind, guestpower.Migrate) != "" {
		return &guests.Move{VMID: vmid, Held: guests.HeldProtected, Targets: []guests.Target{}}
	}

	move, err := guests.ReadMove(ctx, g, own[i], "")
	if err != nil {
		return nil
	}

	return &move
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
