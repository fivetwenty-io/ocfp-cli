package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// errUpgradeNeedsFrom refuses an upgrade that names no directory.
var errUpgradeNeedsFrom = errors.New("upgrade needs --from with the directory that holds the release's files")

func newWorkerUpgradeCmd() *cobra.Command {
	var (
		asJSON bool
		from   string
	)

	cmd := &cobra.Command{
		Use:   "upgrade --from DIR",
		Short: "Replace the enrolled bloc worker with a newer release (root)",
		Long: `Replace the enrolled bloc worker with a newer release.

Upgrade runs as root on the bastion. It reads the release from a directory
that holds the release's bloc-worker-manifest.json,
bloc-worker-signing-key.json, and signing-key-revocation.json, the .sig
file of each, and the worker binary for this bastion's architecture. It
verifies them through the whole signing chain, as the install does, before
it changes anything, and it installs the bytes it verified. The files are
signed, so it doesn't matter how they reached the bastion.

The worker's keys, its ID, and its enrollment stay as they are, so nobody
approves the bastion again. Upgrade keeps the old binary, puts the new one
in place, restarts the worker, and waits up to a minute for the new worker
to report that its managing system answered. When the report doesn't come,
upgrade puts the old worker back, starts it, and fails. The version floors
rise only after the new worker has connected. A worker built before this
feature never reports its connection, so an upgrade to one always goes back.

Upgrade refuses while the worker runs a job, and no job starts while it
works. It refuses on a bastion with no enrolled worker. The version that is
installed already changes nothing. When an upgrade is cut short, the old or
the new worker is in place whole, and running upgrade again finishes it or
takes it back.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if from == "" {
				return errUpgradeNeedsFrom
			}

			if os.Geteuid() != 0 {
				return errNotRoot
			}

			dir, err := filepath.Abs(from)
			if err != nil {
				return fmt.Errorf("reading --from: %w", err)
			}

			svc, err := workerunit.NewService(nil)
			if err != nil {
				return err
			}

			// A dropped terminal must not stop an upgrade between the two
			// workers.
			signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)

			out, err := workerunit.NewHost(cmd.ErrOrStderr()).Upgrade(cmd.Context(), svc.Roots, svc.Arch, dir)
			if err != nil {
				return fmt.Errorf("upgrading the bloc worker: %w", err)
			}

			return writeUpgraded(cmd.OutOrStdout(), out, asJSON)
		},
	}

	cmd.Flags().StringVar(&from, "from", "", "the directory that holds the release's files")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")

	return cmd
}

// writeUpgraded prints u for a person, or as one JSON line.
func writeUpgraded(w io.Writer, u workerunit.Upgraded, asJSON bool) error {
	var msg string

	switch {
	case u.Already:
		msg = fmt.Sprintf("The bloc worker %s is installed already, so upgrade changed nothing.", u.Version)
	case u.From == "":
		msg = fmt.Sprintf("An earlier upgrade had stopped partway. The bloc worker is at %s now.", u.Version)
	default:
		msg = fmt.Sprintf("Upgraded the bloc worker from %s to %s, and it is connected to its managing system.", u.From, u.Version)
	}

	return writeJSONOr(w, u, asJSON, msg)
}
