package commands

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// errRetireNotConfirmed ends a retire the operator did not confirm.
var errRetireNotConfirmed = errors.New("the retire was not confirmed, so nothing changed")

func newWorkerRetireCmd() *cobra.Command {
	var asJSON, yes bool

	cmd := &cobra.Command{
		Use:   "retire",
		Short: "Stop the installed bloc worker and archive its state (root)",
		Long: `Stop the installed bloc worker and archive its state, so the bastion can
enroll anew.

Retire runs as root on the bastion. It refuses while the worker runs a
job, and there is no flag to force it, so run it again once the job has
ended. No job starts while it works. It stops and disables the bloc's
worker unit before it changes anything. It then moves the worker's
directory and the bloc's owner record into a new archive under
/data/bloc-worker-retired, which only root can read, and it copies the
enrollment address and the install job's status there before it removes
them. It makes the worker's directory again with the bootstrap's
loopback key and bastion record, and it removes the worker binary last.
Retire never deletes the archive, and it never prints what the files
hold. The version floors stay, so the next worker's version must be at
least the retired one's.

Afterward, 'ocfp worker enroll configure' or 'ocfp worker enroll await'
starts a new enrollment.

Retire talks to no managing system, and no managing system learns that
it ran. The system that enrolled this worker still lists it, so remove
the worker in that system's workers panel for the bloc as a separate
step.

Retire asks for the bloc's name before it changes anything, and --yes
skips the question. On a bastion with no installed worker it says so and
changes nothing, and a rerun after an interruption finishes into the same
archive.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return errNotRoot
			}

			host := workerunit.NewHost(cmd.ErrOrStderr())

			plan, err := host.PlanRetire()
			if err != nil {
				return fmt.Errorf("checking the installed bloc worker: %w", err)
			}

			if !plan.Installed() {
				return writeRetired(cmd.OutOrStdout(), workerunit.Retired{NotInstalled: true}, asJSON)
			}

			if !yes {
				ok, err := confirmRetire(cmd.InOrStdin(), cmd.ErrOrStderr(), plan)
				if err != nil {
					return err
				}

				if !ok {
					return errRetireNotConfirmed
				}
			}

			out, err := host.Retire(cmd.Context())
			if err != nil {
				return fmt.Errorf("retiring the bloc worker: %w", err)
			}

			return writeRetired(cmd.OutOrStdout(), out, asJSON)
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false,
		"retire without asking for the bloc's name (needed when stdin is not a terminal)")

	return cmd
}

// confirmRetire says what a retire does and asks for the bloc's name.
// Only the name, typed out, confirms, and end of input declines.
func confirmRetire(in io.Reader, out io.Writer, plan workerunit.Retiring) (bool, error) {
	what := fmt.Sprintf("This retires the bloc worker %s of bloc %s. ", plan.Version, plan.Bloc)
	if plan.Resuming {
		what = fmt.Sprintf("This finishes the retire of the bloc worker of bloc %s that stopped partway. ", plan.Bloc)
	}

	_, err := fmt.Fprintf(out, "%sIt stops %s, so the worker stops serving its managing system at once. "+
		"It moves the worker's credentials and the bloc's owner record into a root-only archive under %s, "+
		"and it removes the enrollment address and the worker binary.\nType the bloc name to proceed: ",
		what, plan.Unit, workerunit.RetiredRoot)
	if err != nil {
		return false, fmt.Errorf("printing the confirmation: %w", err)
	}

	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("reading the confirmation: %w", err)
	}

	return strings.TrimSpace(line) == plan.Bloc, nil
}

// writeRetired prints r for a person, or as one JSON line.
func writeRetired(w io.Writer, r workerunit.Retired, asJSON bool) error {
	if asJSON {
		return writeJSONOr(w, r, true, "")
	}

	return workerunit.PrintRetired(w, r)
}
