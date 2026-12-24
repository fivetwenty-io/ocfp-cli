package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

const (
	// envRequestMax bounds the request an envfiles read takes on stdin.
	envRequestMax = 4 << 10

	// envAnswerMax bounds an answer, so it fits one reply over the bus.
	envAnswerMax = 480 << 10
)

// envAnswer is the one line an envfiles verb writes: the read's answer, or
// the code of its refusal.
type envAnswer struct {
	OK   json.RawMessage `json:"ok,omitempty"`
	Code string          `json:"code,omitempty"`
}

// NewEnvFilesCmd creates the envfiles command group, which reads the host's
// Genesis environment files with their literal secrets masked.
func NewEnvFilesCmd() *cobra.Command { return newEnvFilesCmd(jobexec.HostEnvFiles()) }

func newEnvFilesCmd(files jobexec.EnvFiles) *cobra.Command {
	group := &cobra.Command{
		Use:   "envfiles",
		Short: "Read the Genesis environment files of this host",
		Long: "Read the env and ops files of the deployment repositories under DEPLOYMENTS_DIR or\n" +
			"~/ocfp/deployments. Literal secrets are masked. A request is one JSON object on stdin,\n" +
			"and the answer is one line of JSON.",
	}

	verb := func(use, short string, takes bool, read func(context.Context, jobexec.EnvFileRequest) (any, error)) {
		var format string

		cmd := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if format != "json" {
					return fmt.Errorf("%w: %s", errBoshOutput, format)
				}

				var req jobexec.EnvFileRequest

				if takes {
					dec := json.NewDecoder(io.LimitReader(cmd.InOrStdin(), envRequestMax))
					dec.DisallowUnknownFields()

					if dec.Decode(&req) != nil {
						return writeEnvAnswer(cmd.OutOrStdout(), envAnswer{Code: "ENVFILE_REQUEST_INVALID"})
					}
				}

				got, err := read(cmd.Context(), req)
				if code := jobexec.EnvFileCode(err); code != "" {
					return writeEnvAnswer(cmd.OutOrStdout(), envAnswer{Code: code})
				}

				if err != nil {
					return err
				}

				body, err := json.Marshal(got)
				if err != nil {
					return fmt.Errorf("encode the answer: %w", err)
				}

				if len(body) > envAnswerMax {
					return writeEnvAnswer(cmd.OutOrStdout(), envAnswer{Code: "ENVFILE_TOO_LARGE"})
				}

				return writeEnvAnswer(cmd.OutOrStdout(), envAnswer{OK: body})
			},
		}
		cmd.Flags().StringVar(&format, "output", "json", "output format (json)")
		group.AddCommand(cmd)
	}

	verb("list", "List the env and ops files", false, func(ctx context.Context, _ jobexec.EnvFileRequest) (any, error) {
		return files.List(ctx)
	})
	verb("read", "Read one file, now or at a commit", true, func(ctx context.Context, req jobexec.EnvFileRequest) (any, error) {
		return files.Read(ctx, req)
	})
	verb("log", "List the commits of one file", true, func(ctx context.Context, req jobexec.EnvFileRequest) (any, error) {
		return files.Log(ctx, req)
	})
	verb("params", "Show an environment's params and the files that set them", true,
		func(ctx context.Context, req jobexec.EnvFileRequest) (any, error) {
			return files.Params(ctx, req)
		})

	return group
}

func writeEnvAnswer(w io.Writer, a envAnswer) error {
	err := json.NewEncoder(w).Encode(a)
	if err != nil {
		return fmt.Errorf("write the answer: %w", err)
	}

	return nil
}
