package commands

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

// errBlocConfigOutput is returned for an --output that bloc-config cannot
// write.
var errBlocConfigOutput = errors.New("unsupported output format")

// NewBlocConfigCmd creates the bloc-config command group, which reads the
// host bloc's definition.
func NewBlocConfigCmd() *cobra.Command {
	return newBlocConfigCmd(jobexec.ReadBlocDefinition, inventoryBloc)
}

func newBlocConfigCmd(read func(configFile, bloc string) (jobexec.BlocDefinition, error), resolve func() string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bloc-config",
		Short: "Read the bloc's definition without its secrets",
	}

	var output string

	show := &cobra.Command{
		Use:   "show",
		Short: "Print the bloc's definition and what is wrong with it",
		Long: `Print, as one line of JSON, the definition of the bloc this host serves,
section by section, with each problem a check of it finds. No secret value
is printed; a secret says only whether it is set.

The bloc is --bloc, then OCFP_BLOC, then the bloc this host is enrolled
for, then the saved current bloc, or the only bloc the config defines.`,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if output != "json" {
				return fmt.Errorf("bloc-config show: %w: %q (want json)", errBlocConfigOutput, output)
			}

			bloc := resolve()
			if bloc == "" {
				return fmt.Errorf("bloc-config show: %w", errNoInventoryBloc)
			}

			d, err := read("", bloc)
			if err != nil {
				return fmt.Errorf("bloc-config show: %w", err)
			}

			b, err := json.Marshal(d)
			if err != nil {
				return fmt.Errorf("bloc-config show: encode the definition: %w", err)
			}

			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))

			return err
		},
	}

	show.Flags().StringVar(&output, "output", "json", "output format: json")
	cmd.AddCommand(show)

	return cmd
}
