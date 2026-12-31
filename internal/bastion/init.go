package bastion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/deployments"
	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/providers"
	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/provision"
	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
	"github.com/fivetwenty-io/ocfp-cli/internal/security"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
	"github.com/fivetwenty-io/ocfp-cli/internal/writeguard"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

const (
	// File permissions.
	logDirectoryMode = 0750
	scriptFileMode   = 0600

	// Diff context.
	diffContextLines = 3

	// Worker pool defaults.
	defaultWorkerCount = 3

	// A finished run removes checkpoints older than this.
	checkpointMaxAge = 7 * 24 * time.Hour

	// Git clone/update configuration.
	gitBackoffInitial = 2 * time.Second
	gitMaxAttempts    = 4
	gitDefaultDepth   = 1
)

// Bastion initialization errors.
var (
	ErrBlocNameRequired                  = errors.New("bloc name is required")
	ErrProviderRequired                  = errors.New("provider is required")
	ErrBastionProvisioningDidNotComplete = errors.New("bastion provisioning did not complete successfully")
	ErrVerificationMissingTools          = errors.New("verification failed: missing required tools")
	ErrOCFPConfigurationFileNotFound     = errors.New("OCFP configuration file not found")
	ErrBlocNotFoundInConfig              = errors.New("bloc not found in config file")
	ErrScriptExecutionFailed             = errors.New("script execution failed")
	ErrSSHPortNotReachable               = errors.New("SSH port 22 did not become reachable")
)

// ErrUnsupportedProvider returns an error for an unrecognized cloud provider name.
func ErrUnsupportedProvider(provider string) error {
	return fmt.Errorf("unsupported provider: %s", provider) //nolint:err113 // dynamic error with context
}

// Manager orchestrates bastion initialization across providers.
type Manager struct {
	config            *config.Config
	options           *ProvisioningOptions
	progress          *ProvisioningProgress
	sshClient         SSHClient
	provConfig        provision.ProvisionConfig
	checkpointManager *CheckpointManager
	errorHandler      *ErrorHandler
	deploymentModes   *deployments.Resolver
	reporter          *ProgressReporter // Shared reporter for all phases
	log               logger.Logger
	githubToken       string // Cached GitHub token for bastion API calls
	// sshAddress is the host and port the bloc build's SSH session
	// connected to, which the host key proof dials again.
	sshAddress string
	// knownHostsFile locates the known_hosts file that trusts the
	// bastion's host key. Nil means the workstation's own. Production code
	// never sets it.
	knownHostsFile func() (string, error)
	// The bastion.keys lookups for GitHub and GitLab accounts. Nil means
	// the HTTP lookups, so a Manager built without them still fetches.
	fetchGitHubKeys ssh.KeyFetchFunc
	fetchGitLabKeys ssh.KeyFetchFunc
	// resolveOCFPRelease fetches and verifies an ocfp release's signature
	// set for a release-source install. Nil means the real path, which
	// verifies against the release signing roots built into this binary.
	// Production code never sets it; tests use it to stand in a release.
	resolveOCFPRelease func(ctx context.Context, version string) (releaseverify.Verified, error)
	// enrollment holds where the worker enrollment finds its address and
	// what it waits with. Nil means the workstation's own environment,
	// files, and other bastions. Production code never sets it.
	enrollment *enrollmentSources
	// tally counts the steps a dry run previewed and the ones it skipped,
	// for its closing summary.
	tally dryRunTally
	// vaultRetired is set once this run finds that the bloc's inception
	// vault was retired, and has said so.
	vaultRetired bool
	// notices holds what this run has told the operator so far.
	notices toldNotices
}

// dryRunTally counts, for a dry run's closing summary, the steps that the
// run previewed and the steps that it skipped because a resumed run's
// checkpoint marks them as done. The parallel runner's workers count
// together, so the counts are atomic.
type dryRunTally struct {
	previewed atomic.Int64
	skipped   atomic.Int64
}

// task represents a phase execution task. index and total place it in the
// whole run, for the progress report and the checkpoint.
type task struct {
	name  string
	fn    func(context.Context) error
	index int
	total int
}

// job represents a git clone/update job.
type job struct {
	index int
	name  string
	url   string
	cmd   string
}

// NewManager creates a new bastion initialization manager.
func NewManager(ctx context.Context, cfg *config.Config, opts *ProvisioningOptions) *Manager {
	checkpointMgr := NewCheckpointManager(cfg)

	// Load existing progress if resuming
	var (
		progress   *ProvisioningProgress
		err        error
		checkpoint *CheckpointData
	)

	if opts.Resume {
		checkpoint, err = checkpointMgr.Load()
		if err == nil && checkpoint != nil {
			progress = checkpointMgr.RestoreProgress(checkpoint)
		} else {
			progress = &ProvisioningProgress{
				TotalSteps:     0,
				CompletedSteps: 0,
				CurrentStep:    "",
				StartTime:      time.Now(),
				Errors:         nil,
				Checkpoints:    make(map[string]bool),
			}
		}
	} else {
		progress = &ProvisioningProgress{
			TotalSteps:     0,
			CompletedSteps: 0,
			CurrentStep:    "",
			StartTime:      time.Now(),
			Errors:         nil,
			Checkpoints:    make(map[string]bool),
		}
	}

	return &Manager{
		config:            cfg,
		options:           opts,
		progress:          progress,
		sshClient:         nil,
		provConfig:        nil,
		checkpointManager: checkpointMgr,
		errorHandler:      NewErrorHandler(),
		deploymentModes:   deployments.NewResolver(cfg),
		log:               logger.Get(),
		githubToken:       resolveGitHubToken(ctx, logger.Get(), opts.DryRun),
		fetchGitHubKeys:   fetchGitHubKeysHTTP,
		fetchGitLabKeys:   fetchGitLabKeysHTTP,
	}
}

// Initialize performs the complete bastion initialization process.
func (m *Manager) Initialize(ctx context.Context) error {
	m.log.Infow("Starting bastion initialization",
		"bloc", m.config.Name,
		"provider", m.config.Provider,
		"ocfp_only", m.options.OCFPOnly)

	err := m.setupInfrastructure(ctx)
	if err != nil {
		return err
	}

	defer m.closeSSHClient()

	return m.syncAndRun(ctx)
}

// syncAndRun is the part of Initialize that follows the connection. It
// converges the pieces every init keeps in step on the bastion, provisioned
// or not, and then runs the narrow mode or the phase list. A dry run never
// connects, so each step it calls logs what it would do on the bastion
// instead of sending a command.
func (m *Manager) syncAndRun(ctx context.Context) error {
	// Always run SSH agent forwarding and bastion key sync — these are
	// idempotent and must execute even when the bastion is already provisioned.
	err := m.setupSSHAgentForwarding(ctx)
	if err != nil {
		m.log.Warnw("SSH agent forwarding setup failed", "error", err)
	}

	err = m.configureBastionKeys(ctx)
	if err != nil {
		return fmt.Errorf("bastion key sync failed: %w", err)
	}

	// Like the key sync, this has to reach a bastion that is already
	// provisioned, because those are the ones built from older templates.
	// A failure only warns, because the drop-ins are a convenience and must
	// not block the narrow modes on a bastion that never needed sudo for them.
	_ = m.syncCloudInitDropIns(ctx)

	// The same goes for the Homebrew jq link, on every provider, because the
	// guest scripts that need jq run on AWS and GCP bastions too.
	_ = m.syncJQBrewLink(ctx)

	// The shell PATH order has the same problem, because the phases that set
	// it are skipped on a provisioned bastion. Converge it here on every init.
	m.syncShellPathOrder(ctx)

	// A provisioned bastion never reaches ocfp_configure again either, so one
	// whose deployment directories are not git repositories is repaired here.
	m.syncDeploymentRepos(ctx)

	return m.runModeOrPhases(ctx)
}

// isDryRun reports whether the options ask for a dry run.
func (m *Manager) isDryRun() bool {
	return m.options != nil && m.options.DryRun
}

// skipForDryRun reports whether this is a dry run, and when it is, logs what
// the caller would have done on the bastion. A dry run never connects, so a
// step that talks to the bastion checks this before its first remote
// command. A command sent anyway would fail on the unconnected client, or,
// when init runs on the bastion itself, change the host.
func (m *Manager) skipForDryRun(would string, keysAndValues ...any) bool {
	if !m.isDryRun() {
		return false
	}

	m.logDryRun(would, keysAndValues...)

	return true
}

// logDryRun logs what a dry run would have done on the bastion.
func (m *Manager) logDryRun(would string, keysAndValues ...any) {
	m.log.Infow("DRY RUN: Would "+would, keysAndValues...)
}

// dryRunFinishedMessage closes a dry run, which changes nothing and so must
// not claim that the work it skipped was done.
const dryRunFinishedMessage = "DRY RUN: Finished without changing anything"

// logFinished logs the closing line of a run. A real run logs done with its
// fields, or nothing when done is empty. A dry run logs that it finished.
func (m *Manager) logFinished(done string, keysAndValues ...any) {
	if m.isDryRun() {
		m.log.Info(dryRunFinishedMessage)

		return
	}

	if done != "" {
		m.log.Infow(done, keysAndValues...)
	}
}

// runModeOrPhases runs the narrow mode the options ask for, or else the full
// phase list unless the bastion is already provisioned. A narrow mode runs
// before the provisioned check because a provisioned bastion is exactly the
// one that needs a single piece redone, such as a boot unit that predates
// it.
func (m *Manager) runModeOrPhases(ctx context.Context) error {
	if _, narrow := m.narrowMode(false); narrow != nil {
		return narrow(ctx)
	}

	if m.checkAndSkipIfProvisioned(ctx) {
		return nil
	}

	if m.options.DryRun {
		m.previewConfigChanges()
	}

	return m.executeInitializationPhases(ctx)
}

// Narrow modes, named after the flags that ask for them. Each runs one piece
// of init instead of the full phase list.
const (
	narrowModeOCFP          = "ocfp"
	narrowModeConfig        = "config"
	narrowModeGenesis       = "genesis"
	narrowModeVaultBootUnit = "vault-boot-unit"
	narrowModeWorker        = "worker"
)

// ErrConfigModeOnBastion reports --config on a run that is already on the
// bastion, where there is no workstation config to copy.
var ErrConfigModeOnBastion = errors.New(
	"--config copies the workstation's ocfp config to the bastion, and this run is on the bastion, " +
		"so there is no workstation config to copy; run 'ocfp init bastion --config' from the workstation instead")

// narrowMode returns the narrow mode the options ask for and the function
// that runs it, or an empty name and nil when they ask for the full phase
// list. onBastion says whether this run is on the bastion itself, where
// --config has nothing to copy and so refuses. The CLI rejects more than one
// mode flag, and the order here only settles it for callers that build the
// options themselves.
func (m *Manager) narrowMode(onBastion bool) (string, func(context.Context) error) {
	if m.options == nil {
		return "", nil
	}

	switch {
	case m.options.OCFPOnly:
		return narrowModeOCFP, m.runOCFPOnlyMode
	case m.options.ConfigOnly:
		if onBastion {
			return narrowModeConfig, refuseConfigOnlyOnBastion
		}

		return narrowModeConfig, m.runConfigOnlyMode
	case m.options.GenesisOnly:
		return narrowModeGenesis, m.runGenesisOnlyMode
	case m.options.VaultBootUnitOnly:
		return narrowModeVaultBootUnit, m.runVaultBootUnitOnlyMode
	case m.options.WorkerOnly:
		return narrowModeWorker, m.runWorkerOnlyMode
	default:
		return "", nil
	}
}

// refuseConfigOnlyOnBastion is --config's mode on the bastion itself.
func refuseConfigOnlyOnBastion(_ context.Context) error {
	return ErrConfigModeOnBastion
}

// closeSSHClient safely closes the SSH client connection.
func (m *Manager) closeSSHClient() {
	err := m.sshClient.Close()
	if err != nil {
		m.log.Warn("Failed to close SSH client", "error", err.Error())
	}
}

// runOCFPOnlyMode handles the OCFP-only installation mode.
func (m *Manager) runOCFPOnlyMode(ctx context.Context) error {
	m.log.Info("OCFP-only mode: installing/updating OCFP CLI binary only")

	err := m.setupOCFPCLI(ctx)
	if err != nil {
		return fmt.Errorf("OCFP CLI setup failed: %w", err)
	}

	m.logFinished("OCFP CLI installation/update completed successfully")

	return nil
}

// runConfigOnlyMode handles the config-only sync mode.
func (m *Manager) runConfigOnlyMode(ctx context.Context) error {
	m.log.Info("Config-only mode: syncing configuration files only")

	err := m.copyConfigFiles(ctx)
	if err != nil {
		return fmt.Errorf("config sync failed: %w", err)
	}

	m.logFinished("Configuration sync completed successfully")

	return nil
}

// runVaultBootUnitOnlyMode installs and enables the inception vault's boot
// unit and does nothing else, for a bastion that init provisioned before the
// unit existed. A retired inception vault gets no unit.
func (m *Manager) runVaultBootUnitOnlyMode(ctx context.Context) error {
	m.log.Info("Vault-boot-unit mode: installing the inception vault boot unit only")

	err := m.installVaultBootUnit(ctx)
	if err != nil {
		return fmt.Errorf("vault boot unit install failed: %w", err)
	}

	if m.vaultRetired {
		return nil
	}

	m.logFinished("Inception vault boot unit installed and enabled")

	return nil
}

// runGenesisOnlyMode handles the genesis-only installation mode.
func (m *Manager) runGenesisOnlyMode(ctx context.Context) error {
	m.log.Info("Genesis-only mode: installing/updating Genesis and related components only")

	// Determine installation mode and execute appropriate upgrade
	genesisConfig := m.config.Genesis
	if m.config.Bastion.Genesis.Enabled {
		genesisConfig = m.config.Bastion.Genesis
	}

	// Check for binary download mode
	if override, exists := m.config.Bastion.ToolOverrides["genesis"]; exists && override.URL != "" {
		err := m.upgradeGenesisBinary(ctx, override)
		if err != nil {
			return err
		}
	} else {
		// Default: source-based upgrade
		err := m.upgradeGenesisFromSource(ctx, genesisConfig)
		if err != nil {
			return err
		}
	}

	// Create Genesis configuration file
	err := m.createConfigFiles(ctx)
	if err != nil {
		return err
	}

	m.logFinished("")

	return nil
}

// upgradeGenesisFromSource performs Genesis upgrade from source repository.
func (m *Manager) upgradeGenesisFromSource(ctx context.Context, genesisConfig config.Genesis) error {
	version, branch, repo := m.extractGenesisConfig(genesisConfig)

	if m.skipForDryRun("build and install Genesis from source on the bastion",
		"repo", repo, "branch", branch, "version", version) {
		return nil
	}

	m.log.Info("Upgrading Genesis from source")

	upgradeScript := m.buildGenesisUpgradeScript(version, branch, repo)

	_, err := m.sshClient.ExecuteCommand(ctx, upgradeScript)
	if err != nil {
		return fmt.Errorf("failed to upgrade Genesis from source: %w", err)
	}

	m.log.Info("Genesis source-based upgrade completed successfully")

	return nil
}

// extractGenesisConfig extracts and applies defaults to Genesis configuration values.
func (m *Manager) extractGenesisConfig(genesisConfig config.Genesis) (string, string, string) {
	version := genesisConfig.VersionPrefix
	if version == "" {
		version = config.DefaultGenesisVersionPrefix
	}

	branch := genesisConfig.Branch
	if branch == "" {
		branch = config.DefaultGenesisBranch
	}

	repo := genesisConfig.Repo
	if repo == "" {
		repo = config.DefaultGenesisRepo
	}

	return version, branch, repo
}

// buildGenesisUpgradeScript generates the shell script for upgrading Genesis from source.
func (m *Manager) buildGenesisUpgradeScript(version, branch, repo string) string {
	return fmt.Sprintf(`set -e

# Define logging functions
log_info() { echo -e "\033[0;34m[INFO]\033[0m $1"; }
log_success() { echo -e "\033[0;32m[SUCCESS]\033[0m $1"; }
log_error() { echo -e "\033[0;31m[ERROR]\033[0m $1"; }

# Clone Genesis repository if it doesn't exist
if [ ! -d ~/ocfp/genesis/.git ]; then
    log_info "Cloning Genesis repository from %s"
    mkdir -p ~/ocfp
    git clone -b %s %s ~/ocfp/genesis
fi

pushd ~/ocfp/genesis

# An existing checkout keeps whatever origin it was cloned with, and the
# configured repo is read above only when there is no checkout to reuse. A
# repository that moves upstream therefore reached only freshly cloned
# bastions, while every established one kept building the old fork forever
# and reported the same version string while doing it. Reconcile origin
# with the configured URL first, then take the branch from what that origin
# actually holds, so the configured repo decides what gets built rather
# than whatever this directory was created with.
log_info "Pointing origin at %s"
git remote set-url origin %s 2>/dev/null || git remote add origin %s

log_info "Fetching from origin"
git fetch origin --prune

log_info "Checking out branch: %s"
git checkout -B %s origin/%s

log_info "Cleaning previous builds"
rm -rf genesis-*

log_info "Building genesis version %s"
./pack %s

log_info "Installing genesis"
GENESIS_BIN="genesis-%s"
INSTALL_PATH=$(command -v genesis || echo "/usr/local/bin/genesis")
sudo cp "$GENESIS_BIN" "$INSTALL_PATH"
sudo chmod +x "$INSTALL_PATH"

log_info "Creating symbolic link 'g' for genesis"
sudo ln -sf /usr/local/bin/genesis /usr/local/bin/g

log_info "Verifying installation"
genesis --version

popd

log_success "Genesis upgraded successfully to version %s"`, repo, branch, repo, repo, repo, repo, branch, branch, branch, version, version, version, version)
}

// upgradeGenesisBinary performs Genesis upgrade from binary download.
func (m *Manager) upgradeGenesisBinary(ctx context.Context, override config.ToolOverride) error {
	if m.skipForDryRun("download and install Genesis on the bastion", "url", override.URL) {
		return nil
	}

	m.log.Info("Upgrading Genesis from binary download")

	upgradeScript := fmt.Sprintf(`set -e

# Define logging functions
log_info() { echo -e "\033[0;34m[INFO]\033[0m $1"; }
log_success() { echo -e "\033[0;32m[SUCCESS]\033[0m $1"; }
log_error() { echo -e "\033[0;31m[ERROR]\033[0m $1"; }

log_info "Downloading genesis from %s"
curl -fsSL "%s" -o /tmp/genesis

log_info "Installing genesis"
chmod +x /tmp/genesis
sudo mv /tmp/genesis /usr/local/bin/genesis

log_info "Creating symbolic link 'g' for genesis"
sudo ln -sf /usr/local/bin/genesis /usr/local/bin/g

log_info "Verifying installation"
genesis --version

log_success "Genesis upgraded successfully"`, override.URL, override.URL)

	_, err := m.sshClient.ExecuteCommand(ctx, upgradeScript)
	if err != nil {
		return fmt.Errorf("failed to upgrade Genesis from binary: %w", err)
	}

	m.log.Info("Genesis binary upgrade completed successfully")

	return nil
}

// checkAndSkipIfProvisioned checks if bastion is already provisioned and reports status.
// Returns true if already provisioned (should skip), false to continue.
func (m *Manager) checkAndSkipIfProvisioned(ctx context.Context) bool {
	if m.options.DryRun {
		m.log.Info("DRY RUN: Did not check whether the bastion is already provisioned, because that reads the bastion")

		return false
	}

	alreadyProvisioned, err := m.isAlreadyProvisioned(ctx)
	if err != nil {
		m.log.Warnw("Failed to check provisioning status", "error", err)

		return false // Continue despite check failure
	}

	if !alreadyProvisioned {
		return false
	}

	m.log.Info("Bastion is already provisioned, skipping initialization")

	if m.options.ProgressOut != nil {
		message := "✓ Bastion already fully provisioned - skipping initialization\n"
		_, _ = m.options.ProgressOut.Write([]byte(message))
	}

	return true
}

// executeInitializationPhases sets up and executes all initialization phases.
func (m *Manager) executeInitializationPhases(ctx context.Context) error {
	phases := m.getInitializationPhases()
	m.progress.TotalSteps = len(phases)
	m.progress.StartTime = time.Now()

	// Initialize shared reporter for all phases
	if m.options.ProgressOut != nil {
		m.reporter = m.getProgressReporter()
		m.reporter.Start(ctx)
	}

	err := m.executePhases(ctx, phases, m.reporter)
	if err != nil {
		m.reportFailedDryRun()

		return err
	}

	m.finalizeInitialization(ctx, phases)

	return nil
}

// isAlreadyProvisioned checks if the bastion has already been fully provisioned.
// Returns true if the provisioning completion marker exists and is valid.
func (m *Manager) isAlreadyProvisioned(ctx context.Context) (bool, error) {
	if m.options.DryRun {
		return false, nil
	}

	// Check for the completion marker on the remote system. The marker lives
	// on the OS disk so a persisted home directory cannot carry a stale
	// "already provisioned" claim onto a freshly rebuilt machine; the legacy
	// home-directory path is still read so existing bastions are not put
	// through a needless re-provision.
	markerPath := ProvisionedMarkerPath
	cmd := provisionedMarkerCheckCommand()

	result, err := m.sshClient.ExecuteCommand(ctx, cmd)
	if err != nil {
		// SSH command failed - return error for proper handling
		return false, fmt.Errorf("failed to check provisioning marker: %w", err)
	}

	if result.ExitCode != 0 {
		// Marker doesn't exist (expected for first-time provisioning)
		return false, nil
	}

	// Marker exists and is readable
	provisionedDate := strings.TrimSpace(result.Stdout)
	m.log.Infow("Bastion already provisioned",
		"provisioned_date", provisionedDate,
		"marker_path", markerPath)

	return true, nil
}

// setupInfrastructure handles provider setup, SSH connection, and configuration loading.
//
//nolint:funlen // sequential infrastructure setup steps must remain together for clarity
func (m *Manager) setupInfrastructure(ctx context.Context) error {
	err := m.validatePrerequisites()
	if err != nil {
		return fmt.Errorf("prerequisite validation failed: %w", err)
	}

	// Get provider-specific initializer
	initializer, err := m.getProviderInitializer()
	if err != nil {
		return fmt.Errorf("failed to get provider initializer: %w", err)
	}

	// Validate provider configuration
	err = initializer.Validate()
	if err != nil {
		return fmt.Errorf("provider validation failed: %w", err)
	}

	// Get connection details. A dry run uses the lookup's read-only form,
	// which creates no state directory and restores no SSH key.
	lookup := initializer.GetConnectionDetails
	if m.options.DryRun {
		lookup = initializer.PreviewConnectionDetails
	}

	providerConnDetails, err := lookup(ctx)
	if err != nil {
		return fmt.Errorf("failed to get connection details: %w", err)
	}

	// Convert to SSH ConnectionDetails
	connDetails := &ssh.ConnectionDetails{
		Host:           providerConnDetails.Host,
		Port:           providerConnDetails.Port,
		User:           providerConnDetails.User,
		PrivateKeyPath: providerConnDetails.PrivateKeyPath,
		Password:       providerConnDetails.Password,
		SSHOptions:     providerConnDetails.SSHOptions,
		UseSSHPass:     providerConnDetails.UseSSHPass,
	}

	// Create SSH client
	m.sshClient = m.createSSHClient(connDetails)
	m.sshAddress = net.JoinHostPort(connDetails.Host, strconv.Itoa(connDetails.Port))

	if m.options.DryRun {
		m.log.Infow("DRY RUN: Did not wait for the bastion's SSH port or connect to it, so its host key was not checked",
			"host", connDetails.Host, "port", connDetails.Port, "user", connDetails.User)

		m.provConfig = m.loadProvisioningConfig()

		err := m.deploymentModes.Validate()
		if err != nil {
			return fmt.Errorf("deployment validation failed: %w", err)
		}

		return nil
	}

	// Wait for SSH port to be ready
	m.log.Infow("Waiting for SSH service to be ready",
		"host", connDetails.Host,
		"port", connDetails.Port,
		"user", connDetails.User,
		"key", connDetails.PrivateKeyPath)

	err = m.waitForSSHReady(ctx, connDetails.Host, 3*time.Minute) //nolint:mnd
	if err != nil {
		return fmt.Errorf("SSH service did not become ready: %w", err)
	}

	// Connect to bastion
	err = m.sshClient.Connect(ctx)
	if err != nil {
		return fmt.Errorf("failed to connect to bastion: %w", err)
	}

	// Load provisioning configuration
	m.provConfig = m.loadProvisioningConfig()

	err = m.deploymentModes.Validate()
	if err != nil {
		return fmt.Errorf("deployment validation failed: %w", err)
	}

	return nil
}

// waitForSSHReady waits for SSH port 22 to be reachable on the target host.
// It attempts TCP connections with exponential backoff until the timeout is reached.
func (m *Manager) waitForSSHReady(ctx context.Context, host string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	retryInterval := 5 * time.Second     //nolint:mnd
	maxRetryInterval := 30 * time.Second //nolint:mnd

	m.log.Infof("Connecting to %s:22 (timeout: %v)", host, timeout)

	attempt := 0
	for time.Now().Before(deadline) {
		attempt++

		dialer := &net.Dialer{Timeout: 10 * time.Second} //nolint:mnd

		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, "22"))
		if err == nil {
			_ = conn.Close()

			m.log.Infof("SSH port 22 is reachable on %s after %d attempts", host, attempt)

			return nil
		}

		remainingTime := time.Until(deadline)
		if remainingTime <= 0 {
			break
		}

		m.log.Infof("SSH not ready (attempt %d, %v remaining): %v",
			attempt, remainingTime.Truncate(time.Second), err)

		// Wait before next attempt, respecting context cancellation
		select {
		case <-ctx.Done():
			return fmt.Errorf("SSH readiness check canceled: %w", ctx.Err())
		case <-time.After(retryInterval):
			// Exponential backoff up to maxRetryInterval
			retryInterval = time.Duration(float64(retryInterval) * 1.5) //nolint:mnd
			if retryInterval > maxRetryInterval {
				retryInterval = maxRetryInterval
			}
		}
	}

	return fmt.Errorf("%w on %s within %v (tried %d times)", ErrSSHPortNotReachable, host, timeout, attempt)
}

// getInitializationPhases returns the list of initialization phases.
func (m *Manager) getInitializationPhases() []struct {
	name string
	fn   func(context.Context) error
} {
	return []struct {
		name string
		fn   func(context.Context) error
	}{
		// Note: ssh_agent_forwarding and bastion_keys now run unconditionally
		// in Initialize() before the provisioning gate, so they are not listed here.

		// Phase 1: Prerequisites and system setup
		{"prerequisite_check", m.runPrerequisiteChecks},
		{"system_setup", m.setupSystem},
		{"directories", m.createDirectories},

		// Phase 2: OCFP structure and configuration files
		{"config_files", m.copyConfigFiles},
		{"ocfp_directories", m.setupOCFPDirectories},
		{"configuration_files", m.createConfigFiles},

		// Phase 3: Package repositories and system packages
		{"apt_repositories", m.setupAPTRepositories},
		{"packages", m.installPackages},

		// Phase 3.5-3.7: Linuxbrew installation, packages, and post-brew APT
		{"brew_install", m.installBrew},
		{"brew_packages", m.installBrewPackages},
		{"post_brew_apt", m.installPostBrewPackages},

		// Phase 4: Git repositories (must run before binary_tools that depend on them)
		{"git_repos", m.cloneGitRepositories},

		// Phase 5: Package managers and tools
		{"cpan_modules", m.installCPANModules},
		{"cf_plugins", m.installCFPlugins},
		{"binary_tools", m.installBinaryTools},

		// Phase 6: Genesis setup
		{"genesis", m.setupGenesis},

		// Phase 7: Environment configuration
		{"shell_environment", m.setupShellEnvironment},
		{"system_environment", m.setupSystemEnvironment},

		// Phase 8: OCFP CLI and Vault operations
		// CRITICAL: vault_populate MUST run immediately after vault_inception
		// as it requires the inception vault to exist
		// CRITICAL: ocfp_configure MUST run before genesis_secrets_providers
		// as it clones the deployment repositories containing .genesis directories
		{"ocfp_cli_setup", m.setupOCFPCLI},
		{"helper_scripts", m.installHelperScripts},
		// vault_boot_unit enables the unit that brings the inception vault
		// back after a reboot. It runs before vault_inception so a reboot at
		// any later point in init finds the unit in place.
		{"vault_boot_unit", m.installVaultBootUnit},
		{"vault_inception", m.setupVaultInception},
		{"vault_populate", m.runVaultPopulate},
		// pmx_context reads the PVE CPI record vault_populate just wrote, so it
		// runs immediately after vault_populate and before local_vault_teardown
		// while the inception vault is still reachable. PVE-only; a no-op on
		// every other provider.
		{"pmx_context", m.runPMXContext},
		// bastion_host_key records the bastion's ed25519 host key
		// fingerprint in the bloc's config tree, which vault_populate has
		// just filled, so the bloc's deployments can name the bastion by
		// the key the bloc build verified.
		{"bastion_host_key", m.recordBastionHostKey},
		// CRITICAL: bloc_ca_trust MUST run after vault_populate (which may need
		// the bloc CA already minted) and before ocfp_configure / any later
		// phase that talks to the artifacts endpoint over TLS, so the bastion's
		// system trust store is converged before it is relied upon.
		{"bloc_ca_trust", m.installBlocCATrust},
		{"ocfp_configure", m.runOCFPConfigure},
		{"genesis_secrets_providers", m.setupGenesisSecretsProviders},
		// worker_service sets up the bloc worker's enrollment: it installs
		// the enrollment service, which asks to enroll the bastion and
		// installs the worker once a person approves it. It runs once ocfp
		// is configured, because the enrollment runs ocfp on this bastion.
		// With no enrollment address it leaves the service stopped.
		{"worker_service", m.installWorkerService},

		// Phase 9: Custom scripts and verification
		{"custom_scripts", m.runCustomScripts},
		{"verification", m.verifyInstallation},
		{"health_check", m.runHealthCheck},

		// declared_deployments deploys the Genesis environments that
		// bastion.deploy names, in order, once the bastion is verified and
		// after bastion_host_key recorded the key they read. It runs before
		// the close hands off the first-run code, so the hand-off finds the
		// link a deploy records. An empty list deploys nothing.
		{declaredDeploymentsPhase, m.deployDeclaredEnvironments},

		// Phase 10: Decommission the workstation-local inception vault.
		// MUST run last: reaching this phase implies vault_inception,
		// vault_populate, verification, and health_check all succeeded, so
		// the bastion-side vault is authoritative and the local one (started
		// by `ocfp bootstrap`) is safe to stop.
		{"local_vault_teardown", m.teardownLocalInceptionVault},
	}
}

// executePhases runs phases either in parallel or sequential mode.
func (m *Manager) executePhases(ctx context.Context, phases []struct {
	name string
	fn   func(context.Context) error
}, reporter *ProgressReporter) error {
	if m.options.Parallel {
		return m.executeParallelPhases(ctx, reporter)
	}

	return m.executeSequentialPhases(ctx, phases, reporter)
}

// parallelPrePhaseList returns the sequential pre-parallel phases run by
// executeParallelPhases before the parallel-safe batch. Extracted to a
// standalone method (rather than an inline literal) so tests can enumerate
// phase names without executing anything — see TestPhaseLists_Parity.
func (m *Manager) parallelPrePhaseList() []struct {
	name string
	fn   func(context.Context) error
} {
	// CRITICAL: ssh_agent_forwarding MUST be first before anything else
	return []struct {
		name string
		fn   func(context.Context) error
	}{
		{"ssh_agent_forwarding", m.setupSSHAgentForwarding}, // MUST BE FIRST
		{"bastion_keys", m.configureBastionKeys},            // inject authorized_keys early
		{"cloudinit_dropins", m.syncCloudInitDropIns},       // pin cloud-init's instance on PVE
		{"prerequisite_check", m.runPrerequisiteChecks},
		{"system_setup", m.setupSystem},
		{"directories", m.createDirectories},
		{"config_files", m.copyConfigFiles},
		{"ocfp_directories", m.setupOCFPDirectories},
		{"configuration_files", m.createConfigFiles},
		{"apt_repositories", m.setupAPTRepositories},
		{"packages", m.installPackages},              // avoid dpkg lock issues
		{"brew_install", m.installBrew},              // must complete before brew_packages
		{"brew_packages", m.installBrewPackages},     // must complete before post_brew_apt
		{"post_brew_apt", m.installPostBrewPackages}, // APT pkgs requiring brew tools (e.g. libperl-dev)
		{"git_repos", m.cloneGitRepositories},        // must run before binary_tools that depend on git repos
	}
}

// parallelParPhaseList returns the parallel-safe phase batch (no apt/dpkg,
// no git dependencies) run by executeParallelPhases between the pre and post
// sequential batches. See parallelPrePhaseList for why this is a method
// rather than an inline literal.
func (m *Manager) parallelParPhaseList() []struct {
	name string
	fn   func(context.Context) error
} {
	return []struct {
		name string
		fn   func(context.Context) error
	}{
		{"binary_tools", m.installBinaryTools},
		{"cpan_modules", m.installCPANModules},
		{"cf_plugins", m.installCFPlugins},
	}
}

// parallelPostPhaseList returns the sequential post-parallel phases run by
// executeParallelPhases after the parallel-safe batch. See
// parallelPrePhaseList for why this is a method rather than an inline
// literal.
func (m *Manager) parallelPostPhaseList() []struct {
	name string
	fn   func(context.Context) error
} {
	return []struct {
		name string
		fn   func(context.Context) error
	}{
		{"genesis", m.setupGenesis},
		{"shell_environment", m.setupShellEnvironment},
		{"system_environment", m.setupSystemEnvironment},
		{"ocfp_cli_setup", m.setupOCFPCLI},
		{"helper_scripts", m.installHelperScripts},
		// vault_boot_unit enables the unit that brings the inception vault
		// back after a reboot. It runs before vault_inception so a reboot at
		// any later point in init finds the unit in place.
		{"vault_boot_unit", m.installVaultBootUnit},
		{"vault_inception", m.setupVaultInception},
		{"vault_populate", m.runVaultPopulate},
		// pmx_context: see the sequential list's comment above. Keep both
		// lists' phase-name sets identical (see TestPhaseLists_Parity).
		{"pmx_context", m.runPMXContext},
		// bastion_host_key: see the sequential list's comment above.
		{"bastion_host_key", m.recordBastionHostKey},
		// CRITICAL: bloc_ca_trust MUST run after vault_populate and before
		// ocfp_configure / any later phase that talks to the artifacts endpoint
		// over TLS — mirrors the sequential phase list ordering above; keep
		// both lists' phase-name sets identical (see TestPhaseLists_Parity).
		{"bloc_ca_trust", m.installBlocCATrust},
		{"ocfp_configure", m.runOCFPConfigure},
		{"genesis_secrets_providers", m.setupGenesisSecretsProviders},
		// worker_service: see the sequential list's comment above.
		{"worker_service", m.installWorkerService},
		{"custom_scripts", m.runCustomScripts},
		{"verification", m.verifyInstallation},
		{"health_check", m.runHealthCheck},
		// declared_deployments: see the sequential list's comment above.
		{declaredDeploymentsPhase, m.deployDeclaredEnvironments},
		// MUST run last — see the sequential list's phase 10 comment.
		{"local_vault_teardown", m.teardownLocalInceptionVault},
	}
}

// executeParallelPhases handles parallel execution of initialization phases.
func (m *Manager) executeParallelPhases(ctx context.Context, _ *ProgressReporter) error {
	return m.runParallelLists(ctx, m.parallelPrePhaseList(), m.parallelParPhaseList(), m.parallelPostPhaseList())
}

// runParallelLists runs the steps before the parallel batch, the batch,
// and the steps after it. It numbers them as one list, so the step a
// checkpoint records is never past its total and --resume can load it.
func (m *Manager) runParallelLists(ctx context.Context, pre, par, post []struct {
	name string
	fn   func(context.Context) error
}) error {
	m.progress.TotalSteps = len(pre) + len(par) + len(post)

	err := m.runPhasesSequential(ctx, pre, 0)
	if err != nil {
		return err
	}

	err = m.runPhasesParallel(ctx, par, len(pre))
	if err != nil {
		return err
	}

	return m.runPhasesSequential(ctx, post, len(pre)+len(par))
}

// executeSequentialPhases handles sequential execution of all phases.
func (m *Manager) executeSequentialPhases(ctx context.Context, phases []struct {
	name string
	fn   func(context.Context) error
}, reporter *ProgressReporter) error {
	for index, phase := range phases {
		err := m.executePhase(ctx, phase, index, len(phases), reporter)
		if err != nil {
			return err
		}
	}

	return nil
}

// executePhase handles the execution of a single phase.
func (m *Manager) executePhase(ctx context.Context, phase struct {
	name string
	fn   func(context.Context) error
}, index, total int, reporter *ProgressReporter) error {
	if m.shouldSkipPhase(phase.name) {
		m.log.Infow("Skipping phase", "phase", phase.name, "reason", "checkpoint exists")
		m.tally.skipped.Add(1)

		if reporter != nil {
			reporter.ReportPhaseSkipped(phase.name, "resumed and previously completed")
		}

		return nil
	}

	m.updatePhaseProgress(phase.name, index, total, reporter)

	if m.options.DryRun {
		err := m.previewStep(ctx, phase.name)
		if err != nil {
			m.progress.addError(err)

			if reporter != nil {
				reporter.ReportError(phase.name, err, m.errorHandler.maxRetries, m.errorHandler.maxRetries, index+1, total)
			}

			return fmt.Errorf("phase %s failed: %w", phase.name, err)
		}

		return nil
	}

	return m.executePhaseWithErrorHandling(ctx, phase, index, total, reporter)
}

// previewStep is the dry-run form of running the init step name. It logs
// the step, and when the step is one that dryRunStep returns, it runs the
// step through the retry handler as a real run does, so the dry run fails
// with the error the real run would give before it reached the bastion.
// The caller handles the error as the real run does, except that a dry run
// saves no checkpoint. A step that passes counts as previewed.
func (m *Manager) previewStep(ctx context.Context, name string) error {
	m.log.Infow("DRY RUN: Would execute phase", "phase", name)

	step := m.dryRunStep(name)
	if step != nil {
		err := m.runStepWithRetry(ctx, name, step)
		if err != nil {
			return err //nolint:wrapcheck // the caller wraps it as it wraps a real run's step error
		}
	}

	m.tally.previewed.Add(1)

	return nil
}

// dryRunStep returns the function that a dry run runs for the init step
// name, or nil for a step it only logs. The steps it returns check our own
// files before they reach the bastion, and every change they make checks
// skipForDryRun first, so a dry run can run them for their checks alone.
// config_files reads and filters our ocfp config, ocfp_cli_setup
// settles where the ocfp CLI comes from and finds a local build when it
// is asked for one, worker_service finds and checks the enrollment
// address, and declared_deployments checks the names in bastion.deploy.
func (m *Manager) dryRunStep(name string) func(context.Context) error {
	switch name {
	case "config_files":
		return m.copyConfigFiles
	case "ocfp_cli_setup":
		return m.setupOCFPCLI
	case "worker_service":
		return m.installWorkerService
	case declaredDeploymentsPhase:
		return m.deployDeclaredEnvironments
	default:
		return nil
	}
}

// updatePhaseProgress updates progress tracking and logging for a phase.
func (m *Manager) updatePhaseProgress(phaseName string, index, total int, reporter *ProgressReporter) {
	m.progress.CurrentStep = phaseName
	m.progress.CompletedSteps = index

	m.log.Infow("Executing phase",
		"phase", phaseName,
		"progress", fmt.Sprintf("%d/%d", index+1, total))

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, index, total)
	}
}

// executePhaseWithErrorHandling executes a phase with retry logic and checkpoint management.
func (m *Manager) executePhaseWithErrorHandling(ctx context.Context, phase struct {
	name string
	fn   func(context.Context) error
}, index, total int, reporter *ProgressReporter) error {
	err := m.runStepWithRetry(ctx, phase.name, phase.fn)
	if err != nil {
		return m.handlePhaseFailure(phase.name, index, total, err, reporter)
	}

	return m.handlePhaseSuccess(phase.name, index, total, reporter)
}

// finalStepError is an error that ends its step at once. The retry
// handler retries any error it can't classify, so a step whose work must
// not run twice, such as a deploy, says so with this.
type finalStepError interface {
	error
	FinalStep() bool
}

// runStepWithRetry runs the step name through the retry handler, except
// that an error that says it is final ends the step at once, unretried.
func (m *Manager) runStepWithRetry(ctx context.Context, name string, fn func(context.Context) error) error {
	var final error

	err := m.errorHandler.ExecuteWithRetry(ctx, name, func() error {
		err := fn(ctx)

		var f finalStepError
		if errors.As(err, &f) && f.FinalStep() {
			final = err

			return nil
		}

		return err
	})

	if final != nil {
		return final
	}

	return err //nolint:wrapcheck // the callers wrap it with the step's name
}

// handlePhaseFailure handles phase execution failure.
func (m *Manager) handlePhaseFailure(phaseName string, index, total int, err error, reporter *ProgressReporter) error {
	m.progress.Errors = append(m.progress.Errors, err)

	metadata := map[string]interface{}{
		"failed_phase": phaseName,
		"error_type":   "execution_failure",
		"attempt":      index + 1,
	}

	saveErr := m.checkpointManager.Save(m.progress, metadata)
	if saveErr != nil {
		m.log.Warnw("Failed to save failure checkpoint", "error", saveErr.Error())
	}

	if reporter != nil {
		reporter.ReportError(phaseName, err, m.errorHandler.maxRetries, m.errorHandler.maxRetries, index+1, total)
	}

	return fmt.Errorf("phase %s failed: %w", phaseName, err)
}

// handlePhaseSuccess handles phase execution success.
func (m *Manager) handlePhaseSuccess(phaseName string, index, total int, reporter *ProgressReporter) error {
	m.checkpointManager.MarkPhaseCompleted(m.progress, phaseName)

	metadata := map[string]interface{}{
		"completed_phase": phaseName,
		"progress":        float64(index+1) / float64(total) * percentageMultiplier,
		"timestamp":       time.Now(),
	}

	err := m.checkpointManager.Save(m.progress, metadata)
	if err != nil {
		m.log.Warnw("Failed to save checkpoint", "error", err)
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(m.progress.StartTime))
	}

	return nil
}

// finalizeInitialization handles completion tasks like checkpointing and reporting.
func (m *Manager) finalizeInitialization(ctx context.Context, phases []struct {
	name string
	fn   func(context.Context) error
}) {
	m.progress.CompletedSteps = len(phases)
	duration := time.Since(m.progress.StartTime)

	m.clearCheckpoints()

	// Report the final summary. A dry run's says that nothing changed.
	if m.reporter != nil {
		if m.isDryRun() {
			m.reporter.ReportDryRunSummary(duration, m.progress.TotalSteps,
				int(m.tally.previewed.Load()), int(m.tally.skipped.Load()))
		} else {
			// A parallel run's list is longer than the sequential one
			// that phases holds, so the total is the list the run used.
			m.reporter.ReportFinalSummary(true, duration, m.progress.TotalSteps, len(m.progress.Errors))
		}
	}

	// The populate step on the bastion has no terminal to show a new
	// first-run code on, so the close hands it to the operator's browser
	// once the managing system's setup page answers, or shows it once.
	m.handOffFirstRunCode(ctx)

	m.logFinished("Bastion initialization completed successfully",
		"duration", duration.String(),
		"total_phases", len(phases),
		"errors_encountered", len(m.progress.Errors))

	// Reboot if requested after successful initialization
	m.performRebootIfRequested(ctx)
}

// reportFailedDryRun closes a dry run that stopped at a step the real run
// would fail at with a summary that says the dry run failed and changed
// nothing. It counts the steps this run previewed before that one, and the
// steps a resumed run skipped. A real run that fails reports no summary, as
// it always has.
func (m *Manager) reportFailedDryRun() {
	if !m.isDryRun() || m.reporter == nil {
		return
	}

	m.reporter.ReportDryRunFailure(time.Since(m.progress.StartTime), m.progress.TotalSteps,
		int(m.tally.previewed.Load()), int(m.tally.skipped.Load()))
}

// clearCheckpoints removes the bloc's resume checkpoint once a run has
// finished, along with any checkpoint more than a week old. A dry run
// finishes without doing the work, so it leaves every checkpoint for the
// real run it belongs to.
func (m *Manager) clearCheckpoints() {
	if m.skipForDryRun("clear this bloc's resume checkpoint and remove checkpoints older than a week",
		"dir", m.checkpointManager.checkpointDir) {
		return
	}

	err := m.checkpointManager.Clear()
	if err != nil {
		m.log.Warnw("Failed to clear checkpoint", "error", err)
	}

	err = m.checkpointManager.CleanupOldCheckpoints(checkpointMaxAge)
	if err != nil {
		m.log.Warnw("Failed to cleanup old checkpoints", "error", err)
	}
}

// performRebootIfRequested reboots the bastion if the RebootAfterInit option is set.
func (m *Manager) performRebootIfRequested(ctx context.Context) {
	if !m.options.RebootAfterInit {
		return
	}

	m.log.Info("Reboot requested, rebooting bastion to apply updates...")

	if m.options.DryRun {
		m.log.Info("DRY RUN: Would reboot bastion")

		return
	}

	// Only reboot for remote execution mode (when SSH client is available)
	if m.sshClient == nil {
		m.log.Info("Local execution mode detected, skipping reboot")
		m.log.Info("Please manually reboot if needed for updates to take effect")

		return
	}

	m.executeRebootCommand(ctx)
}

// executeRebootCommand executes the reboot command on the remote bastion host.
func (m *Manager) executeRebootCommand(ctx context.Context) {
	rebootCmd := "sudo reboot"

	_, err := m.sshClient.ExecuteCommand(ctx, rebootCmd)
	if err != nil {
		m.log.Warnw("Failed to initiate reboot", "error", err)
		m.log.Info("You may need to manually reboot the bastion for updates to take effect")

		return
	}

	m.log.Info("Reboot initiated. Bastion will be unavailable briefly.")
	m.log.Info("Wait 1-2 minutes then verify with: ocfp ssh bastion")
}

// validatePrerequisites checks that required prerequisites are met.
func (m *Manager) validatePrerequisites() error {
	m.log.Debug("Validating prerequisites")

	// Check required configuration
	if m.config.Name == "" {
		return ErrBlocNameRequired
	}

	if m.config.Provider == "" {
		return ErrProviderRequired
	}

	// Check local tools
	requiredTools := []string{"ssh", "scp"}
	for _, tool := range requiredTools {
		_, err := exec.LookPath(tool)
		if err != nil {
			m.log.Warnw("Required tool not found", "tool", tool)
		}
	}

	// Create local directories
	logDir := filepath.Join(config.GetLogDir(), "provision")

	writeguard.Check("bastion provision log directory", logDir)

	err := os.MkdirAll(logDir, logDirectoryMode) // #nosec -- path components are from trusted config
	if err != nil {
		return fmt.Errorf("failed to create log directory: %w", err)
	}

	// Validate config overrides names (non-fatal warnings)
	m.validateOverrides()

	if warning := gitIdentityWarning(m.config); warning != "" {
		m.log.Warn(warning)
	}

	return nil
}

// gitIdentityWarning returns a warning when the bloc config leaves the
// bastion without a git identity, or "" when both keys are set. Genesis
// repo-init refuses to run without one, so provisioning exports a
// bloc-derived placeholder for that step alone, but any real commit made
// from the bastion still needs the configured identity.
func gitIdentityWarning(cfg *config.Config) string {
	user := cfg.Bastion.Git.User
	if user.Name != "" && user.Email != "" {
		return ""
	}

	return "Bloc config has no git identity: set bastion.git.user.name and bastion.git.user.email. " +
		"genesis repo-init on the bastion will use a placeholder identity for this run, " +
		"and commits made from the bastion need a real one."
}

// validateOverrides warns about unknown names in enable/disable and override maps.
func (m *Manager) validateOverrides() {
	// Build name sets from managers
	toolMgr := provision.NewAdvancedToolManager(m.config.Provider, m.config)
	snapMgr := provision.NewSnapManager(m.config.Provider, m.config)
	cfMgr := provision.NewCFPluginManager(m.config.Provider, m.config)

	toolNames := map[string]struct{}{}
	for _, t := range toolMgr.GetAdvancedBinaryTools() {
		toolNames[strings.ToLower(t.Name)] = struct{}{}
	}

	snapNames := map[string]struct{}{}
	for _, s := range snapMgr.GetSnapPackages() {
		snapNames[strings.ToLower(s.Name)] = struct{}{}
	}

	pluginNames := map[string]struct{}{}
	for _, p := range cfMgr.GetCFPlugins() {
		pluginNames[strings.ToLower(p.Name)] = struct{}{}
	}

	// Helper to check lists
	checkList := func(kind string, names map[string]struct{}, list []string) {
		for _, n := range list {
			if _, ok := names[strings.ToLower(n)]; !ok {
				m.log.Warnw("Unknown override name", "type", kind, "name", n)
			}
		}
	}

	// enable/disable
	checkList("tool", toolNames, m.config.Bastion.Tools.Enable)
	checkList("tool", toolNames, m.config.Bastion.Tools.Disable)
	checkList("snap", snapNames, m.config.Bastion.Snaps.Enable)
	checkList("snap", snapNames, m.config.Bastion.Snaps.Disable)
	checkList("cf_plugin", pluginNames, m.config.Bastion.CFPlugins.Enable)
	checkList("cf_plugin", pluginNames, m.config.Bastion.CFPlugins.Disable)

	// Per-item override maps keys
	for k := range m.config.Bastion.ToolOverrides {
		if _, ok := toolNames[strings.ToLower(k)]; !ok {
			m.log.Warnw("Unknown tool override key", "name", k)
		}
	}

	for k := range m.config.Bastion.SnapOverrides {
		if _, ok := snapNames[strings.ToLower(k)]; !ok {
			m.log.Warnw("Unknown snap override key", "name", k)
		}
	}

	for k := range m.config.Bastion.CFPluginOverrides {
		if _, ok := pluginNames[strings.ToLower(k)]; !ok {
			m.log.Warnw("Unknown CF plugin override key", "name", k)
		}
	}
}

// dryRunNotReadNote heads each dry-run preview section. A dry run never
// connects to the bastion, so the preview lists what init would write and
// cannot compare it with what is there.
const dryRunNotReadNote = "a dry run does not read the bastion's copies"

// previewConfigChanges prints the managed config files a full init would
// write, and then the system files. It needs a progress writer to print
// to, and does nothing without one.
func (m *Manager) previewConfigChanges() {
	if m.options.ProgressOut == nil {
		return
	}

	cfm := provision.NewConfigFileManager(m.config.Provider, m.config)

	_, _ = fmt.Fprintf(m.options.ProgressOut, "\n== Dry-run: configuration files init would write (%s) ==\n", dryRunNotReadNote)
	writeConfigFilePreview(m.options.ProgressOut, cfm.GetConfigFiles())

	m.previewSystemChanges()
}

// writeConfigFilePreview lists the managed config files the way the
// config-file script handles them. The script writes every enabled file,
// an empty one included, and sets a mode only when the file has one.
func writeConfigFilePreview(out io.Writer, files []provision.ConfigFile) {
	for _, file := range files {
		if !file.Enabled {
			continue
		}

		target := bastionDisplayPath(file.Path)
		if file.Mode != 0 {
			target = fmt.Sprintf("%s (mode %o)", target, os.FileMode(file.Mode))
		}

		// A file marked CheckExists is only created, so a copy already on
		// the bastion is left as it is.
		if file.CheckExists {
			_, _ = fmt.Fprintf(out, "~ create %s unless it is there\n", target)

			continue
		}

		_, _ = fmt.Fprintf(out, "~ write %s\n", target)
	}
}

// bastionDisplayPath writes a managed file's path the way it reads on the
// bastion. The home directory is the bastion user's, not the workstation's,
// so it stays as ~ rather than being expanded here.
func bastionDisplayPath(path string) string {
	return strings.NewReplacer("${HOME}", "~", "$HOME", "~", "${USER}", "$USER").Replace(path)
}

// previewSystemChanges prints the system files a full init would write.
func (m *Manager) previewSystemChanges() {
	_, _ = fmt.Fprintf(m.options.ProgressOut, "\n== Dry-run: system files init would write (%s) ==\n", dryRunNotReadNote)
	m.previewProfileChanges()
	m.previewEnvironmentChanges()
	m.previewAPTRepositories()
}

// previewProfileChanges shows the /etc/profile.d/ocfp.sh that init writes
// in place of whatever is there.
func (m *Manager) previewProfileChanges() {
	envMgr := provision.NewEnvironmentManager(m.config.Provider, m.config)
	// Build expected profile content
	var builder strings.Builder
	builder.WriteString("#!/bin/sh\n# OCFP environment variables\n# Generated by ocfp bastion provisioning\n\n")

	for k, v := range envMgr.GetSystemEnvironmentVarsForPreview() {
		fmt.Fprintf(&builder, "export %s='%s'\n", k, v)
	}

	_, _ = fmt.Fprintln(m.options.ProgressOut, "~ write /etc/profile.d/ocfp.sh")

	text := unifiedDiff("/etc/profile.d/ocfp.sh (bastion copy, not read)", "/etc/profile.d/ocfp.sh (what init writes)",
		"", builder.String())
	if text != "" {
		_, _ = fmt.Fprintln(m.options.ProgressOut, text)
	}
}

// previewEnvironmentChanges shows the entries init sets in /etc/environment.
// Init keeps the file's other lines, and the dry run cannot list them.
func (m *Manager) previewEnvironmentChanges() {
	envMgr := provision.NewEnvironmentManager(m.config.Provider, m.config)
	proposed := m.buildProposedEnvironment("", envMgr.GetSystemEnvironmentVarsForPreview())

	_, _ = fmt.Fprintln(m.options.ProgressOut, "\n== /etc/environment changes ==")

	text := unifiedDiff("/etc/environment (bastion copy, not read)", "/etc/environment (entries init sets)",
		"", proposed)
	if text != "" {
		_, _ = fmt.Fprintln(m.options.ProgressOut, text)
	}
}

// previewAPTRepositories shows the APT keys and repository lines init would
// add, each only when the bastion lacks it.
func (m *Manager) previewAPTRepositories() {
	repos := m.provConfig.GetAPTRepositories()
	if len(repos) == 0 {
		return
	}

	_, _ = fmt.Fprintln(m.options.ProgressOut, "\nAPT repos plan:")

	for _, repo := range repos {
		if !repo.Enabled {
			continue
		}

		if repo.GPGKey.Dest != "" {
			_, _ = fmt.Fprintf(m.options.ProgressOut, "~ install key %s unless it is there\n", repo.GPGKey.Dest)
		}

		if repo.SourceFile != "" && repo.SourceLine != "" {
			_, _ = fmt.Fprintf(m.options.ProgressOut, "~ add the repo line to %s unless it is there\n", repo.SourceFile)
		}
	}
}

// runPhasesSequential executes phases one by one (internal helper). offset
// is the number of steps in the run before the first of these.
func (m *Manager) runPhasesSequential(ctx context.Context, phases []struct {
	name string
	fn   func(context.Context) error
}, offset int) error {
	for index, phase := range phases {
		if m.shouldSkipPhase(phase.name) {
			m.log.Infow("Skipping phase", "phase", phase.name, "reason", "checkpoint exists")
			m.tally.skipped.Add(1)

			if m.reporter != nil {
				m.reporter.ReportPhaseSkipped(phase.name, "resumed and previously completed")
			}

			continue
		}

		number := offset + index
		m.progress.CurrentStep = phase.name
		m.progress.CompletedSteps = number

		if m.reporter != nil {
			m.reporter.ReportPhaseStart(phase.name, number, m.progress.TotalSteps)
		}

		if m.options.DryRun {
			err := m.previewStep(ctx, phase.name)
			if err != nil {
				m.progress.addError(err)

				return fmt.Errorf("phase %s failed: %w", phase.name, err)
			}

			continue
		}

		err := m.runStepWithRetry(ctx, phase.name, phase.fn)
		if err != nil {
			m.progress.Errors = append(m.progress.Errors, err)
			metadata := map[string]interface{}{"failed_phase": phase.name, "error_type": "execution_failure", "timestamp": time.Now()}
			_ = m.checkpointManager.Save(m.progress, metadata)

			return fmt.Errorf("phase %s failed: %w", phase.name, err)
		}

		m.checkpointManager.MarkPhaseCompleted(m.progress, phase.name)

		_ = m.checkpointManager.Save(m.progress, map[string]interface{}{"completed_phase": phase.name, "timestamp": time.Now()})
		if m.reporter != nil {
			m.reporter.ReportPhaseComplete(phase.name, time.Since(m.progress.StartTime))
		}
	}

	return nil
}

// runPhasesParallel executes phases concurrently with a worker limit.
// offset is the number of steps in the run before the first of these.
func (m *Manager) runPhasesParallel(ctx context.Context, phases []struct {
	name string
	fn   func(context.Context) error
}, offset int) error {
	workers := m.options.MaxWorkers
	if workers <= 0 {
		workers = defaultWorkerCount
	}

	tasks := make(chan task)
	errs := make(chan error, len(phases))

	// Start workers
	for range workers {
		go m.phaseWorker(ctx, tasks, errs)
	}

	// Enqueue tasks
	total := m.progress.TotalSteps

	for index, p := range phases {
		tasks <- task{name: p.name, fn: p.fn, index: offset + index, total: total}
	}

	close(tasks)

	// Collect results
	return m.collectWorkerResults(errs, len(phases))
}

// phaseWorker processes tasks from the task channel and reports results to the error channel.
func (m *Manager) phaseWorker(ctx context.Context, tasks <-chan task, errs chan<- error) {
	for task := range tasks {
		if m.shouldSkipPhase(task.name) {
			m.tally.skipped.Add(1)

			if m.reporter != nil {
				m.reporter.ReportPhaseSkipped(task.name, "resumed and previously completed")
			}

			errs <- nil

			continue
		}

		if m.reporter != nil {
			m.reporter.ReportPhaseStart(task.name, task.index, task.total)
		}

		// A dry run previews each step, as the sequential runner does, and
		// it records nothing in the checkpoint.
		if m.options.DryRun {
			err := m.previewStep(ctx, task.name)
			if err != nil {
				m.progress.addError(err)
			}

			errs <- err

			continue
		}

		err := m.runStepWithRetry(ctx, task.name, task.fn)
		if err == nil {
			m.checkpointManager.MarkPhaseCompleted(m.progress, task.name)

			_ = m.checkpointManager.Save(m.progress, map[string]interface{}{"completed_phase": task.name, "timestamp": time.Now()})
			if m.reporter != nil {
				m.reporter.ReportPhaseComplete(task.name, time.Since(m.progress.StartTime))
			}
		} else {
			m.progress.addError(err)
			_ = m.checkpointManager.Save(m.progress, map[string]interface{}{"failed_phase": task.name, "error_type": "execution_failure", "timestamp": time.Now()})
		}

		errs <- err
	}
}

// collectWorkerResults collects errors from worker goroutines and returns the first error encountered.
func (m *Manager) collectWorkerResults(errs <-chan error, numPhases int) error {
	var anyErr error

	for range numPhases {
		err := <-errs
		if err != nil {
			anyErr = err
		}
	}

	return anyErr
}

// getProviderInitializer returns the appropriate provider initializer.
//
//nolint:ireturn // returning interface type is intentional for provider pluggability
func (m *Manager) getProviderInitializer() (providers.BastionInitializer, error) {
	switch m.config.Provider {
	case "stackit":
		return providers.NewStackitBastionInit(m.config), nil
	case "aws":
		return providers.NewAWSBastionInit(m.config), nil
	case "azure":
		return providers.NewAzureBastionInit(m.config), nil
	case "gcp":
		return providers.NewGCPBastionInit(m.config), nil
	case "openstack":
		return providers.NewOpenStackBastionInit(m.config), nil
	case "vmware", "vsphere":
		return providers.NewVMwareBastionInit(m.config), nil
	case "pve":
		return providers.NewPVEBastionInit(m.config), nil
	default:
		return nil, ErrUnsupportedProvider(m.config.Provider)
	}
}

// createSSHClient creates an SSH client with the given connection details.
//
//nolint:ireturn // returning interface type is intentional to abstract SSH client
func (m *Manager) createSSHClient(details *ssh.ConnectionDetails) SSHClient {
	sshOptions := &ssh.ProvisioningOptions{
		DryRun:      m.options.DryRun,
		Force:       m.options.Force,
		Parallel:    m.options.Parallel,
		Resume:      m.options.Resume,
		Verbose:     m.options.Verbose,
		MaxWorkers:  m.options.MaxWorkers,
		ProgressOut: m.options.ProgressOut,
		LogFile:     m.options.LogFile,
	}

	return ssh.NewClient(details, sshOptions)
}

// loadProvisioningConfig loads the provisioning configuration.
//
//nolint:ireturn // returning interface type is intentional to abstract provision config
func (m *Manager) loadProvisioningConfig() provision.ProvisionConfig {
	return provision.NewConfig(m.config.Provider, m.config, m.deploymentModes)
}

// shouldSkipPhase determines if a phase should be skipped based on checkpoints.
func (m *Manager) shouldSkipPhase(phase string) bool {
	if !m.options.Resume {
		return false
	}

	return m.progress.isCompleted(phase)
}

// getProgressReporter returns a progress reporter if configured.
func (m *Manager) getProgressReporter() *ProgressReporter {
	if m.options.ProgressOut != nil {
		mode := SelectOutputMode(m.options.ProgressOut)

		return NewProgressReporter(m.options.ProgressOut, mode, m.progress)
	}

	return nil
}

// saveCheckpoint saves the current progress state.
func (m *Manager) saveCheckpoint() error {
	checkpointPath := filepath.Join(checkpointsDir(), fmt.Sprintf("bastion-%s.json", m.config.Name))

	// Implementation would save checkpoint data to file
	// For now, just create the directory
	dir := filepath.Dir(checkpointPath)

	writeguard.Check("bastion checkpoint directory", dir)

	err := os.MkdirAll(dir, logDirectoryMode) // #nosec -- path components are from trusted config
	if err != nil {
		return fmt.Errorf("failed to create checkpoint directory: %w", err)
	}

	return nil
}

// Phase implementation functions

func (m *Manager) setupSystem(ctx context.Context) error {
	m.log.Info("Setting up system configuration")

	systemConfig := m.provConfig.GetSystemConfig()

	// Set hostname if configured
	if systemConfig.Hostname.Enabled && systemConfig.Hostname.Pattern != "" {
		m.configureHostname(ctx, systemConfig.Hostname.Pattern)
	}

	// Wait for system stabilization
	if systemConfig.WaitTime > 0 {
		time.Sleep(time.Duration(systemConfig.WaitTime) * time.Second)
	}

	return nil
}

func (m *Manager) configureHostname(ctx context.Context, pattern string) {
	desired := m.expandVariables(pattern)

	current, err := m.getCurrentHostname(ctx)
	if err != nil {
		m.log.Warn("Failed to read current hostname", "error", err.Error())

		return
	}

	if current == desired {
		m.log.Infow("Hostname already set", "hostname", desired)

		return
	}

	m.setHostname(ctx, desired)
}

func (m *Manager) getCurrentHostname(ctx context.Context) (string, error) {
	res, err := m.sshClient.ExecuteCommand(ctx, "hostname")
	if err != nil {
		return "", fmt.Errorf("failed to get current hostname: %w", err)
	}

	return strings.TrimSpace(res.Stdout), nil
}

func (m *Manager) setHostname(ctx context.Context, desired string) {
	cmd := fmt.Sprintf("sudo hostnamectl set-hostname '%s' && echo '127.0.0.1 %s' | sudo tee -a /etc/hosts >/dev/null", desired, desired)

	_, err := m.sshClient.ExecuteCommand(ctx, cmd)
	if err != nil {
		m.log.Warn("Failed to set hostname", "error", err.Error())
	} else {
		m.log.Infow("Hostname set", "hostname", desired)
	}
}

func (m *Manager) setupSSHAgentForwarding(ctx context.Context) error {
	if m.skipForDryRun("enable SSH agent forwarding on the bastion",
		"github_ssh_port", m.config.Bastion.EffectiveGitHubSSHPort()) {
		return nil
	}

	m.log.Info("Configuring SSH agent forwarding")

	// Step 1: Enable SSHD agent forwarding
	if m.reporter != nil {
		m.reporter.ReportSubtaskProgress("ssh_agent_forwarding", 1, 3, "Enabling SSHD agent forwarding") //nolint:mnd
	}

	err := m.enableSSHDAgentForwarding(ctx)
	if err != nil {
		return err
	}

	// Step 2: Configure SSH client forwarding
	if m.reporter != nil {
		m.reporter.ReportSubtaskProgress("ssh_agent_forwarding", 2, 3, "Configuring SSH client forwarding") //nolint:mnd
	}

	m.configureSSHClientForwarding(ctx)

	// Step 3: Add GitHub host keys
	if m.reporter != nil {
		m.reporter.ReportSubtaskProgress("ssh_agent_forwarding", 3, 3, "Adding GitHub host keys") //nolint:mnd
	}

	m.addGitHubHostKeys(ctx)

	m.log.Info("SSH agent forwarding configured successfully")

	return nil
}

// enableSSHDAgentForwarding enables AllowAgentForwarding in sshd_config and restarts the SSH server.
func (m *Manager) enableSSHDAgentForwarding(ctx context.Context) error {
	checkCmd := "grep -q '^AllowAgentForwarding yes' /etc/ssh/sshd_config && echo 'enabled' || echo 'disabled'"

	result, err := m.sshClient.ExecuteCommand(ctx, checkCmd)
	if err != nil {
		m.log.Warn("Failed to check SSH agent forwarding status", "error", err.Error())

		return fmt.Errorf("failed to check SSH agent forwarding status: %w", err)
	}

	if strings.TrimSpace(result.Stdout) == "enabled" {
		return nil
	}

	m.log.Info("Enabling SSH agent forwarding in sshd_config")

	configureCmd := `sudo bash -c "grep -q '^AllowAgentForwarding' /etc/ssh/sshd_config && sudo sed -i 's/^AllowAgentForwarding.*/AllowAgentForwarding yes/' /etc/ssh/sshd_config || echo 'AllowAgentForwarding yes' | sudo tee -a /etc/ssh/sshd_config >/dev/null"`

	_, err = m.sshClient.ExecuteCommand(ctx, configureCmd)
	if err != nil {
		return fmt.Errorf("failed to configure SSH agent forwarding: %w", err)
	}

	return m.restartSSHDAndReconnect(ctx)
}

// restartSSHDAndReconnect restarts the SSH server and reconnects the client.
func (m *Manager) restartSSHDAndReconnect(ctx context.Context) error {
	m.log.Info("Restarting SSH server")

	restartCmd := "sudo systemctl restart sshd || sudo systemctl restart ssh"

	_, err := m.sshClient.ExecuteCommand(ctx, restartCmd)
	if err != nil {
		m.log.Warn("Failed to restart SSH server", "error", err.Error())

		return fmt.Errorf("failed to restart SSH server: %w", err)
	}

	m.log.Info("Waiting for SSH service to stabilize...")
	time.Sleep(3 * time.Second) //nolint:mnd // reasonable delay for SSH restart

	m.log.Info("Reconnecting with agent forwarding enabled")

	err = m.sshClient.Close()
	if err != nil {
		m.log.Warn("Failed to close SSH client during reconnection", "error", err.Error())
	}

	err = m.sshClient.Connect(ctx)
	if err != nil {
		return fmt.Errorf("failed to reconnect after SSH server restart: %w", err)
	}

	return nil
}

// gitHubSSHClientConfig renders the bastion's ~/.ssh/config stanza for
// github.com. On port 443 the stanza sends the connection to ssh.github.com,
// which is GitHub's SSH endpoint on the HTTPS port, for sites whose firewall
// inspects outbound port 22.
func gitHubSSHClientConfig(port int) string {
	var b strings.Builder

	b.WriteString("# Auto-generated by OCFP bastion init\n")
	b.WriteString("# Enable SSH agent forwarding for GitHub\n")
	b.WriteString("Host github.com\n")

	if port == config.GitHubSSHPortHTTPS {
		b.WriteString("    HostName ssh.github.com\n")
		b.WriteString("    Port 443\n")
	}

	b.WriteString("    ForwardAgent yes\n")
	b.WriteString("    StrictHostKeyChecking accept-new\n")

	return b.String()
}

// gitHubKeyscanCommand builds the ssh-keyscan command that seeds the bastion's
// known_hosts for GitHub. OpenSSH looks a host key up by the resolved HostName
// plus any non-default port, not by the name typed on the command line, so
// with the 443 stanza the entries must be keyed [ssh.github.com]:443.
// ssh-keyscan writes exactly that prefix when it is given -p 443, so the scan
// output is appended as is.
func gitHubKeyscanCommand(port int) string {
	target := "github.com"
	if port == config.GitHubSSHPortHTTPS {
		target = "-p 443 ssh.github.com"
	}

	return "mkdir -p ~/.ssh && ssh-keyscan -t rsa,ecdsa,ed25519 " + target +
		" >> ~/.ssh/known_hosts 2>/dev/null && chmod 600 ~/.ssh/known_hosts"
}

// configureSSHClientForwarding creates SSH client config to enable ForwardAgent for github.com.
func (m *Manager) configureSSHClientForwarding(ctx context.Context) {
	port := m.config.Bastion.EffectiveGitHubSSHPort()

	m.log.Infow("Configuring SSH client config for agent forwarding", "github_ssh_port", port)

	createSSHConfigCmd := fmt.Sprintf(`mkdir -p ~/.ssh && cat > ~/.ssh/config << 'EOF'
%s
EOF
chmod 600 ~/.ssh/config`, gitHubSSHClientConfig(port))

	_, err := m.sshClient.ExecuteCommand(ctx, createSSHConfigCmd)
	if err != nil {
		m.log.Warn("Failed to create SSH client config", "error", err.Error())
	}
}

// addGitHubHostKeys adds GitHub host keys to known_hosts.
func (m *Manager) addGitHubHostKeys(ctx context.Context) {
	port := m.config.Bastion.EffectiveGitHubSSHPort()

	m.log.Infow("Adding GitHub host keys to known_hosts", "github_ssh_port", port)

	_, err := m.sshClient.ExecuteCommand(ctx, gitHubKeyscanCommand(port))
	if err != nil {
		m.log.Warn("Failed to add GitHub host keys", "error", err.Error())
	} else {
		m.log.Info("GitHub host keys added to known_hosts")
	}
}

func (m *Manager) createDirectories(ctx context.Context) error {
	m.log.Info("Creating directories")

	directories := m.provConfig.GetDirectories()
	total := len(directories)

	for i, dir := range directories {
		expandedPath := m.expandVariables(dir.Path)

		if m.reporter != nil {
			m.reporter.ReportSubtaskProgress("directories", i+1, total, expandedPath)
		}

		cmd := fmt.Sprintf("mkdir -p \"%s\"", expandedPath)
		if dir.Mode != 0 {
			cmd += fmt.Sprintf(" && chmod %o \"%s\"", dir.Mode, expandedPath)
		}

		_, err := m.sshClient.ExecuteCommand(ctx, cmd)
		if err != nil {
			m.log.Error("Failed to create directory",
				"path", expandedPath,
				"error", err.Error())

			return fmt.Errorf("failed to create directory %s: %w", expandedPath, err)
		}

		m.log.Debugw("Directory created", "path", expandedPath)
	}

	return nil
}

func (m *Manager) copyConfigFiles(ctx context.Context) error {
	m.log.Info("Copying configuration files")

	// Copy OCFP configuration file
	err := m.copyOCFPConfig(ctx)
	if err != nil {
		return fmt.Errorf("failed to copy OCFP config: %w", err)
	}

	// Copy SSH keys
	err = m.copySSHKeys(ctx)
	if err != nil {
		m.log.Warn("Failed to copy SSH keys", "error", err.Error())
	}

	// Copy bootstrap state so vault populate (run on the bastion) can read the
	// real subnet CIDRs and artifacts endpoint. Non-fatal: a missing local
	// state file just means the populate falls back to its stateless path.
	err = m.copyBootstrapState(ctx)
	if err != nil {
		m.log.Warn("Failed to copy bootstrap state to bastion", "error", err.Error())
	}

	return nil
}

// copyBootstrapState transfers the bloc's bootstrap state file
// (~/.ocfp/<bloc>/state/<bloc>.json) to the identical path on the bastion.
//
// The bastion has no bootstrap state of its own, so `ocfp vault populate`
// (which runs there) otherwise falls back to degenerate stateless defaults:
// identical /18 subnets and mode/status-only blobstores. Propagating the
// operator's state file lets the state-backed populate paths emit the correct
// distinct /22 subnet CIDRs and the full artifacts-sourced blobstore secrets.
//
// The transfer is idempotent (it overwrites any prior copy) and skips
// gracefully with a warning when the local state file is absent.
func (m *Manager) copyBootstrapState(ctx context.Context) error {
	blocName := m.config.Name
	if blocName == "" {
		return ErrBlocNameRequired
	}

	localStateDir, err := state.GetStateDir(blocName)
	if err != nil {
		return fmt.Errorf("failed to resolve state directory: %w", err)
	}

	localStatePath := filepath.Join(localStateDir, blocName+".json")

	_, err = os.Stat(localStatePath)
	if err != nil {
		if os.IsNotExist(err) {
			m.log.Warn("Bootstrap state file not found; skipping state sync to bastion",
				"path", localStatePath,
				"bloc", blocName)

			return nil
		}

		return fmt.Errorf("failed to stat bootstrap state file %s: %w", localStatePath, err)
	}

	if m.skipForDryRun("copy the bootstrap state to the bastion", "bloc", blocName, "local", localStatePath) {
		return nil
	}

	remoteStatePath, err := m.getRemoteStatePath(ctx, blocName)
	if err != nil {
		return err
	}

	// Ensure the remote state directory exists before the transfer. The SFTP
	// path creates parent dirs, but the SCP/cat fallbacks rely on it existing.
	remoteStateDir := filepath.Dir(remoteStatePath)

	_, err = m.sshClient.ExecuteCommand(ctx, fmt.Sprintf("mkdir -p %q", remoteStateDir))
	if err != nil {
		m.log.Warn("Failed to pre-create remote state directory",
			"dir", remoteStateDir,
			"error", err.Error())
	}

	transferOpts := ssh.TransferOptions{
		Recursive:    false,
		Preserve:     false,
		Compress:     false,
		Progress:     nil,
		MaxRetries:   0,
		ChunkSize:    0,
		Verify:       true,
		BackupRemote: false,
	}

	err = m.sshClient.TransferFile(ctx, localStatePath, remoteStatePath, transferOpts)
	if err != nil {
		return fmt.Errorf("failed to transfer bootstrap state file: %w", err)
	}

	m.log.Info("Transferred bootstrap state to bastion",
		"bloc", blocName,
		"remote_path", remoteStatePath)

	return nil
}

// getRemoteStatePath returns the bastion-side bootstrap state file path,
// mirroring the local ~/.ocfp/<bloc>/state/<bloc>.json layout under the
// remote HOME directory.
func (m *Manager) getRemoteStatePath(ctx context.Context, blocName string) (string, error) {
	homeResult, err := m.sshClient.ExecuteCommand(ctx, "echo $HOME")
	if err != nil {
		return "", fmt.Errorf("failed to get remote home directory: %w", err)
	}

	remoteHome := strings.TrimSpace(homeResult.Stdout)
	if remoteHome == "" {
		remoteHome = "/home/" + m.config.Bastion.SSHUser
	}

	return filepath.Join(remoteHome, ".ocfp", blocName, "state", blocName+".json"), nil
}

// setupAPTRepositories sets up APT repositories only.
func (m *Manager) setupAPTRepositories(_ctx context.Context) error {
	m.log.Info("Setting up APT repositories")

	// For now, this is a minimal implementation
	// APT repository setup is typically handled by the provisioning script
	// or is already configured on the system
	return nil
}

// filterEnabledBinaryTools returns only enabled binary tools.
func filterEnabledBinaryTools(tools []provision.BinaryTool) []provision.BinaryTool {
	var enabled []provision.BinaryTool

	for _, t := range tools {
		if t.Enabled {
			enabled = append(enabled, t)
		}
	}

	return enabled
}

// filterEnabledAdvancedTools returns only enabled advanced binary tools.
func filterEnabledAdvancedTools(tools []provision.AdvancedBinaryTool) []provision.AdvancedBinaryTool {
	var enabled []provision.AdvancedBinaryTool

	for _, t := range tools {
		if t.Enabled {
			enabled = append(enabled, t)
		}
	}

	return enabled
}

func (m *Manager) installPackages(ctx context.Context) error {
	m.log.Info("Installing system packages")

	packages := m.provConfig.GetPackages()
	if len(packages) == 0 {
		m.log.Info("No packages to install")

		return nil
	}

	script := m.buildPackageInstallScript(packages)

	return m.executeScript(ctx, script, "packages")
}

// buildPackageInstallScript generates the full package installation script.
func (m *Manager) buildPackageInstallScript(packages map[string]provision.PackageGroup) string {
	scriptGen := provision.NewScriptGenerator(m.config.Provider, m.config)

	var scriptLines []string

	// Add basic logging functions and post-install helper functions
	scriptLines = append(scriptLines, `#!/bin/bash
set -euo pipefail

# Logging functions
log_info() {
    echo -e "\033[0;34m[INFO]\033[0m $1"
}

log_success() {
    echo -e "\033[0;32m[SUCCESS]\033[0m $1"
}

log_error() {
    echo -e "\033[0;31m[ERROR]\033[0m $1"
}

`)

	scriptLines = append(scriptLines, scriptGen.GeneratePostInstallFunctions())

	// Add APT repository setup (required for provider-specific packages like stackit)
	repositories := m.provConfig.GetAPTRepositories()
	if len(repositories) > 0 {
		scriptLines = append(scriptLines, "\n")
		scriptLines = append(scriptLines, scriptGen.GenerateRepositoryScript(repositories))
		scriptLines = append(scriptLines, "\n")
	}

	scriptLines = append(scriptLines, `

# Recover from any previously interrupted dpkg operations
sudo dpkg --configure -a

# Ensure apt cache is up to date
log_info 'Updating package cache'
sudo apt-get update -qq

`)

	packageScript := scriptGen.GeneratePackageScript(packages)
	scriptLines = append(scriptLines, packageScript)

	return strings.Join(scriptLines, "\n")
}

func (m *Manager) installBinaryTools(ctx context.Context) error {
	m.log.Info("Installing binary tools")

	// Collect enabled tool names for post-install progress reporting
	baseTools := m.provConfig.GetBinaryTools()
	advMgr := provision.NewAdvancedToolManager(m.config.Provider, m.config)
	advTools := advMgr.GetAdvancedBinaryTools()

	enabledBase := filterEnabledBinaryTools(baseTools)
	enabledAdv := filterEnabledAdvancedTools(advTools)

	// Deduplicate tool names (a tool may appear in both base and advanced)
	toolNames := deduplicateToolNames(enabledBase, enabledAdv)

	// Generate and execute binary tools installation scripts
	// 1. Base tools (genesis, safe, graft/spruce, vault, bosh, cf, etc.)
	scriptGen := provision.NewScriptGenerator(m.config.Provider, m.config)
	baseScript := scriptGen.GenerateBinaryToolScript(baseTools)

	if baseScript != "" {
		err := m.executeScript(ctx, baseScript, "binary-tools-base")
		if err != nil {
			return fmt.Errorf("failed to install base binary tools: %w", err)
		}
	}

	// 2. Advanced tools (fly, bun, nvm, etc.)
	advScript := advMgr.GenerateAdvancedToolScript(ctx)

	if advScript != "" {
		err := m.executeScript(ctx, advScript, "binary-tools-advanced")
		if err != nil {
			return fmt.Errorf("failed to install advanced binary tools: %w", err)
		}
	}

	// Report progress after execution with actual install verification
	if m.reporter != nil {
		m.reportBinaryToolResults(ctx, toolNames)
	}

	return nil
}

// reportBinaryToolResults checks each tool's availability and reports accurate progress.
func (m *Manager) reportBinaryToolResults(ctx context.Context, toolNames []string) {
	totalTools := len(toolNames)

	for toolIndex, name := range toolNames {
		cmd := fmt.Sprintf("%scommand -v %s >/dev/null 2>&1 && echo installed || echo missing", brewShellEnvSetup, name)

		result, err := m.sshClient.ExecuteCommand(ctx, cmd)

		status := name
		if err != nil || strings.TrimSpace(result.Stdout) != "installed" {
			status = name + " (missing)"
			m.log.Warnw("Binary tool not available after install", "tool", name)
		}

		m.reporter.ReportSubtaskProgress("binary_tools", toolIndex+1, totalTools, status)
	}
}

// deduplicateToolNames returns a unique list of tool names from base and advanced tools,
// using the check command (or name) as the deduplication key.
func deduplicateToolNames(base []provision.BinaryTool, advanced []provision.AdvancedBinaryTool) []string {
	seen := make(map[string]struct{})

	var names []string

	for _, t := range base {
		if _, exists := seen[t.Name]; !exists {
			seen[t.Name] = struct{}{}
			names = append(names, t.Name)
		}
	}

	for _, t := range advanced {
		if _, exists := seen[t.Name]; !exists {
			seen[t.Name] = struct{}{}
			names = append(names, t.Name)
		}
	}

	return names
}

func (m *Manager) cloneGitRepositories(ctx context.Context) error {
	m.log.Info("Cloning/updating git repositories")

	repos := m.provConfig.GetGitRepositories()
	if len(repos) == 0 {
		return nil
	}

	total := len(repos)
	completed := 0

	// Worker pool setup
	workers := m.options.MaxWorkers
	if workers <= 0 {
		workers = defaultWorkerCount
	}

	jobs := make(chan job)
	errs := make(chan error, total)

	// Start workers
	for range workers {
		go m.gitCloneWorker(ctx, jobs, errs, m.reporter, total, &completed)
	}

	// Create and enqueue jobs
	m.createGitJobs(interface{}(repos), jobs)

	// Collect results
	var anyErr error

	for range total {
		err := <-errs
		if err != nil {
			anyErr = err
		}
	}

	return anyErr
}

// gitCloneWorker processes git clone/update jobs with retry logic for rate limits.
func (m *Manager) gitCloneWorker(ctx context.Context, jobs <-chan job, errs chan<- error, reporter *ProgressReporter, total int, completed *int) {
	for job := range jobs {
		result, err := m.executeGitJobWithRetry(ctx, &job)
		errs <- m.buildGitJobError(&job, result, err)

		*completed++
		if reporter != nil {
			reporter.ReportSubtaskProgress("git_repos", *completed, total, job.name)
		}
	}
}

// executeGitJobWithRetry runs a git job with exponential backoff for transient errors.
func (m *Manager) executeGitJobWithRetry(ctx context.Context, j *job) (*ssh.CommandResult, error) { //nolint:varnamelen
	backoff := gitBackoffInitial

	var (
		err    error
		result *ssh.CommandResult
	)

	for attempt := 1; attempt <= gitMaxAttempts; attempt++ {
		result, err = m.sshClient.ExecuteCommand(ctx, j.cmd)
		if err == nil {
			return result, nil
		}

		m.logGitFailure(j.name, attempt, result)

		if !m.isTransientGitError(err) {
			return result, fmt.Errorf("git job %s failed: %w", j.name, err)
		}

		m.log.Warnw("Git op limited, backing off", "repo", j.name, "attempt", attempt, "delay", backoff.String())

		select {
		case <-ctx.Done():
			return result, fmt.Errorf("git job %s canceled: %w", j.name, err)
		case <-time.After(backoff):
		}

		backoff *= 2

		// On final attempt, try without shallow depth
		if attempt == gitMaxAttempts-1 {
			j.cmd = strings.ReplaceAll(j.cmd, " --depth 1", "")
		}
	}

	return result, fmt.Errorf("git job %s failed after retries: %w", j.name, err)
}

// isTransientGitError checks if a git error is transient and worth retrying.
func (m *Manager) isTransientGitError(err error) bool {
	emsg := strings.ToLower(err.Error())

	return strings.Contains(emsg, "rate limit") ||
		strings.Contains(emsg, "429") ||
		strings.Contains(emsg, "temporarily") ||
		strings.Contains(emsg, "timeout")
}

// logGitFailure logs details of a failed git operation.
func (m *Manager) logGitFailure(repoName string, attempt int, result *ssh.CommandResult) {
	if result == nil {
		return
	}

	m.log.Errorw("Git operation failed",
		"repo", repoName,
		"attempt", attempt,
		"exit_code", result.ExitCode,
		"stdout", result.Stdout,
		"stderr", result.Stderr)
}

// sshCloneHint names the two usual causes of a failed SSH clone on the
// bastion, since the git error itself rarely says which one it was.
const sshCloneHint = "The clone runs over SSH, so this usually means the forwarded agent holds no key for GitHub, or the site blocks outbound port 22. " +
	"Run ssh-add on this machine and rerun, or set bastion.githubSshPort to 443 to reach GitHub through ssh.github.com."

// isSSHGitURL reports whether a repository URL is cloned over SSH, where the
// bastion depends on the forwarded agent and on outbound port 22.
func isSSHGitURL(url string) bool {
	return strings.HasPrefix(url, "git@") || strings.HasPrefix(url, "ssh://")
}

// buildGitJobError constructs the appropriate error for a git job result. A
// failed SSH clone carries sshCloneHint on top of the git error.
func (m *Manager) buildGitJobError(j *job, result *ssh.CommandResult, err error) error {
	if err == nil {
		return nil
	}

	var wrapped error
	if result != nil && result.Stderr != "" {
		wrapped = fmt.Errorf("git op failed for %s: %w (stderr: %s)", j.name, err, result.Stderr)
	} else {
		wrapped = fmt.Errorf("git op failed for %s: %w", j.name, err)
	}

	if isSSHGitURL(j.url) {
		return fmt.Errorf("%w. %s", wrapped, sshCloneHint)
	}

	return wrapped
}

// createGitJobs creates git clone/update jobs for each repository and enqueues them.
func (m *Manager) createGitJobs(repos interface{}, jobs chan<- job) {
	// Convert interface{} to git repositories
	gitRepos, ok := repos.([]provision.GitRepository)
	if !ok {
		m.log.Error("Invalid type for repos parameter, expected []provision.GitRepository")

		return
	}

	for index, repo := range gitRepos {
		dest := m.expandVariables(repo.Dest)
		branch := repo.Branch
		depth := repo.Depth
		// Build command: update if exists
		var cmd string
		// sanitize defaults
		if depth <= 0 {
			depth = gitDefaultDepth
		}

		// An existing checkout keeps whatever origin it was cloned with, so a
		// repo that moves upstream leaves every already-provisioned bastion
		// fetching the old fork forever while a fresh one gets the new URL.
		// Reconcile origin with the configured URL before fetching.
		setOrigin := fmt.Sprintf("git remote set-url origin '%s' 2>/dev/null || git remote add origin '%s'", repo.URL, repo.URL)

		if branch != "" {
			// The clones are CLI-owned, so the branch is reset onto the
			// remote tip rather than pulled: a fast-forward pull fails once
			// origin points at a fork whose history diverged from the old
			// one. The explicit refspec matters too, because a single-branch
			// clone never fetches a branch it was not cloned with.
			fetch := fmt.Sprintf("git fetch --prune origin '+refs/heads/%s:refs/remotes/origin/%s'", branch, branch)
			checkout := fmt.Sprintf("git checkout -q -B '%s' 'origin/%s'", branch, branch)
			cmd = fmt.Sprintf("if [ -d \"%s/.git\" ]; then cd \"%s\" && %s && %s && %s; else git clone '%s' -b '%s' --depth %d \"%s\"; fi", dest, dest, setOrigin, fetch, checkout, repo.URL, branch, depth, dest)
		} else {
			cmd = fmt.Sprintf("if [ -d \"%s/.git\" ]; then cd \"%s\" && %s && git fetch --all --prune && git pull --ff-only; else git clone '%s' --depth %d \"%s\"; fi", dest, dest, setOrigin, repo.URL, depth, dest)
		}

		jobs <- job{index: index, name: repo.Name, url: repo.URL, cmd: cmd}
	}

	close(jobs)
}

func (m *Manager) setupGenesis(_ctx context.Context) error {
	// Genesis is now installed as part of the binary_tools phase
	// This phase is kept for main installation once genesis 3.1 has an official release.
	return nil
}

func (m *Manager) runCustomScripts(ctx context.Context) error {
	m.log.Info("Creating completion markers")

	// Create the provisioned marker on the OS disk, not in the home
	// directory, which is persisted across an OS replacement.
	cmd := provisionedMarkerWriteCommand()

	_, err := m.sshClient.ExecuteCommand(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to create provisioned marker: %w", err)
	}

	m.log.Info("Provisioned marker created successfully")

	return nil
}

// verificationTools lists the commands that must exist once provisioning is
// done. It tracks the config rather than a fixed list: graft is only expected
// when it is actually installed, and pmx only on PVE. `spruce` is always
// expected, whether graft or the upstream binary is standing behind it.
func (m *Manager) verificationTools() []string {
	tools := []string{"genesis", "safe", "spruce", "bao", "bosh", "cf", "credhub", "uaa"}

	brewMgr := provision.NewBrewManager(m.config.Provider, m.config)

	if brewMgr.PackageEnabled("graft") {
		tools = append(tools, "graft")
	}

	if brewMgr.PackageEnabled("pmx") {
		tools = append(tools, "pmx")
	}

	// vault only verified when secrets_backend=vault; bao covers the default
	// openbao path.
	if m.config.SecretsBackendName() == "vault" {
		tools = append(tools, "vault")
	}

	return tools
}

func (m *Manager) verifyInstallation(ctx context.Context) error {
	m.log.Info("Verifying installation")

	// Check if provisioning completed successfully
	tools := m.verificationTools()

	totalSteps := 1 + len(tools)

	if m.reporter != nil {
		m.reporter.ReportSubtaskProgress("verification", 1, totalSteps, "Checking provisioning marker")
	}

	cmd := provisionedMarkerCheckCommand() + " >/dev/null 2>&1 && echo 'provisioned' || echo 'not-provisioned'"

	result, err := m.sshClient.ExecuteCommand(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to check provisioning status: %w", err)
	}

	if strings.TrimSpace(result.Stdout) != "provisioned" {
		return ErrBastionProvisioningDidNotComplete
	}

	// Verify key tools are available
	var missingTools []string

	for toolIndex, tool := range tools {
		cmd := brewShellEnvSetup + "command -v " + tool

		_, err := m.sshClient.ExecuteCommand(ctx, cmd)
		if err != nil {
			missingTools = append(missingTools, tool)
			m.log.Warnw("Tool not available", "tool", tool)
		} else {
			m.log.Debugw("Tool verified", "tool", tool)
		}

		if m.reporter != nil {
			status := "Verified " + tool
			if err != nil {
				status = "Missing " + tool
			}

			m.reporter.ReportSubtaskProgress("verification", toolIndex+2, totalSteps, status) //nolint:mnd
		}
	}

	if len(missingTools) > 0 {
		return fmt.Errorf("%w: %s", ErrVerificationMissingTools, strings.Join(missingTools, ", "))
	}

	return nil
}

// Helper methods

// copyOCFPConfig transfers a filtered OCFP configuration to the bastion.
// The filtered config includes global settings (debug, verbose) and only
// the bloc configuration being initialized (m.config.Name).
//
// The filtering process:
//  1. Loads the full ConfigFile from ~/.ocfp/config.yml
//  2. Extracts global debug/verbose settings
//  3. Includes only the bloc specified by m.config.Name
//  4. Marshals filtered config to YAML
//  5. Transfers via SSH to bastion ~/.ocfp/config.yml
//
// Returns an error if:
//   - Config file not found
//   - Bloc not present in config
//   - YAML marshaling fails
//   - SSH transfer fails
func (m *Manager) copyOCFPConfig(ctx context.Context) error {
	// Find and load config file
	configPath, err := m.findConfigFile()
	if err != nil {
		return err
	}

	// Load and filter config data
	configFileData, err := m.loadConfigFile(configPath)
	if err != nil {
		return err
	}

	// Create filtered config for this bloc
	filteredConfig, err := m.createFilteredConfig(configFileData, configPath)
	if err != nil {
		return err
	}

	// Marshal to YAML
	yamlBytes, err := yaml.Marshal(filteredConfig)
	if err != nil {
		return fmt.Errorf("failed to marshal filtered config: %w", err)
	}

	// Write to temp file and transfer
	return m.transferConfigToBastion(ctx, yamlBytes)
}

// defaultOCFPConfigPath resolves the default config.yml location: the new
// XDG config root, with a dual-read fallback to the pre-migration
// ~/.ocfp/config.yml when only that exists. Returns "" if ConfigHome()
// cannot be determined (e.g. os.UserHomeDir failed).
func defaultOCFPConfigPath() string {
	configHome := config.ConfigHome()
	if configHome == "" {
		return ""
	}

	newPath := filepath.Join(configHome, "config.yml")
	legacyPath := filepath.Join(config.OcfpHome(), "config.yml")

	path, _ := config.ResolveExisting(newPath, legacyPath)

	return path
}

// findConfigFile locates the OCFP configuration file from standard paths.
func (m *Manager) findConfigFile() (string, error) {
	configPaths := []string{
		defaultOCFPConfigPath(),
		"config/config.yml",
	}

	for _, path := range configPaths {
		if path == "" {
			continue
		}

		cleanPath := filepath.Clean(path)

		_, err := os.Stat(cleanPath) // #nosec -- path components are from trusted HOME env
		if err == nil {
			return cleanPath, nil
		}
	}

	return "", ErrOCFPConfigurationFileNotFound
}

// loadConfigFile reads and parses the OCFP configuration file.
func (m *Manager) loadConfigFile(configPath string) (*config.ConfigFile, error) {
	configFileData := &config.ConfigFile{
		Debug:   false,
		Verbose: false,
		Blocs:   map[string]*config.Config{},
	}

	m.log.Debug("Loading config for filtering",
		"config_path", configPath,
		"bloc_name", m.config.Name)

	// Validate config path for security
	err := security.ValidatePath(configPath)
	if err != nil {
		return nil, fmt.Errorf("invalid config path %s: %w", configPath, err)
	}

	configBytes, err := os.ReadFile(configPath) // #nosec G304 -- path validated above
	if err != nil {
		return nil, fmt.Errorf("failed to read config file %s: %w", configPath, err)
	}

	err = yaml.Unmarshal(configBytes, configFileData)
	if err != nil {
		return nil, fmt.Errorf("failed to parse config file %s: %w", configPath, err)
	}

	m.log.Debug("Config file loaded",
		"total_blocs", len(configFileData.Blocs),
		"debug", configFileData.Debug,
		"verbose", configFileData.Verbose)

	return configFileData, nil
}

// createFilteredConfig creates a filtered config containing only the target bloc.
func (m *Manager) createFilteredConfig(configFileData *config.ConfigFile, configPath string) (*config.ConfigFile, error) {
	blocName := m.config.Name

	blocConfig, exists := configFileData.Blocs[blocName]
	if !exists {
		return nil, fmt.Errorf("%w: bloc '%s' in file %s", ErrBlocNotFoundInConfig, blocName, configPath)
	}

	// Copy the whole file and narrow only Blocs. Copying section-by-section
	// silently dropped every global the bastion needs — a missing global
	// tailscale section made the bastion's own config load fail
	// ValidateIngress for blocs with ingress.provider: tailscale. Starting
	// from the loaded file means new top-level sections are synced by
	// default rather than by remembering to add them here.
	// A workstation credential path is unusable on the bastion and takes
	// precedence over its GOOGLE_APPLICATION_CREDENTIALS environment. Resolve
	// it before transfer, including config-only sync, into the owner-only YAML.
	// Copy the bloc so local paths and caller-owned config remain untouched.
	if blocConfig.Provider == "gcp" {
		raw, err := providers.NewGCPBastionInit(m.config).CredentialsJSON()
		if err != nil {
			return nil, fmt.Errorf("resolve GCP credentials for config sync: %w", err)
		}

		remoteBloc := *blocConfig
		remoteBloc.ServiceAccountKeyPath = ""
		remoteBloc.ServiceAccountJSON = raw
		blocConfig = &remoteBloc
	}

	filtered := *configFileData
	filtered.Blocs = map[string]*config.Config{
		blocName: blocConfig,
	}
	filteredConfig := &filtered

	m.log.Info("Created filtered config",
		"bloc", blocName,
		"included_blocs", 1)

	return filteredConfig, nil
}

// transferConfigToBastion writes YAML config to temp file and transfers to bastion.
func (m *Manager) transferConfigToBastion(ctx context.Context, yamlBytes []byte) error {
	if m.skipForDryRun("copy the ocfp config, filtered to this bloc, to ~/.ocfp/config.yml on the bastion",
		"bloc", m.config.Name, "bytes", len(yamlBytes)) {
		return nil
	}

	// Create temp file for transfer
	tmpFile, err := os.CreateTemp("", "ocfp-config-*.yml")
	if err != nil {
		return fmt.Errorf("failed to create temp config file: %w", err)
	}

	tmpPath := tmpFile.Name()

	defer func() {
		removeErr := os.Remove(tmpPath)
		if removeErr != nil {
			m.log.Warn("Failed to remove temp config file", "path", tmpPath, "error", removeErr)
		}
	}()

	// Write YAML to temp file
	err = m.writeTempConfigFile(tmpFile, yamlBytes)
	if err != nil {
		return err
	}

	// Get remote path and transfer
	remoteConfigPath, err := m.getRemoteConfigPath(ctx)
	if err != nil {
		return err
	}

	transferOpts := ssh.TransferOptions{
		Recursive:    false,
		Preserve:     false,
		Compress:     false,
		Progress:     nil,
		MaxRetries:   0,
		ChunkSize:    0,
		Verify:       true,
		BackupRemote: false,
	}

	err = m.sshClient.TransferFile(ctx, tmpPath, remoteConfigPath, transferOpts)
	if err != nil {
		return fmt.Errorf("failed to transfer filtered config file: %w", err)
	}

	// Restrict the synced config to its owner. It carries the tailnet auth key
	// in cleartext, and bastions are shared by the whole team, so the transfer
	// default leaves a tailnet-joining credential readable by every account on
	// the host. Fatal on failure: succeeding here while the file stays
	// world-readable would report a secret as protected when it is not.
	chmodCmd := fmt.Sprintf("chmod 600 %q", remoteConfigPath)

	_, err = m.sshClient.ExecuteCommand(ctx, chmodCmd)
	if err != nil {
		return fmt.Errorf("failed to restrict permissions on %s: %w", remoteConfigPath, err)
	}

	m.log.Info("Transferred filtered config to bastion",
		"bloc", m.config.Name,
		"remote_path", remoteConfigPath)

	return nil
}

// writeTempConfigFile writes YAML bytes to a temporary file.
func (m *Manager) writeTempConfigFile(tmpFile *os.File, yamlBytes []byte) error {
	_, err := tmpFile.Write(yamlBytes)
	if err != nil {
		closeErr := tmpFile.Close()
		if closeErr != nil {
			m.log.Warn("Failed to close temp file after write error", "error", closeErr)
		}

		return fmt.Errorf("failed to write temp config file: %w", err)
	}

	err = tmpFile.Close()
	if err != nil {
		return fmt.Errorf("failed to close temp config file: %w", err)
	}

	return nil
}

// getRemoteConfigPath determines the remote config file path on the bastion.
func (m *Manager) getRemoteConfigPath(ctx context.Context) (string, error) {
	homeResult, err := m.sshClient.ExecuteCommand(ctx, "echo $HOME")
	if err != nil {
		return "", fmt.Errorf("failed to get remote home directory: %w", err)
	}

	remoteHome := strings.TrimSpace(homeResult.Stdout)
	if remoteHome == "" {
		// Fallback to constructing from SSH user
		remoteHome = "/home/" + m.config.Bastion.SSHUser
	}

	return remoteHome + "/.ocfp/config.yml", nil
}

func (m *Manager) copySSHKeys(ctx context.Context) error {
	keyBaseName := m.config.Name + "-bastion"
	homeDir, _ := os.UserHomeDir()

	privateKeyPath := filepath.Join(homeDir, ".ssh", keyBaseName)
	publicKeyPath := filepath.Join(homeDir, ".ssh", keyBaseName+".pub")

	if m.isDryRun() {
		m.previewSSHKeyCopy(privateKeyPath, publicKeyPath)

		return nil
	}

	// Copy private key
	_, err := os.Stat(privateKeyPath)
	if err == nil {
		remotePrivateKey := "~/.ssh/" + keyBaseName
		transferOpts := ssh.TransferOptions{
			Recursive:    false,
			Preserve:     false,
			Compress:     false,
			Progress:     nil,
			MaxRetries:   0,
			ChunkSize:    0,
			Verify:       false,
			BackupRemote: false,
		}

		err := m.sshClient.TransferFile(ctx, privateKeyPath, remotePrivateKey, transferOpts)
		if err != nil {
			return fmt.Errorf("failed to copy private key: %w", err)
		}

		// Set proper permissions
		cmd := "chmod 600 ~/.ssh/" + keyBaseName

		_, err = m.sshClient.ExecuteCommand(ctx, cmd)
		if err != nil {
			m.log.Warn("Failed to set private key permissions", "error", err.Error())
		}
	}

	// Copy public key
	_, err = os.Stat(publicKeyPath)
	if err == nil {
		remotePublicKey := fmt.Sprintf("~/.ssh/%s.pub", keyBaseName)
		transferOpts := ssh.TransferOptions{
			Recursive:    false,
			Preserve:     false,
			Compress:     false,
			Progress:     nil,
			MaxRetries:   0,
			ChunkSize:    0,
			Verify:       false,
			BackupRemote: false,
		}

		err := m.sshClient.TransferFile(ctx, publicKeyPath, remotePublicKey, transferOpts)
		if err != nil {
			return fmt.Errorf("failed to copy public key: %w", err)
		}
	}

	return nil
}

// previewSSHKeyCopy is the dry run of copySSHKeys. It names the key files
// the real copy would send, which are the ones that exist here, and sends
// nothing.
func (m *Manager) previewSSHKeyCopy(paths ...string) {
	var present []string

	for _, path := range paths {
		_, err := os.Stat(path)
		if err == nil {
			present = append(present, path)
		}
	}

	if len(present) > 0 {
		m.logDryRun("copy the bloc's bastion SSH keys to ~/.ssh on the bastion", "files", present)
	}
}

// resolveGitHubToken checks for a GitHub token in the environment or via the gh CLI.
// Called once at Manager creation to avoid repeated exec calls. A dry run
// runs no command, so it takes the token from the environment only, and it
// logs that it didn't ask the gh CLI.
func resolveGitHubToken(ctx context.Context, log logger.Logger, dryRun bool) string {
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		return token
	}

	if dryRun {
		log.Infow("DRY RUN: Did not ask the gh CLI for a GitHub token, because GITHUB_TOKEN is not set and a dry run runs no command")

		return ""
	}

	ghCtx, cancel := context.WithTimeout(ctx, 5*time.Second) //nolint:mnd // short timeout for local CLI call
	defer cancel()

	out, err := exec.CommandContext(ghCtx, "gh", "auth", "token").Output() // #nosec -- gh is a trusted CLI tool
	if err == nil {
		if token := strings.TrimSpace(string(out)); token != "" {
			log.Infow("Using GitHub token from gh CLI for bastion provisioning")

			return token
		}
	}

	log.Warnw("GITHUB_TOKEN not set and gh CLI not available; GitHub API calls on bastion may be rate-limited")

	return ""
}

func (m *Manager) getEnvironmentVariables() map[string]string {
	// This would get environment variables from the provider initializer
	// For now, return basic variables
	env := map[string]string{
		"OCFP_BLOC":     m.config.Name,
		"OCFP_PROVIDER": m.config.Provider,
	}

	// Add provider-specific variables based on the provider
	m.addProviderEnvVars(env)

	// Pass cached GitHub token to avoid API rate limiting on bastion
	if m.githubToken != "" {
		env["GITHUB_TOKEN"] = m.githubToken
	}

	return env
}

// addProviderEnvVars adds provider-specific environment variables to the given map.
func (m *Manager) addProviderEnvVars(env map[string]string) {
	switch m.config.Provider {
	case "stackit":
		m.addStackitEnvVars(env)
	case "aws":
		m.addAWSEnvVars(env)
	}
}

// addStackitEnvVars adds STACKIT-specific environment variables.
func (m *Manager) addStackitEnvVars(env map[string]string) {
	if m.config.ProjectID != "" {
		env["STACKIT_PROJECT_ID"] = m.config.ProjectID
	}

	if m.config.OrgID != "" {
		env["STACKIT_ORG_ID"] = m.config.OrgID
	}

	if m.config.Region != "" {
		env["STACKIT_REGION"] = m.config.Region
	}
}

// addAWSEnvVars adds AWS-specific environment variables.
func (m *Manager) addAWSEnvVars(env map[string]string) {
	if m.config.AccessKeyID != "" {
		env["AWS_ACCESS_KEY_ID"] = m.config.AccessKeyID
	}

	if m.config.SecretAccessKey != "" {
		env["AWS_SECRET_ACCESS_KEY"] = m.config.SecretAccessKey
	}

	if m.config.Region != "" {
		env["AWS_DEFAULT_REGION"] = m.config.Region
	}
}

func (m *Manager) expandVariables(text string) string {
	// Simple variable expansion
	text = strings.ReplaceAll(text, "${OCFP_BLOC}", m.config.Name)
	text = strings.ReplaceAll(text, "${HOME}", "$HOME") // Let shell expand
	text = strings.ReplaceAll(text, "${USER}", "$USER") // Let shell expand

	return text
}

// buildProposedEnvironment merges desired env vars into current /etc/environment content
// It removes existing lines for the specified keys and appends the desired key=value lines.
func (m *Manager) buildProposedEnvironment(current string, desired map[string]string) string {
	// Normalize current lines
	lines := []string{}
	if current != "" {
		lines = strings.Split(current, "\n")
	}

	// Track keys to remove
	remove := map[string]struct{}{}
	order := []string{}

	for k := range desired {
		if _, seen := remove[k]; !seen {
			order = append(order, k)
		}

		remove[k] = struct{}{}
	}

	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}

		equalIndex := strings.IndexByte(line, '=')
		if equalIndex <= 0 {
			kept = append(kept, line)

			continue
		}

		key := line[:equalIndex]
		if _, ok := remove[key]; ok {
			// skip existing entry; it will be replaced
			continue
		}

		kept = append(kept, line)
	}

	// Append desired lines (key=value)
	for _, k := range order {
		kept = append(kept, fmt.Sprintf("%s=%s", k, desired[k]))
	}

	return strings.Join(kept, "\n") + "\n"
}
