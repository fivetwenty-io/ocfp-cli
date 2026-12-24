package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshaccess"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshread"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

var (
	errReadKind     = errors.New("there is no such read")
	errReadDirector = errors.New("--director must name a director")
)

// boshReadFunc makes one read of bloc's director, logging by director and
// key names only.
type boshReadFunc func(ctx context.Context, bloc, director string, kind boshread.Kind, log *zap.SugaredLogger) (boshread.Result, error)

// boshReadDeps are what bosh read reads from.
type boshReadDeps struct {
	read     boshReadFunc
	flagBloc func() string
	resolve  func() string
	log      func() *zap.SugaredLogger
}

func hostReadDeps() boshReadDeps {
	access := hostAccessDeps()

	return boshReadDeps{read: hostRead, flagBloc: access.flagBloc, resolve: access.resolve, log: access.log}
}

// hostRead makes the read with the director's admin client, which it finds
// in the exodus of the director's own environment.
func hostRead(ctx context.Context, bloc, director string, kind boshread.Kind, log *zap.SugaredLogger) (boshread.Result, error) {
	path, err := hostGenesis(ctx)
	if err != nil {
		return boshread.Result{}, err
	}

	login, err := boshaccess.ReadAdmin(ctx, boshaccess.Options{
		DeploymentsDir: boshinventory.HostDeploymentsDir(),
		Reader:         boshinventory.GenesisReader{Path: path},
		Keep:           blocEnvs(bloc),
		Pending:        jobexec.MgmtPending(config.StateHome()),
		Log:            log,
	}, director)
	if err != nil {
		return boshread.Result{}, err
	}

	return boshread.Read(ctx, login, kind)
}

func readKinds() string {
	out := make([]string, 0, len(boshread.Kinds()))
	for _, k := range boshread.Kinds() {
		out = append(out, string(k))
	}

	return strings.Join(out, ", ")
}

// newBoshReadCmd creates the bosh read command.
func newBoshReadCmd(deps boshReadDeps) *cobra.Command {
	var output, director string

	cmd := &cobra.Command{
		Use:   "read <kind> [bloc]",
		Short: "Print one of a director's administrator-only listings",
		Long: `Print, as one line of JSON, one listing of a BOSH director of the bloc
that the director shows only to its administrator. It uses the admin
client that genesis uses, from the director environment's exodus, and it
never prints or logs that client.

The kinds are a closed list: ` + readKinds() + `. Each is a fixed set
of GET requests with no path or query of the caller's, none starts a
director task, and the output holds only named fields. The variables
listing gives each variable's name and id and never its value. The
cleanup listings preview what a cleanup would remove and remove nothing.

A listing that asks each deployment names in "skipped" those that did not
answer.`,
		Example:       `  ocfp bosh read orphan-disks --director lab-mgmt`,
		Args:          cobra.RangeArgs(1, 2),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "json" {
				return fmt.Errorf("bosh read: %w: %q (want json)", errBoshOutput, output)
			}

			kind := boshread.Kind(args[0])
			if !slices.Contains(boshread.Kinds(), kind) {
				return fmt.Errorf("bosh read: %w (want one of %s)", errReadKind, readKinds())
			}

			if !accessBlocName.MatchString(director) {
				return fmt.Errorf("bosh read: %w", errReadDirector)
			}

			bloc, err := accessBloc(args[1:], deps.flagBloc, deps.resolve)
			if err != nil {
				return fmt.Errorf("bosh read: %w", err)
			}

			result, err := deps.read(cmd.Context(), bloc, director, kind, deps.log())
			if errors.Is(err, boshaccess.ErrMissing) {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "bosh read: %v\n", err)

				return &ExitError{Code: 2, Err: err}
			}

			if err != nil {
				return fmt.Errorf("bosh read: %w", err)
			}

			b, err := json.Marshal(result)
			if err != nil {
				return fmt.Errorf("bosh read: encode the listing: %w", err)
			}

			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))

			return err
		},
	}

	cmd.Flags().StringVar(&director, "director", "", "the director's environment name")
	cmd.Flags().StringVar(&output, "output", "json", "output format: json")

	return cmd
}
