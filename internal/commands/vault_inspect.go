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

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultinspect"
)

// maxTreeRequest is the most bytes of a request that vault tree reads.
const maxTreeRequest = 4096

// How long each command reads a vault for. A caller waits for a listing, so
// that one is short, and the certificates are a walk over every path.
const (
	certificatesTime = 90 * time.Second
	treeTime         = 5 * time.Second // vault sealed-shares has it too
	sealTime         = 5 * time.Second
)

// errTreeRequest is returned for a request that vault tree cannot read.
// It never quotes the request.
var errTreeRequest = errors.New(`the request on stdin is not of the form {"path":"..."}`)

// vaultInspectDeps are what vault certificates, vault tree, vault
// seal-status, and vault sealed-shares read from: the bloc's vault, its seal, the kit of its
// management vault, the --bloc flag, the bloc the host resolves without
// one, the clock, and how long each may read.
type vaultInspectDeps struct {
	open     func(bloc string) (vaultinspect.Reader, error)
	seal     func(ctx context.Context, bloc string) (vault.SealStatus, error)
	kit      func(bloc string) (string, error)
	flagBloc func() string
	resolve  func() string
	now      func() time.Time

	certificatesTime, treeTime, sealTime time.Duration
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
		seal: vault.BlocSealStatus,
		kit: func(bloc string) (string, error) {
			cfg, err := config.LoadWithParams("", bloc)
			if err != nil {
				return "", err
			}

			return cfg.SecretsBackendName(), nil
		},
		flagBloc: func() string { return viper.GetString("bloc") },
		resolve:  inventoryBloc,
		now:      time.Now,

		certificatesTime: certificatesTime,
		treeTime:         treeTime,
		sealTime:         sealTime,
	}
}

// quietVaultSubcommand reports whether a vault subcommand keeps no log file:
// one that only reads for a program that runs it often, or the one that
// people type their key shares into.
func quietVaultSubcommand(name string) bool {
	switch name {
	case "certificates", "tree", "seal-status", "sealed-shares", "unseal":
		return true
	default:
		return false
	}
}

// runInspect resolves the bloc, opens its vault, and writes what read gives
// as one line of JSON. name is the command's, for its errors, and limit is
// how long read may take.
func runInspect(cmd *cobra.Command, deps vaultInspectDeps, name, output string, args []string, limit time.Duration,
	read func(ctx context.Context, r vaultinspect.Reader, bloc string) (any, error),
) error {
	return runBlocRead(cmd, deps, name, output, args, limit, func(ctx context.Context, bloc string) (any, error) {
		r, err := deps.open(bloc)
		if err != nil {
			return nil, &vaultinspect.Error{Code: vaultinspect.CodeAccessMissing}
		}

		return read(ctx, r, bloc)
	})
}

// runBlocRead is runInspect for a read that opens what it needs itself.
func runBlocRead(cmd *cobra.Command, deps vaultInspectDeps, name, output string, args []string, limit time.Duration,
	read func(ctx context.Context, bloc string) (any, error),
) error {
	if output != "json" {
		return fmt.Errorf("%s: %w: %q (want json)", name, errBoshOutput, output)
	}

	bloc, err := accessBloc(args, deps.flagBloc, deps.resolve)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), limit)
	defer cancel()

	got, err := read(ctx, bloc)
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

// newVaultSealStatusCmd creates the vault seal-status command.
func newVaultSealStatusCmd(deps vaultInspectDeps) *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "seal-status [bloc]",
		Short: "Say whether the bloc's vault is sealed, and which vault it is",
		Long: `Print, as one line of JSON, whether the vault that holds the bloc's
secrets is initialized and sealed, how many unseal shares its key was split
into, how many of them open it, and how many it has taken so far.

"vault" is "inception" for the vault that runs on the bastion, which
'ocfp vault start' opens. It is "management" for the vault that the
environment in "env" deploys with the kit in "kit". Once the bloc's secrets
have moved into that vault, 'ocfp vault unseal' opens it. The kit's unseal
addon opens it only while Genesis keeps its own secrets in another vault. A
management vault can have several nodes, each with a seal of its own, and
this command reads the one that the bloc's vault address reaches.

The command sends no token, asks for no key, and changes nothing. It writes
no log file. When the vault cannot be read within 5 seconds, it writes
nothing to stdout and a line with a code, such as VAULT_UNREACHABLE, to
stderr, and exits 2. A vault that is sealed is an answer and exits 0.`,
		Example: `  ocfp vault seal-status
  ocfp vault seal-status lab --output json`,
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBlocRead(cmd, deps, "vault seal-status", output, args, deps.sealTime,
				func(ctx context.Context, bloc string) (any, error) {
					return vaultinspect.Seal(ctx, bloc, deps.now(), deps.seal, deps.kit)
				})
		},
	}

	cmd.Flags().StringVar(&output, "output", "json", "output format: json")

	return cmd
}

// newVaultSealedSharesCmd creates the vault sealed-shares command.
func newVaultSealedSharesCmd(deps vaultInspectDeps) *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "sealed-shares [bloc]",
		Short: "Give the management vault's unseal shares, each encrypted to its holder",
		Long: `Print, as one line of JSON, the unseal shares of the bloc's management
vault as the migration handed them off. Each share is encrypted to the
OpenPGP public key of the person who holds it, and comes with its number
and the holder's name and key fingerprint. Only the holder's private key
opens it, with 'base64 -d' piped to 'gpg --decrypt'.

A sealed vault answers nothing, so the holders take their copies while it
is open. The command reads that one record and changes nothing. It never
reads the plain unseal keys, and it checks that every share is encrypted.
When anything in the record is out of place, it prints none of it.

It writes no log file. When the shares cannot be given, it writes nothing
to stdout and a line with a code, such as VAULT_SHARES_NONE for a bloc
whose shares were never handed off, to stderr, and exits 2.`,
		Example: `  ocfp vault sealed-shares
  ocfp vault sealed-shares lab --output json`,
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInspect(cmd, deps, "vault sealed-shares", output, args, deps.treeTime,
				func(ctx context.Context, r vaultinspect.Reader, bloc string) (any, error) {
					return vaultinspect.Shares(ctx, r, bloc, deps.now(), deps.kit)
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
