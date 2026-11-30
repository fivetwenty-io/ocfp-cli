package commands

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/version"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
	"github.com/spf13/cobra"
)

// The signing roots a binary can trust, as the version command's JSON
// names them. A build with the ocfp_testroots tag trusts the public test
// root, and every other build trusts the shipped roots.
const (
	signingRootsTest    = "test"
	signingRootsShipped = "shipped"
)

// signingRoots names the roots a binary trusts.
func signingRoots(testRoots bool) string {
	if testRoots {
		return signingRootsTest
	}

	return signingRootsShipped
}

// versionJSON is the machine-readable form of the version command. It carries
// the wire contract of the progress stream so that a caller can tell whether
// it understands the stream this binary writes. SigningRoots names the roots
// the binary trusts, which a bootstrap reads to tell a lab binary from a
// shipped one. Anyone holding the binary can already learn it.
type versionJSON struct {
	Version      string `json:"version"`
	BuildTime    string `json:"buildTime"`
	GitCommit    string `json:"gitCommit"`
	GoVersion    string `json:"goVersion"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	WireContract int    `json:"wireContract"`
	SigningRoots string `json:"signingRoots"`
}

// NewVersionCmd creates the version command.
func NewVersionCmd() *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:          "version",
		Short:        "Print OCFP CLI version information",
		SilenceUsage: true,
		Long: `Print the version of this OCFP CLI binary, along with the git commit it was
built from, its build time, the Go toolchain that produced it, and the
platform it targets.

A binary built with a bare "go build" reports "dev" and "unknown" for the
stamped fields; "make build" and "make install-local" embed the real values.

The JSON output also names the signing roots the binary trusts: "shipped"
for every release, or "test" for a lab build from "make build-lab", which
trusts the public test root.

This prints the same information as the --version flag.`,
		Example: `  ocfp version
  ocfp version --output json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info := version.Get()

			switch output {
			case "text":
				_, err := fmt.Fprintln(cmd.OutOrStdout(), info.String())

				return err
			case "json":
				b, err := json.Marshal(versionJSON{
					Version:      info.Version,
					BuildTime:    info.BuildTime,
					GitCommit:    info.GitCommit,
					GoVersion:    info.GoVersion,
					OS:           info.OS,
					Arch:         info.Arch,
					WireContract: progress.WireContract,
					SigningRoots: signingRoots(sigchain.TestRoots()),
				})
				if err != nil {
					return fmt.Errorf("encode version: %w", err)
				}

				_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))

				return err
			default:
				return fmt.Errorf("%w: %q (want text or json)", errVersionOutput, output)
			}
		},
	}

	cmd.Flags().StringVar(&output, "output", "text", "output format: text|json")

	return cmd
}

var errVersionOutput = errors.New("unsupported output format")
