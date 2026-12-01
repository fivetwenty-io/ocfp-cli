package commands

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/bastion"
	firstrunready "github.com/fivetwenty-io/ocfp-cli/internal/firstrun"
)

// Refusal codes of 'ocfp first-run accept-terms'. The command makes the
// first two itself, and the terms client makes the rest. A refusal from
// the core keeps the core's own code.
const (
	codeFirstRunCodeSource     = "FIRST_RUN_CODE_SOURCE_INVALID"
	codeFirstRunCodeUnreadable = "FIRST_RUN_CODE_UNREADABLE"
	codeFirstRunAddress        = firstrunready.CodeAddressInvalid
	codeFirstRunCoreUnreached  = firstrunready.CodeCoreUnreachable
	codeFirstRunCoreAnswer     = firstrunready.CodeCoreAnswerInvalid
	codeFirstRunServerChanged  = firstrunready.CodeServerKeyChanged
	codeFirstRunTermsNotWait   = firstrunready.CodeTermsNotWaiting
	codeFirstRunTermsInvalid   = firstrunready.CodeTermsInvalid
	codeFirstRunCAInvalid      = firstrunready.CodeCAInvalid
)

// maxTermsCode bounds the text read for the code. A code is 24 characters,
// and anything longer than a few of them is never a code.
const maxTermsCode = 1 << 10

// acceptTermsOptions is what the command's flags say.
type acceptTermsOptions struct {
	// bloc names the bloc whose vault holds the code and the core's
	// address, when the code isn't read from standard input.
	bloc string
	// address is the core's https address. When empty, the address the
	// bloc's deploy recorded stands in.
	address string
	// codeSource is "-" to read the code from standard input, and empty to
	// read it from the bloc's vault.
	codeSource string
	// caFile names the CA certificates to trust for the core. When empty,
	// the system roots stand in.
	caFile string
	// assumeYes skips the question and accepts the terms.
	assumeYes bool
}

// acceptTermsDeps is what the command reaches outside itself. The
// first-run dependencies supply the vault, input, and output. Tests swap
// each one for a fake.
type acceptTermsDeps struct {
	firstRunDeps

	// stdinTerminal reports whether standard input is a terminal.
	stdinTerminal func() bool
	// readHidden reads one line typed at that terminal, with its echo off.
	readHidden func() ([]byte, error)
}

func liveAcceptTermsDeps(cmd *cobra.Command) acceptTermsDeps {
	return acceptTermsDeps{
		firstRunDeps:  liveFirstRunDeps(cmd),
		stdinTerminal: func() bool { return term.IsTerminal(int(os.Stdin.Fd())) },              // #nosec G115 -- a file descriptor fits in int
		readHidden:    func() ([]byte, error) { return term.ReadPassword(int(os.Stdin.Fd())) }, // #nosec G115 -- a file descriptor fits in int
	}
}

func newFirstRunAcceptTermsCmd() *cobra.Command {
	//nolint:exhaustruct // Using zero values for optional fields
	cmd := &cobra.Command{
		Use:   "accept-terms",
		Short: "Accept the ACME directory's terms of service for the managing system",
		Long: `Accept the ACME directory's terms of service for the managing system.

When the managing system orders its certificate from an ACME directory
whose terms changed, it waits for a person to accept the new terms. This
command reads the terms link from the managing system, shows it, asks you
to accept it, and then signs the acceptance with the bloc's first-run key.

The signature names the managing system's address and the key of the
certificate it presents, so the acceptance can't be replayed anywhere
else. The command never prints the first-run code, the key, or the
signature.

By default the command reads the code and the managing system's address
from the bloc's vault, and it verifies the managing system with the
system roots and the deployment CA that its deploy recorded there. With --code - it reads the code from standard
input instead, and then --url must name the address. Skip the question
with --yes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := acceptTermsOptionsOf(cmd)
			if err != nil {
				return err
			}

			return runFirstRunAcceptTerms(cmd.Context(), liveAcceptTermsDeps(cmd), opts)
		},
	}

	addFirstRunBlocFlag(cmd)
	cmd.Flags().String("url", "", "The managing system's https address (default: the address its deploy recorded)")
	cmd.Flags().String("code", "", `"-" reads the first-run code from standard input (default: the bloc's vault)`)
	cmd.Flags().String("ca", "", "CA certificates to trust for the managing system "+
		"(default: the system roots and the deployment CA its deploy recorded)")
	cmd.Flags().BoolP("yes", "y", false, "Accept the terms without asking")

	return cmd
}

func acceptTermsOptionsOf(cmd *cobra.Command) (acceptTermsOptions, error) {
	var opts acceptTermsOptions

	opts.bloc = firstRunBloc(cmd)

	for name, dst := range map[string]*string{"url": &opts.address, "code": &opts.codeSource, "ca": &opts.caFile} {
		value, err := cmd.Flags().GetString(name)
		if err != nil {
			return opts, fmt.Errorf("reading --%s: %w", name, err)
		}

		*dst = value
	}

	yes, err := cmd.Flags().GetBool("yes")
	if err != nil {
		return opts, fmt.Errorf("reading --yes: %w", err)
	}

	opts.assumeYes = yes

	return opts, nil
}

// runFirstRunAcceptTerms reads the waiting terms from the core, asks the
// operator to accept them, and sends the acceptance signed by the bloc's
// first-run key. Nothing but the status read leaves this host before the
// operator accepts.
func runFirstRunAcceptTerms(ctx context.Context, deps acceptTermsDeps, opts acceptTermsOptions) error {
	code, address, err := termsCodeAndAddress(deps, opts)
	defer firstrun.Wipe(code[:cap(code)])

	if err != nil {
		return err
	}

	err = firstrunready.CheckCoreAddress(address)
	if err != nil {
		return err
	}

	roots, err := termsRoots(deps, opts, address)
	if err != nil {
		return err
	}

	client, err := firstrunready.NewTermsClient(address, roots)
	if err != nil {
		return err
	}

	_, priv, err := firstrun.KeyPairBytes(code)
	if err != nil {
		return err
	}

	defer firstrun.Wipe(priv)
	defer client.Close()

	terms, err := client.WaitingTerms(ctx)
	if err != nil {
		return err
	}

	err = confirmTerms(deps, opts, terms)
	if err != nil {
		return err
	}

	err = client.Accept(ctx, priv, terms)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(deps.out, "The core accepted the terms at %s, and its certificate order runs now.\n", terms)
	if err != nil {
		return fmt.Errorf("printing the result: %w", err)
	}

	return nil
}

// termsRoots gives the roots that verify the core. A CA file the operator
// named stands alone. Without one, the system roots and the deployment CA
// that the managing system's exodus data records in the bloc's vault
// verify it, because the core serves that CA's certificate until its
// public one arrives. With neither a CA file nor a bloc, it gives nil,
// which means the system roots.
func termsRoots(deps acceptTermsDeps, opts acceptTermsOptions, address string) (*x509.CertPool, error) {
	if opts.caFile != "" {
		return termsFileRoots(opts.caFile)
	}

	if opts.bloc == "" {
		return nil, nil //nolint:nilnil // nil roots mean the system roots
	}

	store, closeVault, err := deps.openVault(opts.bloc)
	if err != nil {
		return nil, err
	}

	defer closeVault()

	caPEM, err := bastion.DeploymentCA(store, address)
	if err != nil {
		return nil, err //nolint:wrapcheck // a coded refusal that names paths, never values
	}

	return firstrunready.Roots(caPEM) //nolint:wrapcheck // a coded refusal
}

// termsFileRoots reads the CA file the operator named. Only the named CA
// verifies the core then.
func termsFileRoots(caFile string) (*x509.CertPool, error) {
	text, err := os.ReadFile(filepath.Clean(caFile))
	if err != nil {
		return nil, &firstrun.Error{Code: codeFirstRunCAInvalid, Detail: "the CA file can't be read"}
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(text) {
		return nil, &firstrun.Error{Code: codeFirstRunCAInvalid, Detail: "the CA file can't be used: the CA file holds no certificate"}
	}

	return pool, nil
}

// termsCodeAndAddress reads the first-run code and the core's address
// from where the options say. The caller wipes the code's buffer.
func termsCodeAndAddress(deps acceptTermsDeps, opts acceptTermsOptions) ([]byte, string, error) {
	switch opts.codeSource {
	case "-":
		if opts.address == "" {
			return nil, "", &firstrun.Error{
				Code:   codeFirstRunAddress,
				Detail: "--code - needs --url, because the code on standard input names no managing system",
			}
		}

		code, err := readTermsCode(deps)

		return code, opts.address, err
	case "":
		return termsCodeFromVault(deps, opts)
	default:
		return nil, "", &firstrun.Error{
			Code:   codeFirstRunCodeSource,
			Detail: `--code takes only "-", which reads the code from standard input; a code never goes on the command line`,
		}
	}
}

// termsCodeFromVault reads the code, and the address when none was given,
// from the bloc's vault.
func termsCodeFromVault(deps acceptTermsDeps, opts acceptTermsOptions) ([]byte, string, error) {
	if opts.bloc == "" {
		return nil, "", ErrBlocFlagOrEnvVarRequired
	}

	state, err := readFirstRunCode(deps.firstRunDeps, opts.bloc)
	if err != nil {
		return nil, "", err
	}

	code := []byte(state.Code)
	address := opts.address

	if address != "" {
		return code, address, nil
	}

	address, addrErr := firstRunAddress(state.URL)
	if addrErr != nil {
		return code, "", &firstrun.Error{
			Code: codeFirstRunNotDeployed,
			Detail: "the bloc has no recorded address for its managing system; " +
				"name it with --url, or deploy the managing system first",
		}
	}

	return code, address, nil
}

// readTermsCode reads the code from standard input. Piped input is read
// whole, and a code typed at a terminal is read as one line with its echo
// off. The text lives in one buffer the caller wipes, and it never reaches
// a string or an error.
func readTermsCode(deps acceptTermsDeps) ([]byte, error) {
	var (
		text []byte
		err  error
	)

	switch {
	case deps.stdinTerminal != nil && deps.stdinTerminal():
		if deps.readHidden == nil {
			return nil, &firstrun.Error{
				Code:   codeFirstRunCodeUnreadable,
				Detail: "this platform can't turn off a terminal's echo, so pipe the first-run code in",
			}
		}

		_, err = fmt.Fprint(deps.out, "First-run code (it does not show as you type): ")
		if err != nil {
			return nil, fmt.Errorf("printing the prompt: %w", err)
		}

		text, err = deps.readHidden()

		_, _ = fmt.Fprintln(deps.out)
	default:
		text, err = readFixedBytes(deps.in, maxTermsCode+1)
	}

	if err != nil {
		firstrun.Wipe(text[:cap(text)])

		return nil, &firstrun.Error{Code: codeFirstRunCodeUnreadable, Detail: "the first-run code couldn't be read"}
	}

	if len(text) > maxTermsCode {
		firstrun.Wipe(text[:cap(text)])

		return nil, &firstrun.Error{Code: firstrun.CodeMalformed, Detail: "the input is longer than a first-run code"}
	}

	trimmed := bytes.TrimSpace(text)
	if len(trimmed) == 0 {
		firstrun.Wipe(text[:cap(text)])

		return nil, &firstrun.Error{Code: firstrun.CodeMalformed, Detail: "the input holds no first-run code"}
	}

	return trimmed, nil
}

// readFixedBytes reads r to its end, or until it has read size bytes, into
// one buffer of size bytes that never grows, so no outgrown copy of the
// input stays behind. On a failed read it wipes what it had read.
func readFixedBytes(r io.Reader, size int) ([]byte, error) {
	buf := make([]byte, size)
	n := 0

	for n < size {
		m, err := r.Read(buf[n:])
		n += m

		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			firstrun.Wipe(buf)

			return buf[:0], err
		}
	}

	return buf[:n], nil
}

// confirmTerms shows the terms link and asks the operator to accept it,
// unless they passed --yes. Accepting legal terms is a person's decision,
// so end of input declines.
func confirmTerms(deps acceptTermsDeps, opts acceptTermsOptions, terms string) error {
	_, err := fmt.Fprintf(deps.out, "The ACME directory's terms of service are at %s\n", terms)
	if err != nil {
		return fmt.Errorf("printing the terms link: %w", err)
	}

	if opts.assumeYes {
		return nil
	}

	_, err = fmt.Fprint(deps.out, "Read them, and accept them for this managing system? [y/N]: ")
	if err != nil {
		return fmt.Errorf("printing the question: %w", err)
	}

	answer, err := readAnswerLine(deps.in)
	if err != nil {
		return err
	}

	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	}

	detail := "the terms were not accepted, and nothing was sent"
	if opts.codeSource == "-" {
		detail += "; the code came from standard input, so pass --yes to accept without a question"
	}

	return &firstrun.Error{Code: codeFirstRunNotConfirmed, Detail: detail}
}

// readAnswerLine reads one line, a byte at a time so it takes nothing
// that follows it. End of input gives what was read.
func readAnswerLine(in io.Reader) (string, error) {
	var line []byte

	one := make([]byte, 1)

	for len(line) < maxTermsCode {
		n, err := in.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				break
			}

			line = append(line, one[0])
		}

		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return "", fmt.Errorf("reading the answer: %w", err)
		}
	}

	return string(line), nil
}
