package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion"
	bastionssh "github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/precompile"
	"github.com/fivetwenty-io/ocfp-cli/internal/security"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	// DefaultMaxWorkers is the default number of workers for parallel operations.
	DefaultMaxWorkers = 4

	// ManifestFilePerm is the file permission mode for manifest files.
	ManifestFilePerm os.FileMode = 0600

	// DeploymentDirPerm is the file permission mode for deployment directories.
	DeploymentDirPerm os.FileMode = 0750
)

var (
	validFilePathPattern = regexp.MustCompile(`^[a-zA-Z0-9/._-]+$`)
	validDNSPattern      = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9\-.])*[a-zA-Z0-9]$`)
	validUserPattern     = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9\-_])*[a-zA-Z0-9]$`)

	// ErrInitCanceled indicates the user canceled the initialization process.
	ErrInitCanceled = errors.New("initialization canceled by user")

	// ErrInitNeedsConfirmation indicates init would have prompted for
	// confirmation, but stdin is not a terminal that can answer.
	ErrInitNeedsConfirmation = errors.New("initialization needs confirmation, but stdin is not a terminal")
)

// NewInitCmd creates the init command.
func NewInitCmd() *cobra.Command {
	initFlags := &initFlags{
		force:      false,
		skipChecks: false,
		parallel:   false,
		dryRun:     false,
		resume:     false,
		verbose:    false,
		reboot:     false,
	}

	cmd := &cobra.Command{ //nolint:exhaustruct // Using zero values for optional fields
		Use:       "init [component]",
		Short:     "Initialize OCFP components",
		Long:      getInitLongDescription(),
		Example:   getInitExamples(),
		ValidArgs: []string{"aws", "gcp", "pve", "pg", "cf", "bosh", RoleBastion, KeywordAll},
		Args:      cobra.ExactArgs(1),
		RunE:      initFlags.runInit,
	}

	initFlags.addFlags(cmd)
	initFlags.bindViperFlags(cmd)

	return cmd
}

// initFlags holds all command flags for init.
type initFlags struct {
	force          bool
	yes            bool
	skipChecks     bool
	parallel       bool
	dryRun         bool
	resume         bool
	verbose        bool
	ocfpOnly       bool
	configOnly     bool
	genesisOnly    bool
	vaultBootUnit  bool
	worker         bool
	reboot         bool
	secretsBackend string

	// wouldCreate holds the directories a dry run's prerequisite step
	// would have created, which the component's checks then count as
	// present.
	wouldCreate []string

	// isTerminal reports whether stdin can answer the confirmation prompt.
	// Nil means the real check on os.Stdin; tests replace it.
	isTerminal func() bool
}

// addFlags adds all flags to the command.
func (f *initFlags) addFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.force, "force", false, "skip confirmation prompts and reinstall the ocfp CLI on the bastion")
	cmd.Flags().BoolVarP(&f.yes, "yes", "y", false,
		"answer yes to the confirmation prompt and change nothing else (needed when stdin is not a terminal)")
	cmd.Flags().BoolVar(&f.skipChecks, "skip-checks", false, "skip prerequisite validation")
	cmd.Flags().BoolVar(&f.parallel, "parallel", false, "run independent tasks in parallel")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "log each change instead of making it and change nothing; never connects to the bastion")
	cmd.Flags().BoolVar(&f.resume, "resume", false, "resume from last successful checkpoint")
	cmd.Flags().BoolVar(&f.verbose, "verbose", false, "enable verbose logging")
	cmd.Flags().BoolVar(&f.ocfpOnly, "ocfp", false, "only install/update OCFP CLI binary (for bastion init)")
	cmd.Flags().BoolVar(&f.configOnly, "config", false, "only copy the workstation's configuration files to the bastion (for bastion init, run from the workstation)")
	cmd.Flags().BoolVar(&f.genesisOnly, "genesis", false, "only install/update Genesis and related components (for bastion init)")
	cmd.Flags().BoolVar(&f.vaultBootUnit, "vault-boot-unit", false,
		"only install and enable the inception vault boot unit (for bastion init, also on a provisioned bastion)")
	cmd.Flags().BoolVar(&f.worker, "worker", false,
		"only set up the bloc worker's enrollment, and refuse with no enrollment address (for bastion init, also on a provisioned bastion)")
	cmd.Flags().BoolVar(&f.reboot, "reboot", false, "reboot bastion after successful initialization (applies updates)")
	cmd.Flags().StringVar(&f.secretsBackend, "secrets-backend", "", "genesis secrets deployment backend: openbao (default) or vault")
}

// bindViperFlags binds flags to viper.
func (f *initFlags) bindViperFlags(cmd *cobra.Command) {
	bindFlagsToViper(cmd, map[string]string{
		"init.force":                "force",
		"init.yes":                  "yes",
		"init.skip_checks":          "skip-checks",
		"init.parallel":             "parallel",
		"init.dry_run":              "dry-run",
		"init.resume":               "resume",
		"init.verbose":              "verbose",
		"init.ocfp_only":            "ocfp",
		"init.config_only":          "config",
		"init.genesis_only":         "genesis",
		"init.vault_boot_unit_only": "vault-boot-unit",
		"init.worker_only":          "worker",
		"init.reboot":               "reboot",
		"secrets_backend":           "secrets-backend",
	})

	_ = viper.BindEnv("secrets_backend", "OCFP_SECRETS_BACKEND")
}

// runInit executes the init command.
func (f *initFlags) runInit(cmd *cobra.Command, args []string) error {
	// Silence usage on execution errors
	cmd.SilenceUsage = true

	// Settle the dry run once, before anything reads it.
	f.dryRun = f.resolveDryRun(cmd)

	ctx := context.Background()
	log := logger.Get()

	component := f.getComponent(args)

	// Refuse a bad mode flag before the config load, the prerequisite
	// check, and the prompt, so nobody answers a question for a run that
	// was never going to start.
	err := f.validateModeFlagsFor(component)
	if err != nil {
		return err
	}

	cfg, err := f.loadConfig()
	if err != nil {
		return err
	}

	log.Infow("Starting initialization", "component", component, "bloc", cfg.Name)

	err = f.validatePrerequisitesIfNeeded(ctx, cfg, component)
	if err != nil {
		return err
	}

	err = f.confirmInitializationIfNeeded(component)
	if err != nil {
		return err
	}

	return f.executeInitialization(ctx, cmd, cfg, component)
}

// resolveDryRun settles whether this run is a dry run. An explicit
// --dry-run wins, either way. Without one, the init.dry_run setting in the
// config file decides, so a config that asks for a dry run never gets a
// real one.
func (f *initFlags) resolveDryRun(cmd *cobra.Command) bool {
	return settleDryRun(cmd, "init.dry_run")
}

// settleDryRun settles whether cmd makes a dry run. A --dry-run that the
// command line gave wins, either way. Without one, the run is a dry run
// when any of configKeys is true in the config file, so no key can turn
// off a dry run that another asks for. "ocfp init" and "ocfp bastion init"
// both settle their dry runs here, so they agree on every config.
func settleDryRun(cmd *cobra.Command, configKeys ...string) bool {
	if flag := cmd.Flags().Lookup("dry-run"); flag != nil && flag.Changed {
		on, err := strconv.ParseBool(flag.Value.String())

		return err == nil && on
	}

	return slices.ContainsFunc(configKeys, viper.GetBool)
}

// getComponent determines which component to initialize.
func (f *initFlags) getComponent(args []string) string {
	// Args validation ensures we always have exactly one argument
	return strings.ToLower(args[0])
}

// ErrMutuallyExclusiveFlags indicates that mutually exclusive command flags were specified together.
var ErrMutuallyExclusiveFlags = errors.New("mutually exclusive flags")

// ErrModeFlagOutsideBastion indicates that a bastion init mode flag was given
// to a command that has no such mode.
var ErrModeFlagOutsideBastion = errors.New("mode flag applies only to bastion init")

// activeModeFlags returns the names of the bastion init mode flags that are set.
func (f *initFlags) activeModeFlags() []string {
	return activeModeNames(f.modeFlags())
}

// modeFlags gathers the init command's mode flags.
func (f *initFlags) modeFlags() bastionModeFlags {
	return bastionModeFlags{
		genesis:       f.genesisOnly,
		ocfp:          f.ocfpOnly,
		configOnly:    f.configOnly,
		vaultBootUnit: f.vaultBootUnit,
		worker:        f.worker,
	}
}

// bastionModeFlags holds the bastion init mode flags, of which a run may
// set at most one.
type bastionModeFlags struct {
	genesis, ocfp, configOnly, vaultBootUnit, worker bool
}

// activeModeNames returns the names of the mode flags that are set, in a
// fixed order.
func activeModeNames(flags bastionModeFlags) []string {
	modeFlags := []struct {
		name  string
		value bool
	}{
		{"genesis", flags.genesis},
		{"ocfp", flags.ocfp},
		{"config", flags.configOnly},
		{"vault-boot-unit", flags.vaultBootUnit},
		{"worker", flags.worker},
	}

	var activeModes []string

	for _, flag := range modeFlags {
		if flag.value {
			activeModes = append(activeModes, flag.name)
		}
	}

	return activeModes
}

// validateModeFlags validates that mutually exclusive mode flags are not used together.
func (f *initFlags) validateModeFlags() error {
	activeModes := f.activeModeFlags()

	if len(activeModes) > 1 {
		return fmt.Errorf("%w: --%s and --%s", ErrMutuallyExclusiveFlags, activeModes[0], activeModes[1])
	}

	return nil
}

// validateModeFlagsFor refuses two modes at once, and refuses any mode on a
// component other than bastion, naming the command that does what was asked.
func (f *initFlags) validateModeFlagsFor(component string) error {
	err := f.validateModeFlags()
	if err != nil {
		return err
	}

	return refuseModeFlagsFor("ocfp init", component, RoleBastion, "ocfp init bastion", f.activeModeFlags())
}

// refuseModeFlagsFor refuses the active mode flags unless the component is
// the one that supports them. The error names the command to run instead.
func refuseModeFlagsFor(command, component, supported, instead string, active []string) error {
	if len(active) == 0 || component == supported {
		return nil
	}

	return fmt.Errorf("%w: --%s is not a mode of %s %s; run `%s --%s` instead",
		ErrModeFlagOutsideBastion, active[0], command, component, instead, active[0])
}

// loadConfig loads the configuration and applies flag overrides.
func (f *initFlags) loadConfig() (*config.Config, error) {
	configFile := viper.GetString("config")
	blocName := viper.GetString("bloc")

	cfg, err := config.LoadWithParams(configFile, blocName)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	// Apply secrets-backend precedence: flag > env > config file > default (openbao).
	// Viper already merges env (OCFP_SECRETS_BACKEND) and flag via BindPFlag/BindEnv.
	// Overwrite cfg.SecretsBackend only when viper resolved a non-empty value so that
	// an explicit config-file value is not silently cleared.
	if v := viper.GetString("secrets_backend"); v != "" {
		cfg.SecretsBackend = v
	}

	return cfg, nil
}

// validatePrerequisitesIfNeeded validates prerequisites if not skipped.
func (f *initFlags) validatePrerequisitesIfNeeded(ctx context.Context, cfg *config.Config, component string) error {
	if f.skipChecks {
		return nil
	}

	// Every component's check runs ssh against the bastion, and a dry run
	// never connects to it, so it makes only the checks that read.
	if f.dryRun {
		wouldCreate, err := previewPrerequisites(cfg, component)
		if err != nil {
			return fmt.Errorf("prerequisite check failed: %w", err)
		}

		f.wouldCreate = wouldCreate

		return nil
	}

	err := validatePrerequisites(ctx, cfg, component)
	if err != nil {
		return fmt.Errorf("prerequisite check failed: %w", err)
	}

	return nil
}

// confirmInitializationIfNeeded prompts for confirmation unless --yes or
// --force answered it already. With no terminal on stdin there is nobody to
// answer, so it fails and names the flag to pass, rather than reading an
// empty answer and reporting a cancellation nobody made.
func (f *initFlags) confirmInitializationIfNeeded(component string) error {
	if f.force || f.yes {
		return nil
	}

	if !f.stdinIsTerminal() {
		return fmt.Errorf("%w; pass --yes to run ocfp init %s without the prompt", ErrInitNeedsConfirmation, component)
	}

	_, err := fmt.Fprintf(os.Stdout, "This will initialize %s components. Continue? [y/N]: ", component)
	if err != nil {
		return fmt.Errorf("failed to write prompt: %w", err)
	}

	var response string

	_, _ = fmt.Scanln(&response)

	if !strings.HasPrefix(strings.ToLower(response), "y") {
		logger.Get().Info("Initialization canceled by user")

		return ErrInitCanceled
	}

	return nil
}

// stdinIsTerminal reports whether stdin is a terminal that can answer a
// prompt.
func (f *initFlags) stdinIsTerminal() bool {
	if f.isTerminal != nil {
		return f.isTerminal()
	}

	return stdinIsTerminal()
}

// executeInitialization performs the actual initialization based on component.
// Bastion init and init all carry the dry run on themselves. Every other
// component runs its steps through an initRun, which makes the same checks
// in a dry run and logs each change instead of making it.
func (f *initFlags) executeInitialization(ctx context.Context, cmd *cobra.Command, cfg *config.Config, component string) error {
	switch component {
	case RoleBastion:
		return f.initializeBastionFromFlags(ctx, cfg)
	case KeywordAll:
		return f.initializeAllComponents(ctx, cfg)
	}

	r := f.newInitRun()

	err := runComponent(ctx, cmd, cfg, component, r)
	if err != nil {
		return err
	}

	r.finish(component)

	return nil
}

// newInitRun returns the run for a component other than bastion. A dry run
// counts the deployment directory that its prerequisite step would have
// created as present.
func (f *initFlags) newInitRun() *initRun {
	r := newInitRun(f.dryRun)
	for _, dir := range f.wouldCreate {
		r.createsDir(dir)
	}

	return r
}

// runComponent runs one init component other than bastion.
func runComponent(ctx context.Context, cmd *cobra.Command, cfg *config.Config, component string, r *initRun) error {
	switch component {
	case "aws":
		return runInitAWS(cmd, r)
	case "gcp":
		return runInitGCP(cmd, r)
	case "pve":
		return runInitPVE(cmd, cfg, r)
	case "pg":
		return runInitPostgreSQL(r)
	case "cf":
		return runInitCloudFoundry(ctx, cfg, r)
	case "bosh":
		return runInitBOSH(ctx, cfg, r)
	default:
		return ErrUnknownComponent(component)
	}
}

// initializeBastionFromFlags runs bastion init in the mode the flags select.
func (f *initFlags) initializeBastionFromFlags(ctx context.Context, cfg *config.Config) error {
	mode, err := selectBastionMode(f.modeFlags())
	if err != nil {
		return err
	}

	return runBastionInitFn(ctx, cfg, mode, f.bastionRunParams())
}

// initializeBastionFull runs the full bastion init. "init all" refuses the
// mode flags before it gets here, so it never has a narrow mode to pick.
func (f *initFlags) initializeBastionFull(ctx context.Context, cfg *config.Config) error {
	return runBastionInitFn(ctx, cfg, bastionModeFull, f.bastionRunParams())
}

// runBastionInitFn runs bastion init for both init bastion and init all.
// Tests replace it to run either path without a bastion.
var runBastionInitFn = runBastionInit //nolint:gochecknoglobals // intentional seam for testing

// bastionRunParams collects the settings every bastion init mode shares.
func (f *initFlags) bastionRunParams() bastionRunParams {
	return bastionRunParams{
		force: f.force, parallel: f.parallel, dryRun: f.dryRun,
		resume: f.resume, verbose: f.verbose, reboot: f.reboot,
	}
}

// initializeAllComponents initializes all components in proper order. A
// dry run runs the bastion's dry run and then each other component's.
func (f *initFlags) initializeAllComponents(ctx context.Context, cfg *config.Config) error {
	log := logger.Get()
	log.Info("Initializing all components")

	r := f.newInitRun()

	components := []struct {
		name      string
		component string
	}{
		{"bastion", RoleBastion},
		{"PostgreSQL", "pg"},
		{"BOSH", "bosh"},
		{"Cloud Foundry", "cf"},
	}

	for _, comp := range components {
		var err error
		if comp.component == RoleBastion {
			err = f.initializeBastionFull(ctx, cfg)
		} else {
			err = runComponent(ctx, nil, cfg, comp.component, r)
		}

		if err != nil {
			return fmt.Errorf("%s initialization failed: %w", comp.name, err)
		}
	}

	if f.dryRun {
		log.Info("Dry run of all components finished without changing anything")

		return nil
	}

	log.Info("All components initialized successfully")

	return nil
}

// getInitLongDescription returns the long description for the init command.
func getInitLongDescription() string {
	return `Initialize OCFP components including PostgreSQL, Cloud Foundry, and BOSH.

Components:
  aws     - Initialize AWS environment (requires --bloc <name>, or OCFP_BLOC)
  gcp     - Initialize Google Cloud environment
  pve     - Initialize Proxmox VE environment (requires --bloc <name>, or OCFP_BLOC; datacenter from config region)
  pg      - Initialize PostgreSQL database
  cf      - Initialize Cloud Foundry
  bosh    - Initialize BOSH Director
  bastion - Initialize bastion host
  all     - Initialize all components (default)

A bloc name for aws, gcp, and pve is lowercase letters, digits, and dashes,
at least two characters long, and neither starts nor ends with a dash.

Bastion Initialization Modes (at most one, and only with the bastion component):
  --genesis  - Install/update only Genesis and related components
               (genesis CLI, yq, genesis kits, genesis config, deployments)
  --ocfp     - Install/update only OCFP CLI binary
  --config   - Copy only the workstation's configuration files to the bastion
               (refused when run on the bastion, which has none to copy)
  --vault-boot-unit
             - Install and enable only the inception vault's boot unit
               (ocfp-vault@<bloc>.service), without starting it, or
               nothing when that vault was retired
  --worker   - Set up only the bloc worker's enrollment: install the
               enrollment service, write the enrollment address, and ask
               to enroll the bastion. A person approves the request in
               the bloc's workers panel, and the bastion then installs
               its worker on its own. The address comes from
               OCFP_WORKER_ENROLLMENT, which the bootstrap command on the
               bloc's registration screen sets, bastion.worker.enrollment
               in the bloc's or the user's config, this workstation's
               records, or another bloc's bastion. The mode refuses when
               none holds one. A full initialization without an address
               installs the service and leaves it stopped.
  (default)  - Full bastion initialization with all components

Init refuses a mode flag on any other component, including all, before it
asks anything, and the error names the bastion command to run instead.
"ocfp bastion init" takes the --genesis, --ocfp, --vault-boot-unit, and --worker modes
and does the same work. The config-only mode is on "ocfp init bastion" alone.

A mode runs on an already provisioned bastion too, and every mode except
--config does the same work from a workstation as on the bastion itself.

Dry Run:
  --dry-run, or init.dry_run: true in the config file, previews any
  component and changes nothing. An explicit --dry-run=false wins over the
  config file. A dry run makes every check that reads only this
  workstation, in the order the real run makes it, so it refuses wherever
  the real run would refuse. It logs each change instead of making it, so
  it runs no bosh or cf command, writes no file, and leaves the current
  bloc and the resume checkpoints alone. It never connects to the bastion,
  so it logs each check it could not make, such as the SSH connection and
  the bastion's host key, instead of passing it. A bastion dry run still
  asks the provider for the bastion's address when neither the config
  nor the bloc's state names it, because that lookup only reads.

The init command prepares and initializes the core components required
for a Cloud Foundry deployment. It ensures proper ordering of component
initialization and validates prerequisites.`
}

// getInitExamples returns the examples for the init command.
func getInitExamples() string {
	return `  # Initialize all components
  ocfp init all

  # Initialize AWS environment
  ocfp init aws --bloc ocfp-aws-us-east-1

  # Initialize Proxmox VE environment
  ocfp init pve --bloc ocfp-pve-dc1

  # Initialize only PostgreSQL
  ocfp init pg

  # Initialize bastion host (full installation)
  ocfp init bastion

  # Install/update Genesis and related components only
  ocfp init bastion --genesis

  # Install/update Genesis with verbose output
  ocfp init bastion --genesis --verbose

  # Sync configuration files to bastion only (fast, ~1-5 seconds)
  ocfp init bastion --config

  # Install the inception vault boot unit on an already provisioned bastion
  ocfp init bastion --vault-boot-unit

  # Enroll the bloc worker on an already provisioned bastion
  OCFP_WORKER_ENROLLMENT='<address from the registration screen>' ocfp init bastion --worker

  # Force initialization, skipping confirmation
  ocfp init all --force

  # Answer the confirmation prompt, for a run without a terminal
  ocfp init bastion --ocfp --yes

  # Initialize with parallel execution where possible
  ocfp init all --parallel`
}

// validatePrerequisites checks that required infrastructure is in place.
func validatePrerequisites(ctx context.Context, cfg *config.Config, component string) error {
	log := initLogger()
	log.Infow("Validating prerequisites", "component", component)

	err := settleBastionCheck(component, checkBastionConnectivity(ctx, cfg))
	if err != nil {
		return err
	}

	// Bastion init checks only the connection, because its tools are
	// installed on the bastion during provisioning.
	if component == RoleBastion {
		return nil
	}

	checkLocalTools(component)

	// Check for deployment directories
	deploymentDir := prerequisiteDeploymentDir(cfg)

	_, err = os.Stat(deploymentDir) // #nosec -- path components are from trusted config
	if os.IsNotExist(err) {
		log.Infow("Creating deployment directory", "path", deploymentDir)

		err = os.MkdirAll(deploymentDir, DeploymentDirPerm) // #nosec -- path components are from trusted config
		if err != nil {
			return fmt.Errorf("failed to create deployment directory: %w", err)
		}
	}

	return nil
}

// settleBastionCheck turns the result of the bastion connectivity check
// into the prerequisite step's result for component. Bastion init carries
// on after any failure but a changed host key, because provisioning may be
// what makes the bastion reachable. Every other component needs a working
// bastion, so any failure stops it.
func settleBastionCheck(component string, err error) error {
	if err == nil {
		return nil
	}

	if component == RoleBastion && !errors.Is(err, bastionssh.ErrHostKeyMismatch) {
		initLogger().Warnw("Bastion connectivity check failed, will attempt provisioning anyway", "error", err)

		return nil
	}

	// A changed host key is never a reason to carry on, because the
	// provisioning connection would refuse the same key.
	return fmt.Errorf("bastion check failed: %w", err)
}

// previewPrerequisites is the dry-run form of validatePrerequisites. It
// makes the checks of the bastion connectivity check that only read, and
// refuses where they refuse, but it doesn't run ssh, because ssh with
// accept-new records the bastion's host key in our known_hosts on first
// contact and logs in to the bastion. It logs what it left unchecked. It
// still looks for the local tools, which changes nothing, and logs the
// deployment directory it would create instead of creating it, and returns
// that directory, so the component's checks count it as present.
func previewPrerequisites(cfg *config.Config, component string) ([]string, error) {
	log := initLogger()
	log.Infow("Validating prerequisites", "component", component)

	err := settleBastionCheck(component, previewBastionConnectivity(cfg))
	if err != nil {
		return nil, err
	}

	if component == RoleBastion {
		return nil, nil
	}

	checkLocalTools(component)

	deploymentDir := prerequisiteDeploymentDir(cfg)

	_, err = os.Stat(deploymentDir) // #nosec -- path components are from trusted config
	if os.IsNotExist(err) {
		log.Infow("DRY RUN: Would create deployment directory", "path", deploymentDir)

		return []string{deploymentDir}, nil
	}

	return nil, nil
}

// checkLocalTools warns about each tool that CF and BOSH init need and that
// isn't on our PATH.
func checkLocalTools(component string) {
	if component != "cf" && component != "bosh" && component != KeywordAll {
		return
	}

	log := logger.Get()

	for _, tool := range []string{"bosh", "cf", "credhub", "uaa"} {
		_, err := exec.LookPath(tool)
		if err != nil {
			log.Warnw("Required tool not found in PATH", "tool", tool)
		}
	}
}

// prerequisiteDeploymentDir returns the workstation directory that the
// prerequisite check makes sure exists for the bloc.
func prerequisiteDeploymentDir(cfg *config.Config) string {
	home, _ := homeDir()

	return filepath.Join(home, "deployments", cfg.Name)
}

// checkBastionConnectivity verifies bastion host is accessible. It checks
// the bastion's host key against the known_hosts file the Go client uses,
// and a changed key returns an error that matches ErrHostKeyMismatch.
func checkBastionConnectivity(ctx context.Context, cfg *config.Config) error {
	log := initLogger()

	// Get bastion IP using proper resolution
	bastionIP, err := resolveBastionIPForCheck(ctx, cfg)
	if err != nil {
		log.Warnw("Could not resolve bastion IP, skipping connectivity check", "error", err)

		return nil
	}

	args, err := bastionCheckArgs(cfg, bastionIP)
	if err != nil || args == nil {
		return err
	}

	var stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, "ssh", args...) // #nosec G204 - input validated by bastionCheckArgs
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err != nil {
		hostKeyErr := bastionssh.SystemSSHHostKeyFailure(stderr.String(), bastionIP, err)
		if hostKeyErr != nil {
			return hostKeyErr
		}

		return fmt.Errorf("bastion not accessible: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	log.Info("Bastion connectivity verified")

	return nil
}

// previewBastionConnectivity is the dry-run form of
// checkBastionConnectivity. It makes the same checks up to the point where
// the real check runs ssh, and returns the same errors, and then logs that
// it didn't check the connection or the host key. It takes the bastion's
// IP from the config only, because the real check otherwise probes the
// bastion at the cached address and records the address it finds, and
// without one it logs that it checked nothing of the connection.
func previewBastionConnectivity(cfg *config.Config) error {
	log := initLogger()

	if cfg.BastionIP == "" {
		log.Infow("DRY RUN: Did not check the bastion's IP, SSH key, connectivity, or host key, because finding its IP probes the bastion and records the address it finds",
			"bloc", cfg.Name)

		return nil
	}

	args, err := bastionCheckArgs(cfg, cfg.BastionIP)
	if err != nil || args == nil {
		return err
	}

	log.Infow("DRY RUN: Did not check SSH connectivity or the bastion's host key, because that connects to the bastion",
		"bloc", cfg.Name, "user", cfg.Bastion.SSHUser, "host", cfg.BastionIP)

	return nil
}

// bastionCheckArgs makes the checks of the connectivity check that only
// read, and returns the ssh arguments that check the bastion at bastionIP.
// Without a bloc SSH key it warns and returns no arguments, because the
// check is skipped then. It fails on an SSH user, bastion IP, or key path
// that isn't safe to pass to ssh, and on a known_hosts path that ssh would
// read as a different file.
func bastionCheckArgs(cfg *config.Config, bastionIP string) ([]string, error) {
	keyPath, err := findSSHKey(cfg.Name, cfg)
	if err != nil {
		initLogger().Warnw("Could not find SSH key for bastion, skipping connectivity check", "error", err)

		return nil, nil
	}

	err = security.ValidateInput(cfg.Bastion.SSHUser, validUserPattern)
	if err != nil {
		return nil, fmt.Errorf("invalid SSH user: %w", err)
	}

	err = security.ValidateInput(bastionIP, validDNSPattern)
	if err != nil {
		return nil, fmt.Errorf("invalid bastion IP: %w", err)
	}

	err = security.ValidateInput(keyPath, validFilePathPattern)
	if err != nil {
		return nil, fmt.Errorf("invalid key path: %w", err)
	}

	// The host key options go first, because ssh keeps the first value it
	// sees for an option.
	args, err := bastionssh.BastionHostKeyOptions()
	if err != nil {
		return nil, fmt.Errorf("cannot check the bastion's host key: %w", err)
	}

	return append(args,
		"-i", keyPath,
		"-o", "ConnectTimeout=30",
		"-o", "LogLevel=ERROR",
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityAgent=none",
		fmt.Sprintf("%s@%s", cfg.Bastion.SSHUser, bastionIP),
		"echo", "connected"), nil
}

// resolveBastionIPForCheck resolves the bastion IP for connectivity checking.
func resolveBastionIPForCheck(ctx context.Context, cfg *config.Config) (string, error) {
	// Check config first
	if cfg.BastionIP != "" {
		return cfg.BastionIP, nil
	}

	// Initialize provider for IP lookup
	provider, err := cpi.GetProvider(cfg.Provider)
	if err != nil {
		return "", fmt.Errorf("failed to get provider: %w", err)
	}

	err = provider.Initialize(ctx, cfg)
	if err != nil {
		return "", fmt.Errorf("failed to initialize provider: %w", err)
	}

	// Use the shared bastion IP finder
	bastionIP, err := findBastionIP(ctx, provider, cfg.Name)
	if err != nil {
		return "", fmt.Errorf("failed to find bastion IP: %w", err)
	}

	return bastionIP, nil
}

// postgreSQLDatabases are the databases PostgreSQL init names. It logs
// them and creates none of them yet.
var postgreSQLDatabases = []string{"bosh", "uaa", "credhub", "cloud_controller", "diego", "routing_api"} //nolint:gochecknoglobals // fixed list

// runInitPostgreSQL runs PostgreSQL init in either form. The real run only
// logs the databases it plans, because PostgreSQL init creates no database
// yet, so the dry run says exactly that and promises nothing more.
func runInitPostgreSQL(r *initRun) error {
	r.say("Initializing PostgreSQL")

	// PostgreSQL initialization steps:
	// 1. Create databases (bosh, uaa, credhub, etc.)
	// 2. Create users with appropriate permissions
	// 3. Configure SSL if required
	// 4. Run initial schema migrations
	_ = r.change("log the PostgreSQL databases it plans; it creates none of them yet", func() error {
		for _, db := range postgreSQLDatabases {
			// No database is created yet, so this loop only reports them.
			r.log.Infow("Creating database", "name", db)
		}

		return nil
	}, "databases", postgreSQLDatabases)

	r.say("PostgreSQL initialization completed")

	return nil
}

// appendCompiledPin layers a precompiled-release pin ops file onto a bosh
// command when it exists, after verifying its stemcell marker matches the
// standardized stemcell. A mismatched pin would silently deploy compiled
// packages against the wrong stemcell, so that case is a hard error. A missing
// pin is non-fatal: precompile is an optional optimization step.
func appendCompiledPin(args []string, pinPath string) ([]string, error) {
	data, err := os.ReadFile(pinPath) // #nosec G304 -- path derived from trusted deployment dir
	if err != nil {
		if os.IsNotExist(err) {
			return args, nil
		}

		return nil, fmt.Errorf("reading compiled-release pin %s: %w", pinPath, err)
	}

	if sc, ok := precompile.StemcellFromOps(data); ok && sc != precompile.DefaultStemcell {
		return nil, fmt.Errorf("compiled-release pin %s targets stemcell %s but deploy expects %s; re-run `ocfp precompile`",
			pinPath, sc, precompile.DefaultStemcell)
	}

	return append(args, "-o", pinPath), nil
}

// openBOSHStateManager opens the bloc's bootstrap state. A real run
// creates the state directory when it is missing. A dry run opens it
// without creating it, fails where the real run would fail to create it,
// and logs that it would create it.
func (r *initRun) openBOSHStateManager(stateDir string) (*state.Manager, error) {
	if !r.dryRun {
		return state.NewManager(stateDir) //nolint:wrapcheck // the caller wraps it
	}

	mgr, err := state.PreviewManager(stateDir)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller wraps it, as it wraps NewManager's
	}

	_, err = os.Stat(stateDir)
	if errors.Is(err, fs.ErrNotExist) {
		r.log.Infow("DRY RUN: Would create the state directory", "path", stateDir)
	}

	return mgr, nil
}

// runInitBOSH runs BOSH init in either form. A dry run makes the same
// checks, which include the bootstrap state, the manifest's state outputs,
// the paths, and the compiled-release pin's stemcell, and it logs the
// manifest, bosh create-env, and bosh-env.sh instead of making them.
//
//nolint:funlen // the steps stay in the real run's order so both forms check alike
func runInitBOSH(ctx context.Context, cfg *config.Config, r *initRun) error {
	r.say("Initializing BOSH Director")

	// Load bootstrap state to obtain subnet ID and BOSH static IP.
	stateDir, err := state.GetStateDir(cfg.Name)
	if err != nil {
		return fmt.Errorf("failed to resolve state directory: %w", err)
	}

	stateMgr, err := r.openBOSHStateManager(stateDir)
	if err != nil {
		return fmt.Errorf("failed to create state manager: %w", err)
	}

	_, err = stateMgr.Load(cfg.Name)
	if err != nil {
		return fmt.Errorf("failed to load bootstrap state for bloc %s: %w", cfg.Name, err)
	}

	home, _ := homeDir()
	deploymentDir := filepath.Join(home, "deployments", cfg.Name)
	manifestPath := filepath.Join(deploymentDir, "bosh.yml")

	// Check if manifest exists
	_, err = os.Stat(manifestPath) // #nosec -- path components are from trusted config
	if os.IsNotExist(err) {
		r.say("Creating BOSH manifest", "path", manifestPath)

		err = r.createBOSHManifest(cfg, manifestPath, stateMgr)
		if err != nil {
			return fmt.Errorf("failed to create BOSH manifest: %w", err)
		}
	}

	// Deploy BOSH (example command)
	r.say("Deploying BOSH Director")

	err = security.ValidateInput(manifestPath, validFilePathPattern)
	if err != nil {
		return fmt.Errorf("invalid manifest path: %w", err)
	}

	err = security.ValidateInput(deploymentDir, validFilePathPattern)
	if err != nil {
		return fmt.Errorf("invalid deployment directory: %w", err)
	}

	createEnvArgs := []string{"create-env", manifestPath,
		"--state", filepath.Join(deploymentDir, "state.json"),
		"--vars-store", filepath.Join(deploymentDir, "creds.yml")}

	// Layer the precompiled-release pin (from `ocfp precompile bosh`) last so it
	// wins over the director manifest's release stanzas. Guard the stemcell so a
	// pin built for the wrong stemcell can't strand the director VM.
	boshPin := filepath.Join(deploymentDir, "manifests", "bosh", "compiled-releases.yml")

	createEnvArgs, err = appendCompiledPin(createEnvArgs, boshPin)
	if err != nil {
		return err
	}

	err = r.runIn(ctx, deploymentDir, "create the director with bosh create-env", "BOSH deployment failed",
		"bosh", createEnvArgs...)
	if err != nil {
		return err
	}

	// Set BOSH environment
	r.say("Configuring BOSH environment")

	r.writesIn(deploymentDir)

	err = r.change("write bosh-env.sh", func() error { return configureBOSHEnvironment(cfg, deploymentDir) },
		"path", filepath.Join(deploymentDir, "bosh-env.sh"))
	if err != nil {
		return fmt.Errorf("failed to configure BOSH environment: %w", err)
	}

	r.say("BOSH Director initialization completed")

	return nil
}

// runIn runs name with args in dir, sending its output to ours, and wraps
// a failure in failed. A dry run makes the checks that starting the command
// makes, which find it on PATH and check dir, and logs the command instead
// of running it.
func (r *initRun) runIn(ctx context.Context, dir, would, failed, name string, args ...string) error {
	if r.dryRun {
		err := r.startError(ctx, dir, name, args...)
		if err != nil {
			return fmt.Errorf("%s: %w", failed, err)
		}
	}

	return r.change(would, func() error {
		cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- callers validate the args
		cmd.Dir = dir
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		err := cmd.Run()
		if err != nil {
			return fmt.Errorf("%s: %w", failed, err)
		}

		return nil
	}, "command", append([]string{name}, args...), "dir", dir)
}

// runQuiet runs name with args and returns its error. A dry run makes the
// checks that starting the command makes, which find it on PATH, and logs
// the command instead of running it.
func (r *initRun) runQuiet(ctx context.Context, would, name string, args ...string) error {
	if r.dryRun {
		err := r.startError(ctx, "", name, args...)
		if err != nil {
			return err
		}
	}

	return r.change(would, func() error {
		return exec.CommandContext(ctx, name, args...).Run() // #nosec G204 -- callers pass fixed or validated args
	}, "command", append([]string{name}, args...))
}

// runInitCloudFoundry runs Cloud Foundry init in either form. A dry run
// makes the same checks, which include the paths, the compiled-release
// pin's stemcell, and the bloc's DNS name, and it logs each bosh and cf
// command instead of running it.
func runInitCloudFoundry(ctx context.Context, cfg *config.Config, r *initRun) error {
	r.say("Initializing Cloud Foundry")

	// Cloud Foundry initialization steps:
	// 1. Upload CF deployment
	// 2. Configure CF manifest with ops files
	// 3. Deploy CF using BOSH
	// 4. Configure CF organizations and spaces
	// 5. Set up CF admin user

	home, _ := homeDir()
	deploymentDir := filepath.Join(home, "deployments", cfg.Name)

	// Upload cloud foundry deployment
	r.say("Uploading Cloud Foundry deployment")

	err := r.runQuiet(ctx, "upload the cf-deployment release with bosh",
		"bosh", "upload-release", "https://bosh.io/d/github.com/cloudfoundry/cf-deployment")
	if err != nil {
		r.warn("Failed to upload CF release", "error", err)
	}

	// Deploy Cloud Foundry
	r.say("Deploying Cloud Foundry")

	manifestPath := filepath.Join(deploymentDir, "cf-deployment.yml")

	err = security.ValidateInput(manifestPath, validFilePathPattern)
	if err != nil {
		return fmt.Errorf("invalid manifest path: %w", err)
	}

	deployArgs := []string{"-d", "cf", "deploy", manifestPath,
		"-o", filepath.Join(deploymentDir, "operations", "scale.yml"),
		"-o", filepath.Join(deploymentDir, "operations", "use-postgres.yml")}

	// Layer the precompiled-release pin (from `ocfp precompile cf`) last.
	cfPin := filepath.Join(deploymentDir, "manifests", "cf", "compiled-releases.yml")

	deployArgs, err = appendCompiledPin(deployArgs, cfPin)
	if err != nil {
		return err
	}

	err = r.runIn(ctx, deploymentDir, "deploy Cloud Foundry with bosh", "CF deployment failed", "bosh", deployArgs...)
	if err != nil {
		return err
	}

	// Configure CF
	r.say("Configuring Cloud Foundry")

	err = r.configureCloudFoundry(ctx, cfg)
	if err != nil {
		return fmt.Errorf("failed to configure CF: %w", err)
	}

	r.say("Cloud Foundry initialization completed")

	return nil
}

// createBOSHManifest generates a BOSH deployment manifest hydrated from bootstrap state.
//
// Required state outputs (written by `ocfp bootstrap`):
//   - subnet_<bloc>-ocfp-0_id      — real AWS subnet ID (e.g. subnet-0a1b2c3d)
//   - reserved_<bloc>-ocfp-0_bosh_ip — static IP reserved for the BOSH director
//
// Returns ErrBootstrapStateRequired when either output is absent or empty.
// Callers must run `ocfp bootstrap` before `ocfp init bosh` to populate these values.
func createBOSHManifest(cfg *config.Config, path string, stateMgr *state.Manager) error {
	return newInitRun(false).createBOSHManifest(cfg, path, stateMgr)
}

// createBOSHManifest renders the manifest from the bootstrap state, which
// fails when the state lacks the outputs, and then writes it. A dry run
// renders it, checks the directory that would hold it, and logs the write.
func (r *initRun) createBOSHManifest(cfg *config.Config, path string, stateMgr *state.Manager) error {
	manifest, err := boshManifest(cfg, stateMgr)
	if err != nil {
		return err
	}

	if r.dryRun {
		err = r.writeDirError(path)
		if err != nil {
			return fmt.Errorf("failed to write manifest file: %w", err)
		}
	}

	r.writesIn(filepath.Dir(path))

	return r.change("write the BOSH manifest", func() error {
		err := os.WriteFile(path, []byte(manifest), ManifestFilePerm) // #nosec -- path is from trusted config
		if err != nil {
			return fmt.Errorf("failed to write manifest file: %w", err)
		}

		return nil
	}, "path", path)
}

// boshManifest renders the BOSH manifest from the bootstrap state. It
// returns ErrBootstrapStateRequired when the subnet ID or BOSH IP output is
// absent or empty.
func boshManifest(cfg *config.Config, stateMgr *state.Manager) (string, error) {
	subnetName := cfg.Name + "-ocfp-0"
	subnetIDKey := "subnet_" + subnetName + "_id"
	boshIPKey := "reserved_" + subnetName + "_bosh_ip"

	subnetIDRaw, err := stateMgr.GetOutput(subnetIDKey)
	if err != nil {
		return "", fmt.Errorf("%w: subnet ID output %q missing — %w", ErrBootstrapStateRequired, subnetIDKey, err)
	}

	subnetID, ok := subnetIDRaw.(string)
	if !ok || subnetID == "" {
		return "", fmt.Errorf("%w: subnet ID output %q is empty or not a string", ErrBootstrapStateRequired, subnetIDKey)
	}

	boshIPRaw, err := stateMgr.GetOutput(boshIPKey)
	if err != nil {
		return "", fmt.Errorf("%w: BOSH IP output %q missing — %w", ErrBootstrapStateRequired, boshIPKey, err)
	}

	boshIP, ok := boshIPRaw.(string)
	if !ok || boshIP == "" {
		return "", fmt.Errorf("%w: BOSH IP output %q is empty or not a string", ErrBootstrapStateRequired, boshIPKey)
	}

	// Determine instance type: prefer Bastion.InstanceType, fall back to Bastion.Flavor.
	instanceType := cfg.Bastion.InstanceType
	if instanceType == "" {
		instanceType = cfg.Bastion.Flavor
	}

	if instanceType == "" {
		instanceType = "t3.medium"
	}

	networkCIDR := cfg.Network.CIDR
	if networkCIDR == "" {
		networkCIDR = cfg.VPCCIDRBlock
	}

	manifest := fmt.Sprintf(`---
name: bosh
releases:
- name: bosh
  url: https://bosh.io/d/github.com/cloudfoundry/bosh
  version: latest
- name: bpm
  url: https://bosh.io/d/github.com/cloudfoundry/bpm-release
  version: latest

resource_pools:
- name: vms
  network: private
  cloud_properties:
    instance_type: %s

networks:
- name: private
  type: manual
  subnets:
  - range: %s
    cloud_properties:
      subnet: %s

instance_groups:
- name: bosh
  instances: 1
  resource_pool: vms
  networks:
  - name: private
    static_ips: [%s]
`, instanceType, networkCIDR, subnetID, boshIP)

	return manifest, nil
}

// configureBOSHEnvironment sets up BOSH CLI environment.
func configureBOSHEnvironment(cfg *config.Config, deploymentDir string) error {
	// Set BOSH environment variables
	envFile := filepath.Join(deploymentDir, "bosh-env.sh")

	envContent := fmt.Sprintf(`#!/bin/bash
export BOSH_ENVIRONMENT=%s-bosh
export BOSH_CLIENT=admin
export BOSH_CLIENT_SECRET=$(bosh int %s/creds.yml --path /admin_password)
export BOSH_CA_CERT=$(bosh int %s/creds.yml --path /director_ssl/ca)
`, cfg.Name, deploymentDir, deploymentDir)

	err := os.WriteFile(envFile, []byte(envContent), ManifestFilePerm) // #nosec -- path is from trusted config
	if err != nil {
		return fmt.Errorf("failed to write environment file: %w", err)
	}

	return nil
}

// errNoBlocDNS reports a bloc with no DNS name, which CF init needs for
// the API address it logs in to.
var errNoBlocDNS = errors.New("the bloc has no DNS name configured")

// configureCloudFoundry performs initial CF configuration. A dry run checks
// the bloc's DNS name and logs each cf command instead of running it.
func (r *initRun) configureCloudFoundry(ctx context.Context, cfg *config.Config) error {
	// Login to CF
	r.say("Logging into Cloud Foundry")

	if len(cfg.DNS) == 0 {
		return fmt.Errorf("invalid DNS name: %w", errNoBlocDNS)
	}

	err := security.ValidateInput(cfg.DNS[0], validDNSPattern)
	if err != nil {
		return fmt.Errorf("invalid DNS name: %w", err)
	}

	err = r.runQuiet(ctx, "log in to Cloud Foundry with cf", "cf", "login",
		"-a", "https://api."+cfg.DNS[0],
		"-u", "admin",
		"-p", "admin", // This should come from credhub
		"--skip-ssl-validation")
	if err != nil {
		return fmt.Errorf("CF login failed: %w", err)
	}

	// Create default org and space
	r.say("Creating default organization and space")

	err = r.runQuiet(ctx, "create the default org with cf", "cf", "create-org", "default")
	if err != nil {
		r.warn("Failed to create org", "error", err)
	}

	err = r.runQuiet(ctx, "create the development space with cf", "cf", "create-space", "development", "-o", "default")
	if err != nil {
		r.warn("Failed to create space", "error", err)
	}

	err = r.runQuiet(ctx, "target the default org and development space with cf",
		"cf", "target", "-o", "default", "-s", "development")
	if err != nil {
		r.warn("Failed to target org/space", "error", err)
	}

	return nil
}

// bastionInitMode is the piece of bastion init a run performs.
type bastionInitMode int

const (
	bastionModeFull bastionInitMode = iota
	bastionModeGenesis
	bastionModeOCFP
	bastionModeConfig
	bastionModeVaultBootUnit
	bastionModeWorker
)

// bastionRunParams holds the settings every bastion init mode shares.
type bastionRunParams struct {
	force, parallel, dryRun, resume, verbose, reboot bool
}

// selectBastionMode turns the mode flags into one mode, and refuses two at once.
func selectBastionMode(flags bastionModeFlags) (bastionInitMode, error) {
	active := activeModeNames(flags)
	if len(active) > 1 {
		return bastionModeFull, fmt.Errorf("%w: --%s and --%s", ErrMutuallyExclusiveFlags, active[0], active[1])
	}

	switch {
	case flags.genesis:
		return bastionModeGenesis, nil
	case flags.ocfp:
		return bastionModeOCFP, nil
	case flags.configOnly:
		return bastionModeConfig, nil
	case flags.vaultBootUnit:
		return bastionModeVaultBootUnit, nil
	case flags.worker:
		return bastionModeWorker, nil
	default:
		return bastionModeFull, nil
	}
}

// buildBastionOptions builds the provisioning options for a mode. It is a
// pure function so tests can check what each mode asks for without SSH.
func buildBastionOptions(mode bastionInitMode, params bastionRunParams) *bastion.ProvisioningOptions {
	options := &bastion.ProvisioningOptions{
		DryRun:          params.dryRun,
		Force:           params.force,
		Parallel:        params.parallel,
		Resume:          params.resume,
		Verbose:         params.verbose,
		MaxWorkers:      DefaultMaxWorkers,
		ProgressOut:     os.Stdout,
		LogFile:         "",
		RebootAfterInit: params.reboot,
	}

	switch mode {
	case bastionModeGenesis:
		options.GenesisOnly = true
	case bastionModeOCFP:
		options.OCFPOnly = true
	case bastionModeConfig:
		options.ConfigOnly = true
	case bastionModeVaultBootUnit:
		options.VaultBootUnitOnly = true
		options.Parallel = false
		options.Resume = false
		options.RebootAfterInit = false
	case bastionModeWorker:
		options.WorkerOnly = true
		options.Parallel = false
		options.Resume = false
		options.RebootAfterInit = false
	case bastionModeFull:
	}

	return options
}

// bastionModeText holds the words a mode prints around its run.
type bastionModeText struct {
	start, failed, done string
}

func (m bastionInitMode) text() bastionModeText {
	switch m {
	case bastionModeGenesis:
		return bastionModeText{"\n⚙️  Installing/updating Genesis and related components...\n",
			"genesis installation", "Genesis installation completed successfully"}
	case bastionModeOCFP:
		return bastionModeText{"\n🔧 Installing/updating OCFP CLI binary to bastion...\n",
			"OCFP CLI installation", "OCFP CLI installation completed successfully"}
	case bastionModeConfig:
		return bastionModeText{"\n📝 Syncing configuration files to bastion...\n",
			"configuration sync", "Configuration sync completed successfully"}
	case bastionModeVaultBootUnit:
		return bastionModeText{"\n🔧 Installing the inception vault boot unit...\n",
			"vault boot unit install", "Vault boot unit installed and enabled"}
	case bastionModeWorker:
		return bastionModeText{"\n🔧 Installing the bloc worker...\n",
			"bloc worker install", "Bloc worker installed and started"}
	case bastionModeFull:
		fallthrough
	default:
		return bastionModeText{"", "bastion initialization", "Bastion initialization completed successfully"}
	}
}

// doneLine is the line printed and logged when a mode finishes. A dry run
// changed nothing, so its line says the dry run finished rather than that
// the work it skipped was done.
func (t bastionModeText) doneLine(dryRun bool) string {
	if dryRun {
		return "Dry run of the " + t.failed + " finished without changing anything"
	}

	return t.done
}

// failedHeading is the failure name with a capital first letter, for the line
// printed to the operator. The error itself keeps the lower-case form.
func (t bastionModeText) failedHeading() string {
	if t.failed == "" {
		return ""
	}

	return strings.ToUpper(t.failed[:1]) + t.failed[1:]
}

// String names the mode for logs.
func (m bastionInitMode) String() string {
	switch m {
	case bastionModeGenesis:
		return "genesis"
	case bastionModeOCFP:
		return "ocfp"
	case bastionModeConfig:
		return "config"
	case bastionModeVaultBootUnit:
		return "vault-boot-unit"
	case bastionModeWorker:
		return "worker"
	case bastionModeFull:
		fallthrough
	default:
		return "full"
	}
}

// runBastionInit performs bastion initialization in a mode. Both
// "ocfp init bastion" and "ocfp bastion init" call it, so they behave alike
// on a workstation and on the bastion itself.
func runBastionInit(ctx context.Context, cfg *config.Config, mode bastionInitMode, params bastionRunParams) error {
	log := logger.Get()
	text := mode.text()
	log.Infow("Initializing bastion host", "mode", mode.String())

	if text.start != "" {
		_, _ = fmt.Fprint(os.Stdout, text.start)
	}

	// Use mode-aware initialization that detects local vs remote execution
	err := bastion.InitializeBastionWithMode(ctx, cfg, buildBastionOptions(mode, params))
	if err != nil {
		if mode != bastionModeFull {
			_, _ = fmt.Fprintf(os.Stdout, "❌ %s failed: %v\n\n", text.failedHeading(), err)
		}

		return fmt.Errorf("%s failed: %w", text.failed, err)
	}

	done := text.doneLine(params.dryRun)

	if mode != bastionModeFull {
		_, _ = fmt.Fprintf(os.Stdout, "✅ %s\n\n", done)
	}

	log.Info(done)

	return nil
}
