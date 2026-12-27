package commands

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// errNotRoot refuses a root step that runs without root.
var errNotRoot = errors.New("this step runs as root on the bastion; run it with sudo")

// errAnewNeedsStart refuses a new request that no service would send.
var errAnewNeedsStart = errors.New("--anew stops the enrollment service, so it needs --start to start it again")

// NewWorkerCmd returns 'ocfp worker', which holds the bastion's side of
// enrolling a bloc worker.
func NewWorkerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Enroll, install, upgrade, and retire the bastion's bloc worker",
		Long: `Enroll, install, upgrade, and retire the bastion's bloc worker.

'ocfp init bastion' runs the enrollment's steps on the bastion itself, so
an operator rarely runs them by hand. The only step a person takes is
approving the bastion in the bloc's workers panel. Upgrade replaces an
enrolled worker with a newer release and keeps its enrollment. Retire takes
an installed worker off the bastion, so the bastion can enroll anew.`,
	}

	cmd.AddCommand(newWorkerEnrollCmd(), newWorkerUpgradeCmd(), newWorkerRetireCmd(), newWorkerWhenIdleCmd())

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

	cmd.AddCommand(
		newWorkerEnrollPrepareCmd(),
		newWorkerEnrollShowCmd(),
		newWorkerEnrollRunCmd(),
		newWorkerEnrollInstallCmd(),
		newWorkerEnrollConfigureCmd(),
		newWorkerEnrollAwaitCmd(),
	)

	return cmd
}

func newWorkerEnrollPrepareCmd() *cobra.Command {
	var asJSON, start, anew bool

	cmd := &cobra.Command{
		Use:   "prepare",
		Short: "Generate the worker's keys and sign the enrollment request (root)",
		Long: `Generate the worker's keys and sign the enrollment request.

Prepare runs as root. It reads the enrollment address from
/etc/bloc-worker/enrollment, the bloc name from /etc/bloc-worker/bloc, and
the host key, generates the worker key and the install key, and signs the
request once with the host key. A rerun with the same inputs keeps the
request, so its id never changes. Prepare then installs the enrollment
units, and with --start it starts the enrollment service. On a bastion
with no enrollment address it installs the units and leaves the service
stopped, and on a bastion whose worker is installed it changes nothing.

--anew drops the request and signs a new one with new keys. We use it when
a person rejected the request, or removed the worker before it was
installed, because the old request is never answered in another way. It
keeps the enrollment address that the bastion holds. If somebody approved
the old request already, we remove its worker in the bloc's workers panel.
--anew refuses while the bloc worker is installed. There we run
'sudo ocfp worker retire' first, and then the command that the bloc's
Workers tab shows.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if anew && !start {
				return errAnewNeedsStart
			}

			if os.Geteuid() != 0 {
				return errNotRoot
			}

			host := workerunit.NewHost(cmd.ErrOrStderr())

			if anew {
				return prepareAnew(cmd.Context(), host, cmd.OutOrStdout(), cmd.ErrOrStderr(), asJSON)
			}

			shown, err := host.SetupShown(cmd.Context(), start)
			if err != nil {
				return fmt.Errorf("preparing the enrollment request: %w", err)
			}

			return writeShown(cmd.OutOrStdout(), shown, asJSON)
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")
	cmd.Flags().BoolVar(&start, "start", false, "start the enrollment service once the request is prepared")
	cmd.Flags().BoolVar(&anew, "anew", false,
		"drop the request and sign a new one with new keys, together with --start")

	return cmd
}

// prepareAnew drops host's request for a new one. Before the old request
// goes, it says on errOut what becomes of a worker that somebody approved
// for it.
func prepareAnew(ctx context.Context, host workerunit.Host, out, errOut io.Writer, asJSON bool) error {
	prepared, err := host.SetupAnew(ctx, func(old string) {
		_, _ = fmt.Fprintln(errOut, workerunit.DroppedSentence(old))
	})
	if errors.Is(err, workerunit.ErrNotConfigured) {
		bloc := host.BlocName()
		if bloc == "" {
			bloc = "<bloc>"
		}

		return fmt.Errorf("signing a new enrollment request: %w. To give the bastion one, %s",
			err, bastion.HowToGiveTheAddress(bloc))
	}

	if err != nil {
		return fmt.Errorf("signing a new enrollment request: %w", err)
	}

	return writeShown(out, workerunit.Shown{Prepared: prepared}, asJSON)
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

func newWorkerEnrollRunCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the enrollment service (bloc-enroll.service runs this)",
		Long: `Run the enrollment service.

bloc-enroll.service runs this as the unprivileged user bloc-enroll. It
sends the prepared request, waits for a person to approve it, downloads
and verifies the worker, and stages it for the install job. It exits 2
when the bastion has no enrollment address and 3 when a person removed
the worker, and systemd restarts it after neither. A stop, such as the
install job's once it has installed the worker, exits 0.`,
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, err := workerunit.NewService(cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			err = svc.Run(cmd.Context())
			if code := workerunit.ExitStatus(err); code > 1 {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)

				return &ExitError{Code: code, Err: err}
			}

			return err
		},
	}
}

func newWorkerEnrollInstallCmd() *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install the verified bloc worker (root; its path unit runs this)",
		Long: `Install the verified bloc worker.

bloc-enroll-install.service runs this as root when the enrollment service
stages a download. It verifies the staged release again through the
whole signing chain, installs the worker, hands it its key, starts it,
and removes the enrollment service. A rerun picks up where an
interrupted one stopped.`,
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return errNotRoot
			}

			svc, err := workerunit.NewService(nil)
			if err != nil {
				return err
			}

			out, err := workerunit.NewHost(cmd.ErrOrStderr()).Install(cmd.Context(), svc.Roots, svc.Arch)
			if err != nil {
				return fmt.Errorf("installing the bloc worker: %w", err)
			}

			return writeJSONOr(cmd.OutOrStdout(), out, asJSON, "Installed the bloc worker "+out.Version+".")
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")

	return cmd
}

func newWorkerEnrollConfigureCmd() *cobra.Command {
	var asJSON, fromAwait bool

	cmd := &cobra.Command{
		Use:   "configure [address]",
		Short: "Give the bastion its enrollment address and start enrolling (root)",
		Long: `Give the bastion its enrollment address and start enrolling.

Configure runs as root. It writes the address to
/etc/bloc-worker/enrollment, prepares the signed request, installs the
enrollment units, and restarts the enrollment service. With --from-await,
which bloc-enroll-configure.service passes, it adopts the address the
hosting route gave, once its CA pin matches the deployment's CA.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fromAwait == (len(args) == 1) {
				return errors.New("configure takes an enrollment address or --from-await, and not both")
			}

			if os.Geteuid() != 0 {
				return errNotRoot
			}

			host := workerunit.NewHost(cmd.ErrOrStderr())

			var (
				out workerunit.Configured
				err error
			)

			if fromAwait {
				out, err = host.ConfigureFromAwait(cmd.Context())
			} else {
				out, err = host.Configure(cmd.Context(), args[0])
			}

			if err != nil {
				return fmt.Errorf("configuring the enrollment: %w", err)
			}

			return writeShown(cmd.OutOrStdout(), workerunit.Shown{Prepared: out.Prepared}, asJSON)
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")
	cmd.Flags().BoolVar(&fromAwait, "from-await", false, "adopt the address the hosting route gave")

	return cmd
}

func newWorkerEnrollAwaitCmd() *cobra.Command {
	var route, caPath string

	cmd := &cobra.Command{
		Use:   "await --url URL --ca-file FILE",
		Short: "Wait for the hosting route to give the enrollment address (root)",
		Long: `Wait for the hosting route to give the enrollment address.

The deploy of the bloc that hosts the managing system runs await as root
and passes the route's token on standard input. Await keeps the route and
the deployment's CA, and starts the enrollment service, which asks the
route until it gives the address and then hands it to configure. On a
bastion that already has an address or a worker, await changes nothing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if route == "" || caPath == "" {
				return errors.New("await needs --url and --ca-file")
			}

			if os.Geteuid() != 0 {
				return errNotRoot
			}

			token, err := readToken(cmd.InOrStdin())
			if err != nil {
				return err
			}

			ca, err := readCAFile(caPath)
			if err != nil {
				return err
			}

			out, err := workerunit.NewHost(cmd.ErrOrStderr()).Await(cmd.Context(), route, token, ca)
			if err != nil {
				return fmt.Errorf("waiting for the enrollment address: %w", err)
			}

			msg := "The enrollment service now waits for the hosting route's address."
			if out.Configured {
				msg = "This bastion has an enrollment address or a worker already, so await changed nothing."
			}

			_, err = fmt.Fprintln(cmd.OutOrStdout(), msg)

			return err
		},
	}

	cmd.Flags().StringVar(&route, "url", "", "the hosting route's https URL")
	cmd.Flags().StringVar(&caPath, "ca-file", "", "the deployment's CA certificate, as PEM")

	return cmd
}

// maxAwaitInput bounds what await reads from standard input and from
// the CA file.
const maxAwaitInput = 64 << 10

// readToken reads the hosting token, the first line of r.
func readToken(r io.Reader) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(r, maxAwaitInput)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", errors.New("reading the hosting token from standard input failed")
	}

	token := strings.TrimSpace(line)
	if token == "" {
		return "", errors.New("await reads the hosting token from standard input, and it was empty")
	}

	return token, nil
}

// readCAFile reads the deployment's CA within maxAwaitInput bytes.
func readCAFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the operator names the CA file
	if err != nil {
		return nil, fmt.Errorf("opening the CA file: %w", err)
	}
	defer func() { _ = f.Close() }()

	b, err := io.ReadAll(io.LimitReader(f, maxAwaitInput+1))
	if err != nil {
		return nil, fmt.Errorf("reading the CA file: %w", err)
	}

	if len(b) > maxAwaitInput {
		return nil, fmt.Errorf("the CA file is longer than %d bytes", maxAwaitInput)
	}

	return b, nil
}

// writeJSONOr prints v as one JSON line, or msg for a person.
func writeJSONOr(w io.Writer, v any, asJSON bool, msg string) error {
	if !asJSON {
		_, err := fmt.Fprintln(w, msg)

		return err
	}

	b, err := json.Marshal(v)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(w, "%s\n", b)

	return err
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
