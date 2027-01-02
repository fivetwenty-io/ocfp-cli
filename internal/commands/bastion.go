package commands

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion"
	bastionproviders "github.com/fivetwenty-io/ocfp-cli/internal/bastion/providers"
	bastionssh "github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/scripts"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// NewBastionCmd creates the bastion command.
func NewBastionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bastion <action>",
		Short: "Bastion host management",
		Long: `Manage bastion host operations and configuration.

"bastion init" runs the same code as "ocfp init bastion", including four of its five modes (--genesis, --ocfp, --vault-boot-unit, and --worker, at most one) and its check for whether it runs on the bastion itself. It asks no confirmation, and --force means reinstall the ocfp CLI. Like "ocfp init bastion", it makes a dry run when the config file sets init.dry_run, and an explicit --dry-run=false wins over that. The config file's top-level dry-run key can only ask for a dry run, never turn off the one init.dry_run asks for. The mode flags apply only to "bastion init".

"bastion registration" writes the bloc registration file, which "bastion init" writes once it records the bastion's host key, for a bloc that was bootstrapped before the file existed. It reads the host key fingerprint the bootstrap recorded in the bloc's vault and checks it against the host key the bastion presents now. It refuses, and writes nothing, when the vault holds no fingerprint, when the bastion can't be reached, or when the keys differ. The file lands at $XDG_DATA_HOME/ocfp/<bloc>/registration.json, byte for byte as the bootstrap writes it.

The config-only mode is not offered here, because --config is the global flag that names the configuration file for every command, and "bastion init", "bastion provision", and "bastion recycle" all read it. To copy the workstation's configuration files to the bastion, run "ocfp init bastion --config".`,
		Aliases:                []string{},
		SuggestFor:             []string{},
		GroupID:                "",
		Example:                "",
		ValidArgs:              []string{},
		ValidArgsFunction:      nil,
		Args:                   cobra.MinimumNArgs(1),
		ArgAliases:             []string{},
		BashCompletionFunction: "",
		Deprecated:             "",
		Annotations:            map[string]string{},
		Version:                "",
		PersistentPreRun:       nil,
		PersistentPreRunE:      nil,
		PreRun:                 nil,
		PreRunE:                nil,
		Run:                    nil,
		RunE:                   runBastionCmd,
		PostRun:                nil,
		PostRunE:               nil,
		PersistentPostRun:      nil,
		PersistentPostRunE:     nil,
		FParseErrWhitelist: cobra.FParseErrWhitelist{
			UnknownFlags: false,
		},
		CompletionOptions: cobra.CompletionOptions{
			DisableDefaultCmd:   false,
			DisableNoDescFlag:   false,
			DisableDescriptions: false,
			HiddenDefaultCmd:    false,
		},
		TraverseChildren:           false,
		Hidden:                     false,
		SilenceErrors:              false,
		SilenceUsage:               false,
		DisableFlagParsing:         false,
		DisableAutoGenTag:          false,
		DisableFlagsInUseLine:      false,
		DisableSuggestions:         false,
		SuggestionsMinimumDistance: 0,
	}

	// Flags align with SSH/SCP commands for consistency
	cmd.Flags().String("user", "ubuntu", "SSH username for bastion connection")
	cmd.Flags().String("key", "", "Path to SSH private key")
	cmd.Flags().String("bloc", "", "Bloc name for configuration")
	cmd.Flags().Bool("dry-run", false, "Preview actions without executing remote changes")
	cmd.Flags().Bool("force", false, "Reinstall the ocfp CLI even when the bastion already has the wanted version")
	cmd.Flags().Bool("archive", false, "recycle: require the archive that survives the VM; needs --archive-storage")
	cmd.Flags().String("archive-storage", "", "recycle: archive the bastion to this backup-capable storage before it is destroyed (PVE only)")
	cmd.Flags().Bool("yes", false, "recycle: skip the confirmation prompt")
	cmd.Flags().Bool("abort", false, "recycle: walk back a recycle in progress")
	cmd.Flags().Bool("safety-copy-taken", false,
		"recycle: confirm you already hold a copy of the OS disk, so the recycle need not take one")
	cmd.Flags().Bool("stop-before-retire", false,
		"recycle: pause once the replacement holds the data disk, before the original is destroyed")

	// Bind to viper for reuse
	bindFlagsOnRun(cmd, map[string]string{
		"ssh.user": "user",
		"ssh.key":  "key",
		"bloc":     "bloc",
		"dry-run":  "dry-run",
	})
	_ = viper.BindPFlag("bastion.init.force", cmd.Flags().Lookup("force"))

	cmd.Flags().Bool("genesis", false, "init: only install/update Genesis and related components")
	cmd.Flags().Bool("ocfp", false, "init: only install/update the ocfp CLI binary")
	cmd.Flags().Bool("vault-boot-unit", false, "init: only install and enable the inception vault boot unit")
	cmd.Flags().Bool("worker", false, "init: only set up the bloc worker's enrollment, and refuse with no enrollment address")

	return cmd
}

func runBastionCmd(cmd *cobra.Command, args []string) error {
	log := logger.WithOperation("bastion")
	action := args[0]

	err := refuseModeFlagsFor("ocfp bastion", action, "init", "ocfp bastion init", activeModeNames(bastionModeFlagValues(cmd)))
	if err != nil {
		return err
	}

	switch action {
	case "init":
		return bastionInit(cmd)
	case "provision":
		return bastionProvision(cmd, log)
	case "recycle":
		return bastionRecycle(cmd, log)
	case "registration":
		return bastionRegistration(cmd)
	default:
		return ErrUnknownBastionAction(action)
	}
}

// bastionModeFlagValues reads the mode flags "bastion init" offers. The
// config-only mode is not among them, because --config is the root flag that
// names the configuration file.
func bastionModeFlagValues(cmd *cobra.Command) bastionModeFlags {
	var flags bastionModeFlags

	flags.genesis, _ = cmd.Flags().GetBool("genesis")
	flags.ocfp, _ = cmd.Flags().GetBool("ocfp")
	flags.vaultBootUnit, _ = cmd.Flags().GetBool("vault-boot-unit")
	flags.worker, _ = cmd.Flags().GetBool("worker")

	return flags
}

// bastionModeFromFlags selects the mode the command's flags ask for.
func bastionModeFromFlags(cmd *cobra.Command) (bastionInitMode, error) {
	return selectBastionMode(bastionModeFlagValues(cmd))
}

func bastionInit(cmd *cobra.Command) error {
	ctx := cmd.Context()

	mode, err := bastionModeFromFlags(cmd)
	if err != nil {
		return err
	}

	// Get bloc name from viper (bound to --bloc flag)
	blocName := viper.GetString("bloc")
	if blocName == "" {
		return ErrBlocIsRequired
	}

	// Load configuration
	cfg, err := config.LoadWithParams(viper.GetString("config"), blocName)
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	// No prompt here, and --force keeps its meaning of reinstalling the CLI.
	// runBastionInit logs the completion, so this does not log it again.
	return runBastionInitFn(ctx, cfg, mode, bastionRunParams{
		force:   viper.GetBool("bastion.init.force"),
		dryRun:  bastionInitDryRun(cmd),
		verbose: false, parallel: false, resume: false, reboot: false,
	})
}

// bastionInitDryRun settles whether "ocfp bastion init" makes a dry run,
// by the rule "ocfp init bastion" uses. A --dry-run on the command line
// wins either way. Without one, the config file's init.dry_run asks for a
// dry run, and so does its top-level dry-run key, which this command has
// always read. Neither key can turn off a dry run the other asks for, so a
// config that asks for dry runs never gets a real one from either command.
func bastionInitDryRun(cmd *cobra.Command) bool {
	return settleDryRun(cmd, "init.dry_run", "dry-run")
}

// writeRegistrationFromRecordFn is the registration file writer. Tests swap
// it for a fake.
var writeRegistrationFromRecordFn = bastion.WriteRegistrationFromRecord

// bastionSSHPort is the port the registration command scans on the bastion.
const bastionSSHPort = "22"

// bastionRegistration writes the bloc registration file from the host key
// the bloc's vault records, after checking that key against the bastion.
func bastionRegistration(cmd *cobra.Command) error {
	blocName := viper.GetString("bloc")
	if blocName == "" {
		return ErrBlocIsRequired
	}

	cfg, err := config.LoadWithParams(viper.GetString("config"), blocName)
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	bastionContext, err := tryDiscoverBastionContext(blocName, viper.GetString("ssh.key"), viper.GetString("ssh.user"))
	if err != nil {
		return fmt.Errorf("finding the bastion: %w", err)
	}

	if bastionContext == nil || bastionContext.IP == "" {
		return ErrBastionAddressUnknown
	}

	path, err := writeRegistrationFromRecordFn(cmd.Context(), bastion.LiveRegistrationSources(),
		blocName, cfg.Provider, net.JoinHostPort(bastionContext.IP, bastionSSHPort))
	if err != nil {
		return fmt.Errorf("writing the bloc registration file: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Wrote the bloc registration file %s. Choose it in the bloc registration form "+
		"to fill in the bloc name, the provider, and the bastion host key.\n", path)

	return nil
}

func bastionProvision(cmd *cobra.Command, log logger.Logger) error {
	bastionContext, err := GetBastionContext(cmd, log)
	if err != nil {
		return fmt.Errorf("failed to get bastion context: %w", err)
	}

	scriptPath, err := FindProvisionScript("bastion")
	if err != nil {
		return fmt.Errorf("cannot find bastion provision script: %w", err)
	}

	if viper.GetBool("dry-run") {
		log.Infof("[dry-run] would copy %s to %s@%s:/tmp/provision-bastion.pl and run it",
			scriptPath, bastionContext.User, bastionContext.IP)

		return nil
	}

	// Load provider config env vars so bloc-level settings (bridge, storage
	// pool, ISO storage) flow into the remote execution environment even when
	// the operator has not manually exported them.  Operator-exported values
	// always take precedence (BuildEnvironmentVariables checks os.Getenv and
	// skips vars that are already set there).
	configEnv := loadProviderEnv(cmd, log)

	// Copy and execute script
	err = copyAndExecuteScript(
		bastionContext,
		scriptPath,
		"/tmp/provision-bastion.pl",
		"bastion provision",
		"~/provision.log",
		configEnv,
		log,
	)
	if err != nil {
		return err
	}

	return nil
}

// loadProviderEnv loads the PrepareEnvironment map from the bloc's bastion
// initializer.  Returns an empty map on any error so callers fall back to
// the operator-environment-only path gracefully.
func loadProviderEnv(_ *cobra.Command, log logger.Logger) map[string]string {
	blocName := viper.GetString("bloc")
	if blocName == "" {
		return map[string]string{}
	}

	cfg, err := config.LoadWithParams(viper.GetString("config"), blocName)
	if err != nil {
		log.Warnf("Cannot load bloc config for env preparation: %v", err)

		return map[string]string{}
	}

	provider := cfg.Provider
	if provider == "" {
		provider = cfg.IaaS
	}

	init, err := newBastionInitializer(provider, cfg)
	if err != nil {
		log.Warnf("Cannot create bastion initializer for env preparation: %v", err)

		return map[string]string{}
	}

	return init.PrepareEnvironment()
}

// newBastionInitializer returns the provider-specific bastion initializer for the given
// provider name and bloc config.  Mirrors the switch in bastion.Manager.getProviderInitializer.
//
//nolint:ireturn // returning interface type is intentional for provider pluggability
func newBastionInitializer(provider string, cfg *config.Config) (bastionproviders.BastionInitializer, error) {
	switch strings.ToLower(provider) {
	case "pve":
		return bastionproviders.NewPVEBastionInit(cfg), nil
	case "aws":
		return bastionproviders.NewAWSBastionInit(cfg), nil
	case "stackit":
		return bastionproviders.NewStackitBastionInit(cfg), nil
	case "azure":
		return bastionproviders.NewAzureBastionInit(cfg), nil
	case "gcp":
		return bastionproviders.NewGCPBastionInit(cfg), nil
	case "openstack":
		return bastionproviders.NewOpenStackBastionInit(cfg), nil
	case "vmware", "vsphere":
		return bastionproviders.NewVMwareBastionInit(cfg), nil
	default:
		return nil, fmt.Errorf("unsupported provider for bastion init: %q", provider)
	}
}

// BastionContext holds the connection details for a bastion host.
type BastionContext struct {
	IP           string
	User         string
	SSHKeyOption string
}

// GetBastionContext discovers or constructs the bastion host connection details for the current bloc.
func GetBastionContext(_cmd *cobra.Command, log logger.Logger) (*BastionContext, error) {
	user := viper.GetString("ssh.user")
	key := viper.GetString("ssh.key")
	blocName := viper.GetString("bloc")

	// Attempt discovery when bloc/provider are available
	if blocName != "" {
		ctx, err := tryDiscoverBastionContext(blocName, key, user)
		if err == nil && ctx != nil {
			return ctx, nil
		}
	}

	// Fallback placeholder context to match existing tests and allow dry-runs
	if log != nil {
		log.Warnf("Bastion context discovery not fully available - using placeholder values")
	}

	return buildPlaceholderContext(user, key), nil
}

func tryDiscoverBastionContext(blocName, key, user string) (*BastionContext, error) {
	cfg, err := config.LoadWithParams(viper.GetString("config"), blocName)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	// Resolve the SSH key up front; every path below needs it.
	if key == "" {
		k, kerr := findSSHKey(blocName, cfg)
		if kerr == nil {
			key = k
		}
	}

	// Fall back to the configured bastion SSH user (defaults to "ubuntu") when
	// no --user flag was supplied, so the context has a usable login.
	if user == "" {
		user = cfg.Bastion.SSHUser
	}

	// Explicit operator override wins and short-circuits provider discovery.
	// bastion_ip is the documented reachable entry point (e.g. tailscale IP)
	// for bastions whose provider-side address is not routable from the
	// operator. Honoring it here avoids a needless provider API round-trip
	// and works even when the provider client cannot initialize.
	if ip := strings.TrimSpace(cfg.BastionIP); ip != "" {
		return &BastionContext{
			IP:           ip,
			User:         user,
			SSHKeyOption: strings.TrimSpace(key),
		}, nil
	}

	if cfg.Provider == "" && cfg.IaaS == "" {
		return nil, ErrNoProviderConfigured
	}

	ctx := context.Background()

	provider, err := initializeBastionProvider(ctx, cfg)
	if err != nil {
		return nil, err
	}

	bastionIP, err := getBastionIP(ctx, provider, blocName)
	if err != nil || bastionIP == "" {
		return nil, err
	}

	return &BastionContext{
		IP:           bastionIP,
		User:         user,
		SSHKeyOption: strings.TrimSpace(key),
	}, nil
}

//nolint:ireturn
func initializeBastionProvider(ctx context.Context, cfg *config.Config) (cpi.Provider, error) {
	provider, err := cpi.GetProvider(cfg.Provider)
	if err != nil {
		return nil, fmt.Errorf("failed to get provider: %w", err)
	}

	err = provider.Initialize(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize provider: %w", err)
	}

	return provider, nil
}

func buildPlaceholderContext(user, key string) *BastionContext {
	return &BastionContext{
		IP:           "placeholder-ip",
		User:         user,
		SSHKeyOption: strings.TrimSpace(key),
	}
}

// FindProvisionScript locates a provisioning script by name in standard search paths.
func FindProvisionScript(scriptName string) (string, error) {
	// Get the directory where the binary is located
	execPath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("failed to get executable path: %w", err)
	}

	execDir := filepath.Dir(execPath)

	home, _ := homeDir()

	// Look for the script in various locations
	searchPaths := []string{
		filepath.Join("scripts", "provision", scriptName),
		filepath.Join(execDir, "..", "scripts", "provision", scriptName),
		filepath.Join("/opt", "ocfp", "scripts", "provision", scriptName),
		filepath.Join(home, "ocfp", "ocfp-cli", "scripts", "provision", scriptName),
	}

	for _, path := range searchPaths {
		_, err := os.Stat(path) // #nosec -- path components are from trusted config
		if err == nil {
			return path, nil
		}
	}

	// No on-disk copy (installed binary running outside a source checkout):
	// fall back to the copy embedded at build time, materialized to a temp
	// file because callers scp the path to remote hosts.
	return materializeEmbeddedScript(scriptName)
}

// materializeEmbeddedScript writes an embedded provision script to a private
// temp file and returns its path. Returns ErrScriptNotFound when the name is
// not embedded either.
func materializeEmbeddedScript(scriptName string) (string, error) {
	data, err := scripts.Provision.ReadFile("provision/" + scriptName)
	if err != nil {
		return "", ErrScriptNotFound(scriptName)
	}

	dir, err := os.MkdirTemp("", "ocfp-provision-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp dir for embedded script: %w", err)
	}

	path := filepath.Join(dir, scriptName)

	err = os.WriteFile(path, data, 0o700) // #nosec G306 -- script must be executable
	if err != nil {
		return "", fmt.Errorf("failed to write embedded script: %w", err)
	}

	return path, nil
}

func copyAndExecuteScript(ctx *BastionContext, scriptPath, remoteScript, operationName, logPath string, configEnv map[string]string, log logger.Logger) error {
	// Copy the script to bastion
	err := copyScriptToBastion(ctx, scriptPath, remoteScript, log)
	if err != nil {
		return err
	}

	// Merge config-derived env (from PrepareEnvironment) with the operator
	// environment.  Operator-exported values take precedence: configEnv
	// entries are only used when the named var is absent from os.Getenv.
	envString := BuildEnvironmentVariables(configEnv, log)

	// Execute the script on bastion
	err = executeRemoteScript(ctx, remoteScript, envString, operationName, logPath, log)
	if err != nil {
		return err
	}

	// Cleanup remote script (best-effort)
	cleanupRemoteScript(ctx, remoteScript, log)

	return nil
}

func copyScriptToBastion(ctx *BastionContext, scriptPath, remoteScript string, log logger.Logger) error {
	// Build destination in scp format
	dest := fmt.Sprintf("%s@%s:%s", ctx.User, ctx.IP, remoteScript)

	// Reuse SCP builder/executor
	hostKey, err := bastionssh.BastionHostKeyOptions()
	if err != nil {
		return fmt.Errorf("cannot check the bastion's host key: %w", err)
	}

	scpCmd := buildSCPCommand(scriptPath, dest, ctx.SSHKeyOption, hostKey, false, "")
	log.Debugf("Copying script via: %s", strings.Join(scpCmd, " "))

	execCtx := context.Background()

	return executeSCP(execCtx, scpCmd, ctx.IP)
}

func executeRemoteScript(ctx *BastionContext, remoteScript, envString, operationName, logPath string, log logger.Logger) error {
	// B-3 fix: avoid nested single-quote quoting by base64-encoding the env
	// block.  The remote side decodes and evals it before invoking the script.
	// This sidesteps the shell-quoting depth problem entirely regardless of
	// what characters appear in env values (apostrophes, spaces, newlines, etc.).
	//
	// Security note: the base64 blob is still visible in `ps aux` on the local
	// machine while the SSH process runs, and is trivially decoded.  For
	// stronger isolation use SendEnv with a matching AcceptEnv on the sshd
	// side (requires sshd config change on the bastion).  The base64 path is
	// chosen here because it requires no sshd reconfiguration.
	envB64 := base64.StdEncoding.EncodeToString([]byte(envString))

	// The remote command: decode the base64 blob into a file, source it, then
	// run the Perl script.  Using a temp file for the env avoids `eval` on
	// arbitrary shell text and keeps PVE_TOKEN_SECRET off the ps command line
	// of the Perl process itself.
	// Non-login shell on purpose: under `set -e` a login shell runs
	// ~/.bash_logout on exit, where Ubuntu's clear_console fails without a
	// tty and turns a successful run into exit status 1.
	remote := fmt.Sprintf(
		"bash -c 'set -euo pipefail; _e=$(mktemp); echo %s | base64 -d > \"$_e\"; . \"$_e\"; rm -f \"$_e\"; perl %s | tee %s'",
		envB64, remoteScript, logPath,
	)

	sshCmd, err := buildBastionSSHCommand(ctx.IP, ctx.User, ctx.SSHKeyOption, "", []string{}, []string{})
	if err != nil {
		return err
	}

	sshCmd = append(sshCmd, remote)

	log.Infof("Executing %s on bastion", operationName)
	// Log without the base64 payload to prevent token secrets appearing in
	// debug output.  Only log the operation name and remote script path.
	log.Debugf("SSH exec: ssh %s@%s perl %s | tee %s (env vars encoded)", ctx.User, ctx.IP, remoteScript, logPath)

	execCtx := context.Background()

	return executeSSH(execCtx, sshCmd, ctx.IP)
}

func cleanupRemoteScript(ctx *BastionContext, remoteScript string, _ logger.Logger) {
	sshCmd, err := buildBastionSSHCommand(ctx.IP, ctx.User, ctx.SSHKeyOption, "", []string{}, []string{})
	if err != nil {
		return // best effort
	}

	sshCmd = append(sshCmd, "rm -f "+remoteScript)
	_ = executeSSH(context.Background(), sshCmd, ctx.IP) // best effort
}

// BuildEnvironmentVariables constructs shell assignment statements for remote bastion execution.
// configEnv holds values from the bloc's PrepareEnvironment call.  Operator-exported values
// (os.Getenv) take precedence: a configEnv entry is only used when the named var is not already
// set in the process environment.
//
// The resulting string is NOT interpolated directly into a shell command line;
// executeRemoteScript base64-encodes it and decodes+sources it on the remote side, which
// eliminates all shell-quoting depth issues (B-3 fix).
func BuildEnvironmentVariables(configEnv map[string]string, _log logger.Logger) string {
	var envVars []string

	// Ordered list of every var name forwarded to the bastion.
	// Operator env takes precedence; configEnv fills in what the operator left unset.
	varNames := []string{
		// OCFP common vars - always forwarded regardless of provider.
		"OCFP_BLOC",
		"OCFP_PROVIDER",

		// STACKIT provider vars.
		"STACKIT_PROJECT_ID",
		"STACKIT_ORG_ID",
		"STACKIT_REGION",

		// PVE provider vars.
		// PVE_HOST, PVE_NODE, PVE_TOKEN_ID, PVE_TOKEN_SECRET are read by the
		// provision/bastion Perl script via $ENV{...} for environment validation
		// logging and any PVE API calls it makes.
		// PVE_BRIDGE, PVE_STORAGE_POOL, and PVE_ISO_STORAGE allow the script
		// to receive operator-specific storage/network topology without
		// hard-coding defaults.
		"PVE_HOST",
		"PVE_NODE",
		"PVE_TOKEN_ID",
		"PVE_TOKEN_SECRET",
		"PVE_BRIDGE",
		"PVE_STORAGE_POOL",
		"PVE_ISO_STORAGE",
	}

	for _, name := range varNames {
		appendEnvVar(&envVars, name, configEnv)
	}

	return strings.Join(envVars, "\n")
}

// appendEnvVar resolves a value for name: operator env (os.Getenv) wins;
// configEnv supplies the fallback from the bloc PrepareEnvironment map.
// When the resolved value is non-empty, a shell assignment line
// (NAME='value') is appended to *vars.  Single quotes inside the value are
// escaped with the standard shell idiom so the sourced file is safe even
// when values contain apostrophes.
func appendEnvVar(vars *[]string, name string, configEnv map[string]string) {
	// Operator-exported value takes precedence.
	val := os.Getenv(name)
	if val == "" {
		// Fall back to the bloc config-derived value when set.
		val = configEnv[name]
	}

	if val == "" {
		return
	}

	// Escape single quotes inside the value: end quote, escaped quote, reopen quote.
	escaped := strings.ReplaceAll(val, "'", `'\''`)
	*vars = append(*vars, fmt.Sprintf("%s='%s'", name, escaped))
}

// bastionRecycle replaces the bastion's operating system, carrying its
// persistent data disk across to the replacement.
func bastionRecycle(cmd *cobra.Command, log logger.Logger) error {
	blocName := viper.GetString("bloc")
	if blocName == "" {
		return ErrBlocIsRequired
	}

	archive, _ := cmd.Flags().GetBool("archive")
	archiveStorage, _ := cmd.Flags().GetString("archive-storage")
	yes, _ := cmd.Flags().GetBool("yes")
	abort, _ := cmd.Flags().GetBool("abort")
	stopBeforeRetire, _ := cmd.Flags().GetBool("stop-before-retire")
	safetyCopyTaken, _ := cmd.Flags().GetBool("safety-copy-taken")

	return runBastionRecycle(cmd.Context(), log, blocName, viper.GetString("config"), recycleFlags{
		archive:          archive,
		archiveStorage:   archiveStorage,
		yes:              yes,
		abort:            abort,
		stopBeforeRetire: stopBeforeRetire,
		safetyCopyTaken:  safetyCopyTaken,
	})
}
