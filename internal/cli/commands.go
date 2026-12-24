// Package cli implements the root command and subcommand registration for the OCFP CLI.
package cli

import (
	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/spf13/cobra"
)

// RegisterCommands adds all subcommands to the root command.
func RegisterCommands(root *cobra.Command) {
	// Core provisioning commands
	root.AddCommand(commands.NewBootstrapCmd())
	root.AddCommand(commands.NewConfigureCmd())
	root.AddCommand(commands.NewTeardownCmd())
	root.AddCommand(commands.NewStateCmd()) // State command with sync subcommand

	// Environment and access commands
	root.AddCommand(commands.NewSSHCmd())
	root.AddCommand(commands.NewSCPCmd())
	root.AddCommand(commands.NewRSyncCmd())
	root.AddCommand(commands.NewEnvCmd())
	root.AddCommand(commands.NewBlocCmd())

	// Operational commands
	root.AddCommand(commands.NewInitCmd())
	root.AddCommand(commands.NewTestCmd())
	root.AddCommand(commands.NewVaultCmd())
	root.AddCommand(commands.NewFirstRunCmd())
	root.AddCommand(commands.NewWorkerCmd())
	root.AddCommand(commands.NewLBCmd())
	root.AddCommand(commands.NewScaleCmd())
	root.AddCommand(commands.NewBackupCmd())
	root.AddCommand(commands.NewRestoreCmd())

	// CLI housekeeping: the config group owns the on-disk layout; the bare
	// migrate alias is hidden and deprecated in favor of `config migrate`.
	root.AddCommand(commands.NewConfigCmd())
	root.AddCommand(commands.NewMigrateCmd())

	// Networking / Public IPs
	root.AddCommand(commands.NewPublicIPsCmd())

	// Networking / DNS
	root.AddCommand(commands.NewEndpointsCmd())

	// Provider and utility commands
	root.AddCommand(commands.NewProviderCmd())
	root.AddCommand(commands.NewTmuxCmd())
	root.AddCommand(commands.NewBastionCmd())
	root.AddCommand(commands.NewArtifactsCmd())
	root.AddCommand(commands.NewPrecompileCmd())

	// PVE-specific operational commands
	root.AddCommand(commands.NewPVECmd())

	// Logging and diagnostics
	root.AddCommand(commands.NewLogsCmd())

	// Version reporting
	root.AddCommand(commands.NewVersionCmd())

	// The BOSH directors this host deploys
	root.AddCommand(commands.NewBoshCmd())
	root.AddCommand(commands.NewBlocConfigCmd())
	root.AddCommand(commands.NewEnvFilesCmd())
	root.AddCommand(commands.NewShieldCmd())

	// Signed jobs and the owner record they are checked against
	root.AddCommand(commands.NewJobCmd())
	root.AddCommand(commands.NewOwnerRecordCmd())
}

// Placeholder implementations for commands not yet created
// These will be replaced with actual implementations
