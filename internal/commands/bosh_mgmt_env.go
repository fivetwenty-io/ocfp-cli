package commands

import (
	"context"
	"errors"
	"fmt"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// boshMgmtEnvDeps are what bosh mgmt-env reads and writes through.
type boshMgmtEnvDeps struct {
	write    func(ctx context.Context, bloc string, overwrite bool) (jobexec.MgmtEnvFile, error)
	flagBloc func() string
	resolve  func() string
}

func hostMgmtEnvDeps() boshMgmtEnvDeps {
	return boshMgmtEnvDeps{
		write:    jobexec.WriteMgmtEnv,
		flagBloc: func() string { return viper.GetString("bloc") },
		resolve:  inventoryBloc,
	}
}

// newBoshMgmtEnvCmd creates the bosh mgmt-env command.
func newBoshMgmtEnvCmd(deps boshMgmtEnvDeps) *cobra.Command {
	var overwrite bool

	cmd := &cobra.Command{
		Use:   "mgmt-env [bloc]",
		Short: "Write the management director's Genesis env file",
		Long: `Render the env file of the bloc's management BOSH director from the bloc
config and the bloc's vault, and write it to <bloc>-mgmt.yml in the bosh
deployment repository under DEPLOYMENTS_DIR, or under ~/ocfp/deployments.
The renderer is the one the bosh.mgmt.create job uses, so this is the way
to get the file on a bastion that cannot run that job yet. Nothing is
deployed. When the repository is a git checkout the file is committed
there, and nothing is pushed.

The bloc is the argument, then --bloc, then OCFP_BLOC, then the bloc this
host is enrolled for, then the saved current bloc, or the only bloc the
config defines.

The stemcell pool that an existing file names is kept, even with
--overwrite, and only deployments.bosh.mgmt.stemcell_storage in the bloc
config moves it. When that pool can no longer take a stemcell, the
command stops and names the setting.

A file that already holds other content is left alone unless --overwrite
is given. A file that was edited by hand is left alone even then: move
the change into the bloc config's deployments.bosh.mgmt map and delete
the file.`,
		Example: `  ocfp bosh mgmt-env --bloc lab
  ocfp bosh mgmt-env lab --overwrite`,
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			bloc, err := accessBloc(args, deps.flagBloc, deps.resolve)
			if err != nil {
				return fmt.Errorf("bosh mgmt-env: %w", err)
			}

			got, err := deps.write(cmd.Context(), bloc, overwrite)
			if errors.Is(err, jobexec.ErrMgmtEnvExists) {
				return fmt.Errorf("bosh mgmt-env: %w; pass --overwrite to replace it", err)
			}

			if err != nil {
				return fmt.Errorf("bosh mgmt-env: %w", err)
			}

			line := "wrote " + got.Path
			if !got.Changed {
				line = got.Path + " is unchanged"
			}

			if got.CommitErr != nil {
				line += ", not committed: " + got.CommitErr.Error()
			}

			_, err = fmt.Fprintln(cmd.OutOrStdout(), line+got.PoolNote)

			return err
		},
	}

	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "replace an env file that holds other content")

	return cmd
}
