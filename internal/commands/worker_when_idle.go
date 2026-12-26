package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// workerIdler runs a function while the worker runs no job.
type workerIdler interface {
	WhenIdle(ctx context.Context, uid int, run func(context.Context) error) error
}

func newWorkerWhenIdleCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "when-idle -- COMMAND [ARG...]",
		Short: "Run a command while the bloc worker runs no job",
		Long: `Run a command while the bloc worker runs no job.

'ocfp init bastion' runs this as the operator to change the worker's files
and restart it. It takes the lock that every job holds until it ends, so no
job starts until the command is done. While a job or an upgrade of the
worker runs, it runs nothing, prints a line that starts with worker-busy:
and says which of the two it is, and succeeds. When it can't check for a
running job, it runs nothing and fails.`,
		Hidden: true,
		Args:   cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// A dropped connection must not stop the change between the
			// worker's files and its restart. The command inherits this.
			signal.Ignore(syscall.SIGHUP)

			return runWhenIdle(cmd.Context(), workerunit.NewHost(cmd.ErrOrStderr()), args,
				cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

// runWhenIdle runs args while idler finds no job, and prints what the
// command printed once it has ended, so a reader that is gone can't stop
// it.
func runWhenIdle(ctx context.Context, idler workerIdler, args []string, stdout, stderr io.Writer) error {
	var out, errOut bytes.Buffer

	err := idler.WhenIdle(ctx, os.Getuid(), func(ctx context.Context) error {
		c := exec.CommandContext(context.WithoutCancel(ctx), args[0], args[1:]...) // #nosec G204 -- the caller's own command, run as the caller
		c.Stdout, c.Stderr = &out, &errOut

		return c.Run()
	})

	_, _ = errOut.WriteTo(stderr)
	_, _ = out.WriteTo(stdout)

	if busy := workerunit.BusyLine(err); busy != "" {
		_, werr := fmt.Fprintln(stdout, busy)

		return werr
	}

	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return &ExitError{Code: exit.ExitCode(), Err: fmt.Errorf("running %s while the worker is idle: %w", args[0], err)}
	}

	return err
}
