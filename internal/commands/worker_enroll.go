package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// errNotRoot refuses a root step that runs without root.
var errNotRoot = errors.New("this step runs as root on the bastion; run it with sudo")

// NewWorkerCmd returns 'ocfp worker', which holds the bastion's side of
// enrolling a bloc worker.
func NewWorkerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Enroll and install the bastion's bloc worker",
		Long: `Enroll and install the bastion's bloc worker.

'ocfp init bastion' runs these steps on the bastion itself, so an operator
rarely runs them by hand. The only step a person takes is approving the
bastion in the bloc's workers panel.`,
	}

	cmd.AddCommand(newWorkerEnrollCmd())

	return cmd
}

func newWorkerEnrollCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "enroll",
		Short: "Enroll this bastion's bloc worker with its managing system",
		Long: `Enroll this bastion's bloc worker with its managing system.

The enrollment runs in two stages. Prepare signs one enrollment request
with the bastion's host key, and the enrollment service, which runs as
the unprivileged user bloc-enroll, sends it and waits for a person to
approve it. Once approved, the service downloads and verifies the worker,
and the install job installs it as root and removes the service.`,
	}

	cmd.AddCommand(newWorkerEnrollPrepareCmd(), newWorkerEnrollShowCmd())

	return cmd
}

func newWorkerEnrollPrepareCmd() *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "prepare",
		Short: "Generate the worker's keys and sign the enrollment request (root)",
		Long: `Generate the worker's keys and sign the enrollment request.

Prepare runs as root. It reads the enrollment address from
/etc/bloc-worker/enrollment, the bloc name from /etc/bloc-worker/bloc, and
the host key, generates the worker key and the install key, and signs the
request once with the host key. A rerun with the same inputs keeps the
request, so its id never changes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return errNotRoot
			}

			host := workerunit.NewHost(cmd.ErrOrStderr())

			out, err := host.Prepare(cmd.Context())
			if err != nil {
				return fmt.Errorf("preparing the enrollment request: %w", err)
			}

			return writeShown(cmd.OutOrStdout(), workerunit.Shown{Prepared: out}, asJSON)
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")

	return cmd
}

func newWorkerEnrollShowCmd() *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show the enrollment request and where it stands",
		Long: `Show the enrollment request and where it stands.

Show prints the bastion's host key fingerprint, the confirmation code, the
approval link, and the last answer the enrollment service got. None of
them is a secret, and show needs no root.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			shown, err := workerunit.Show(workerunit.Layout{})
			if err != nil {
				return fmt.Errorf("reading the enrollment: %w", err)
			}

			return writeShown(cmd.OutOrStdout(), shown, asJSON)
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")

	return cmd
}

// writeShown prints s for a person, or as one JSON line for the
// bootstrap.
func writeShown(w io.Writer, s workerunit.Shown, asJSON bool) error {
	if !asJSON {
		return workerunit.PrintShown(w, s)
	}

	b, err := json.Marshal(s)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(w, "%s\n", b)

	return err
}
