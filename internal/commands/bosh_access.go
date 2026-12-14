package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshaccess"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// accessBlocName is the form of a bloc name that bosh access accepts.
var accessBlocName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// errAccessBlocConflict is returned when the bloc argument and --bloc name
// different blocs.
var errAccessBlocConflict = errors.New("the bloc argument and --bloc name different blocs")

// errAccessBlocName is returned for a bloc argument that is not a bloc
// name.
var errAccessBlocName = errors.New("the bloc is not a bloc name")

// accessReadFunc reads the access record of bloc's directors, logging to
// log by director and key names only.
type accessReadFunc func(ctx context.Context, bloc string, log *zap.SugaredLogger) (boshaccess.Access, error)

// boshAccessDeps are what bosh access reads from: the access records, the
// --bloc flag, the bloc the host resolves without one, and the logger.
type boshAccessDeps struct {
	read     accessReadFunc
	flagBloc func() string
	resolve  func() string
	log      func() *zap.SugaredLogger
}

// hostAccessDeps reads the host's access records through the genesis on
// PATH, and its bloc as bosh inventory resolves it.
func hostAccessDeps() boshAccessDeps {
	return boshAccessDeps{
		read:     hostAccess,
		flagBloc: func() string { return viper.GetString("bloc") },
		resolve:  inventoryBloc,
		log:      logger.Get,
	}
}

// hostAccess reads the access record of bloc's directors from the
// repositories under the host's deployments directory, through the genesis
// on PATH.
func hostAccess(ctx context.Context, bloc string, log *zap.SugaredLogger) (boshaccess.Access, error) {
	path, err := hostGenesis(ctx)
	if err != nil {
		return boshaccess.Access{}, err
	}

	return readBlocAccess(ctx, bloc, boshinventory.HostDeploymentsDir(), boshinventory.GenesisReader{Path: path},
		jobexec.MgmtPending(config.StateHome()), log)
}

// readBlocAccess reads the access record of bloc's own directors under
// root through r, leaving out a director pending names. No other bloc's
// director is asked.
func readBlocAccess(ctx context.Context, bloc, root string, r boshinventory.ExodusReader,
	pending func(dir, env string) bool, log *zap.SugaredLogger,
) (boshaccess.Access, error) {
	return boshaccess.Read(ctx, boshaccess.Options{
		DeploymentsDir: root,
		Reader:         r,
		Keep:           blocEnvs(bloc),
		Pending:        pending,
		Log:            log,
	})
}

// accessBloc resolves the bloc of bosh access: the argument, which must
// agree with --bloc when both are given, and otherwise the bloc the host
// resolves.
func accessBloc(args []string, flagBloc, resolve func() string) (string, error) {
	var bloc string

	if len(args) == 1 {
		bloc = args[0]

		if flag := flagBloc(); flag != "" && flag != bloc {
			return "", errAccessBlocConflict
		}
	} else {
		bloc = resolve()
	}

	if bloc == "" {
		return "", errNoInventoryBloc
	}

	if !accessBlocName.MatchString(bloc) {
		return "", errAccessBlocName
	}

	return bloc, nil
}

// newBoshAccessCmd creates the bosh access command.
func newBoshAccessCmd(deps boshAccessDeps) *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "access [bloc]",
		Short: "Print how to reach the bloc's directors with their read-only client",
		Long: `Print, as one line of JSON, how a reader reaches each BOSH director of
the bloc with that director's read-only UAA client: the director's URL
and CA certificate, its UAA's URL and CA certificate, and the client's
id and secret. The output carries a credential, so only the reader that
asked should see it.

The bloc is the argument, then --bloc, then OCFP_BLOC, then the bloc
this host is enrolled for, then the saved current bloc, or the only bloc
the config defines. An argument and --bloc that name different blocs are
refused. The directors are found as bosh inventory finds them: the
environments of the bosh repositories under DEPLOYMENTS_DIR, or under
~/ocfp/deployments, named <bloc>-mgmt, <bloc>-ocf, or any env named
under either. A mgmt director that is not built yet is left out.

Each director's values come from its exodus, read as
"genesis <env> lookup --exodus ." in its repository, under the keys
url, ca_cert, uaa_url, uaa_ca_cert, bloc_worker_client_id, and
bloc_worker_client_secret. The client is the bosh kit's bloc worker
client, whose only authority is bosh.read. The admin client is never
read.

  {"directors":[{"name":"lab-mgmt","url":"https://10.0.0.6:25555",
    "caCert":"...","uaaUrl":"https://10.0.0.6:8443","uaaCaCert":"...",
    "clientId":"bloc_worker","clientSecret":"..."}]}

The command answers every director or none. When a director's exodus
lacks one of the keys, or holds a value that cannot be used, it writes
"bosh access: DIRECTOR_ACCESS_MISSING: ..." to stderr, naming the
director and the keys, and exits 2. When a director's exodus cannot be
read, when no bloc resolves, or when genesis is not on PATH, it exits 1.
In every case a failure writes nothing to stdout. A bloc with no
director writes an empty list and exits 0.

No log line, stderr line, or error names a value, only director and key
names, and the command writes no log file.`,
		Example: `  ocfp bosh access
  ocfp bosh access lab --output json`,
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "json" {
				return fmt.Errorf("bosh access: %w: %q (want json)", errBoshOutput, output)
			}

			bloc, err := accessBloc(args, deps.flagBloc, deps.resolve)
			if err != nil {
				return fmt.Errorf("bosh access: %w", err)
			}

			access, err := deps.read(cmd.Context(), bloc, deps.log())
			if err != nil {
				return accessFailure(cmd, err)
			}

			b, err := json.Marshal(access)
			if err != nil {
				return fmt.Errorf("bosh access: encode the record: %w", err)
			}

			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))

			return err
		},
	}

	cmd.Flags().StringVar(&output, "output", "json", "output format: json")

	return cmd
}

// accessFailure reports a read of the access record that failed. A refusal
// for a missing access key is written to stderr with its code and exits
// 2, and any other failure exits 1.
func accessFailure(cmd *cobra.Command, err error) error {
	if errors.Is(err, boshaccess.ErrMissing) {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "bosh access: %v\n", err)

		return &ExitError{Code: 2, Err: err}
	}

	return fmt.Errorf("bosh access: %w", err)
}
