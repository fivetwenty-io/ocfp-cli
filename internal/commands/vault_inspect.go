package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultinspect"
)

// maxTreeRequest is the most bytes of a request that vault tree reads.
const maxTreeRequest = 4096

// How long each command reads a vault for. A caller waits for a listing, so
// that one is short, and the certificates are a walk over every path.
const (
	certificatesTime = 90 * time.Second
	treeTime         = 5 * time.Second
)

// errTreeRequest is returned for a request that vault tree cannot read.
// It never quotes the request.
var errTreeRequest = errors.New(`the request on stdin is not of the form {"path":"..."}`)

// vaultInspectDeps are what vault certificates and vault tree read from:
// the bloc's vault, the --bloc flag, the bloc the host resolves without
// one, the clock, and how long each may read.
type vaultInspectDeps struct {
	open     func(bloc string) (vaultinspect.Reader, error)
	flagBloc func() string
	resolve  func() string
	now      func() time.Time

	certificatesTime, treeTime time.Duration
}

// hostInspectDeps reads the bloc's vault with the access this host already
// has to it, and its bloc as bosh inventory resolves it.
func hostInspectDeps() vaultInspectDeps {
	return vaultInspectDeps{
		open: func(bloc string) (vaultinspect.Reader, error) {
			client, err := vault.NewClientForBloc(bloc)
			if err != nil {
				return nil, err
			}

			return vault.NewSafe(client), nil
		},
		flagBloc: func() string { return viper.GetString("bloc") },
		resolve:  inventoryBloc,
		now:      time.Now,

		certificatesTime: certificatesTime,
		treeTime:         treeTime,
	}
}

// quietVaultSubcommand reports whether a vault subcommand only reads for a
// program that runs it often, so it keeps no log file.
func quietVaultSubcommand(name string) bool {
	return name == "certificates" || name == "tree"
}

// runInspect resolves the bloc, opens its vault, and writes what read gives
// as one line of JSON. name is the command's, for its errors, and limit is
// how long read may take.
func runInspect(cmd *cobra.Command, deps vaultInspectDeps, name, output string, args []string, limit time.Duration,
	read func(ctx context.Context, r vaultinspect.Reader, bloc string) (any, error),
) error {
	if output != "json" {
		return fmt.Errorf("%s: %w: %q (want json)", name, errBoshOutput, output)
	}

	bloc, err := accessBloc(args, deps.flagBloc, deps.resolve)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	r, err := deps.open(bloc)
	if err != nil {
		return inspectFailure(cmd, name, &vaultinspect.Error{Code: vaultinspect.CodeAccessMissing})
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), limit)
	defer cancel()

	got, err := read(ctx, r, bloc)
	if err != nil {
		return inspectFailure(cmd, name, err)
	}

	b, err := json.Marshal(got)
	if err != nil {
		return fmt.Errorf("%s: encode the answer: %w", name, err)
	}

	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))

	return err
}

// inspectFailure reports a read that failed. A coded failure is written to
// stderr with its code and exits 2, and any other exits 1.
func inspectFailure(cmd *cobra.Command, name string, err error) error {
	var coded *vaultinspect.Error
	if errors.As(err, &coded) {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", name, coded)

		return &ExitError{Code: 2, Err: coded}
	}

	return fmt.Errorf("%s: %w", name, err)
}

// newVaultCertificatesCmd creates the vault certificates command.
func newVaultCertificatesCmd(deps vaultInspectDeps) *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "certificates [bloc]",
		Short: "List the certificates the bloc's vault holds, with their expiry",
		Long: `Print, as one line of JSON, every certificate that the bloc's own vault
paths hold, soonest expiry first. Each one has its subject, issuer,
serial, validity, names, key type, and SHA-256 fingerprint, and the paths
and keys that hold it. It reads and changes nothing else.

The paths are the bloc's config tree at secret/config/<bloc>, its CA at
secret/ocfp/<bloc>/ca and ca-public, the exodus of its own environments
under secret/exodus, and the secrets that the kits keep for those
environments, such as secret/<bloc>/mgmt/bosh. A vault's unseal keys are
never read.

A path that the vault refuses, and a certificate that does not parse, is
named under "unread", and "truncated" is true when the list reached a
bound, such as 90 seconds of reading, so nobody takes a partial list for
the whole.

The output never holds a private key or any other value of the vault, and
neither does an error or a log line. The command writes no log file. When
the vault cannot be read, it writes nothing to stdout and a line with a
code, such as VAULT_SEALED or VAULT_UNREACHABLE, to stderr, and exits 2.`,
		Example: `  ocfp vault certificates
  ocfp vault certificates lab --output json`,
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInspect(cmd, deps, "vault certificates", output, args, deps.certificatesTime,
				func(ctx context.Context, r vaultinspect.Reader, bloc string) (any, error) {
					return vaultinspect.Certificates(ctx, r, bloc, deps.now())
				})
		},
	}

	cmd.Flags().StringVar(&output, "output", "json", "output format: json")

	return cmd
}

// newVaultTreeCmd creates the vault tree command.
func newVaultTreeCmd(deps vaultInspectDeps) *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "tree [bloc]",
		Short: "List one path of the bloc's vault, as names and never values",
		Long: `Print, as one line of JSON, what one path of the bloc's vault holds: the
folders and secrets under it, and the key names, version, and time of the
secret at the path itself. It reads and changes nothing else.

The path is read from stdin as {"path":"secret/config/lab"}, so it never
shows in a process list. An empty path lists the bloc's own paths, which
are the ones 'ocfp vault certificates' reads, and any path outside them
is refused before the vault is asked. A vault that takes more than 5
seconds to answer is reported as unreachable.

No value, and nothing about a value such as its length, is in the output,
an error, or a log line. The command writes no log file. A refusal or a
failed read writes nothing to stdout and a line with a code, such as
VAULT_PATH_OUTSIDE_BLOC or VAULT_SEALED, to stderr, and exits 2.`,
		Example: `  echo '{"path":""}' | ocfp vault tree
  echo '{"path":"secret/config/lab"}' | ocfp vault tree lab --output json`,
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := readTreeRequest(cmd.InOrStdin())
			if err != nil {
				return fmt.Errorf("vault tree: %w", err)
			}

			return runInspect(cmd, deps, "vault tree", output, args, deps.treeTime,
				func(ctx context.Context, r vaultinspect.Reader, bloc string) (any, error) {
					return vaultinspect.Tree(ctx, r, bloc, path)
				})
		},
	}

	cmd.Flags().StringVar(&output, "output", "json", "output format: json")

	return cmd
}

// readTreeRequest reads the path that a request names: one JSON object
// with the member path and no other.
func readTreeRequest(in io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(in, maxTreeRequest+1))
	if err != nil || len(b) > maxTreeRequest {
		return "", errTreeRequest
	}

	var req struct {
		Path *string `json:"path"`
	}

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&req); err != nil || req.Path == nil {
		return "", errTreeRequest
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", errTreeRequest
	}

	return *req.Path, nil
}
