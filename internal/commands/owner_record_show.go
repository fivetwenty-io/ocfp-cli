package commands

import (
	"encoding/json"

	"github.com/spf13/cobra"
)

// newOwnerRecordShowCmd creates "owner-record show", which prints the
// stored signed form. The owner needs it to sign a release, since a release
// names every field of the record it gives up.
func newOwnerRecordShowCmd(newStore ownerStoreFunc, defaultDir string) *cobra.Command {
	var dir string

	cmd := &cobra.Command{
		Use:   "show",
		Short: "Print the stored signed owner record",
		Long: `Print the stored signed owner record as one JSON document on one line.

The record holds no secret. A directory that holds no record is refused with
OWNER_RECORD_MISSING, and a stored record that does not verify with
OWNER_RECORD_INVALID.`,
		Example:       `  ocfp owner-record show`,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			const what = "owner-record show"

			if err := absoluteFlag("--dir", dir); err != nil {
				return failed(cmd, what, 1, err)
			}

			if err := refuseDefaultReach("--dir", dir, defaultDir); err != nil {
				return failed(cmd, what, 1, err)
			}

			sf, _, err := newStore(dir).Read(cmd.Context())
			if err != nil {
				return ownerFailed(cmd, what, err)
			}

			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(sf); err != nil {
				return failed(cmd, what, 1, err)
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&dir, "dir", defaultDir, "absolute path of the directory that holds the owner record")

	return cmd
}
