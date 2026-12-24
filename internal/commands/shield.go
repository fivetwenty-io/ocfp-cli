package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/shieldfresh"
)

type shieldFreshnessFunc func(ctx context.Context) (shieldfresh.Report, error)

// NewShieldCmd creates the shield command group.
func NewShieldCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "shield",
		Short: "Read the bloc's SHIELD",
	}

	cmd.AddCommand(newShieldFreshnessCmd(hostShieldFreshness))

	return cmd
}

// hostShieldFreshness checks the SHIELD of the bloc this host resolves,
// through the genesis on PATH.
func hostShieldFreshness(ctx context.Context) (shieldfresh.Report, error) {
	bloc := inventoryBloc()
	if bloc == "" {
		return shieldfresh.Report{}, errNoInventoryBloc
	}

	path, err := hostGenesis(ctx)
	if err != nil {
		return shieldfresh.Report{}, err
	}

	return shieldfresh.Read(ctx, shieldfresh.Options{
		DeploymentsDir: boshinventory.HostDeploymentsDir(),
		Reader:         boshinventory.GenesisReader{Path: path},
		Keep:           blocEnvs(bloc),
		Now:            time.Now(),
	})
}

func newShieldFreshnessCmd(read shieldFreshnessFunc) *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "freshness",
		Short: "Say how old each SHIELD job's last good backup is",
		Long: `Say how old each SHIELD backup job's last good backup is. It only reads
SHIELD, and it starts no backup, restore, or other task.

The login comes from the exodus of the bloc's SHIELD environment and is
never printed. The output holds job names, the times of their last good
backups, and their status, and nothing else.

A job is stale once its newest good archive is older than twice its
schedule's interval, or older than 26 hours when the schedule does not
say how often it runs. It is critical past twice that limit, and missing
when it has no good archive. A bloc with no SHIELD environment, or whose
SHIELD exodus holds no admin login, reads as not available and exits 0.
When SHIELD cannot be read, the command writes nothing to stdout and
exits 1.

The JSON output is one line, with times in Unix seconds:

  {"available":true,"jobs":[{"name":"vault","lastSuccess":1798099200,
    "status":"fresh"}]}`,
		Example: `  ocfp shield freshness
  ocfp shield freshness --output json`,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if output != "text" && output != "json" {
				return fmt.Errorf("%w: %q (want text or json)", errBoshOutput, output)
			}

			rep, err := read(cmd.Context())
			if err != nil {
				return fmt.Errorf("shield freshness: %w", err)
			}

			if output == "json" {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(rep)
			}

			return writeFreshnessText(cmd.OutOrStdout(), rep)
		},
	}

	cmd.Flags().StringVar(&output, "output", "text", "output format: text|json")

	return cmd
}

func writeFreshnessText(w io.Writer, rep shieldfresh.Report) error {
	switch {
	case !rep.Available:
		_, err := fmt.Fprintf(w, "Backup status is not available: %s.\n", rep.Reason)

		return err
	case len(rep.Jobs) == 0:
		_, err := fmt.Fprintln(w, "SHIELD has no backup jobs.")

		return err
	}

	for _, j := range rep.Jobs {
		last := "never"
		if j.LastSuccess > 0 {
			last = time.Unix(j.LastSuccess, 0).UTC().Format(time.RFC3339)
		}

		_, err := fmt.Fprintf(w, "%s  %s  %s\n", j.Name, j.Status, last)
		if err != nil {
			return err
		}
	}

	return nil
}
