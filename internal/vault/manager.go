package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/output"
	"github.com/fivetwenty-io/ocfp-cli/internal/providers"
	"github.com/goccy/go-yaml"
	"go.uber.org/zap"
)

// Vault operation timing constants.
const (
	gracefulShutdownWaitSeconds   = 2 // Seconds to wait for graceful shutdown after Ctrl-C
	processTerminationWaitSeconds = 3 // Seconds to wait after SIGTERM before force kill
	pathKeyDelimiterParts         = 2 // Expected parts when splitting path:key format
	minPsAuxFields                = 2 // Minimum fields in ps aux output to extract PID
)

// Common errors.
var (
	ErrValidationFailed           = errors.New("vault validation failed")
	ErrEnvironmentUpdate          = errors.New("environment update failed")
	ErrNoGenesisRepos             = errors.New("no genesis deployment repositories found")
	ErrPortInUse                  = errors.New("port is still in use")
	ErrHomeNotSet                 = errors.New("HOME environment variable not set")
	ErrInvalidPathFormat          = errors.New("invalid path format")
	ErrZeroKeysMigrated           = errors.New("migrated 0 secret keys - refusing to proceed")
	ErrNoCurrentVaultTarget       = errors.New("no current vault target set in .saferc")
	ErrMigrationFailures          = errors.New("migration completed with failures")
	ErrChecksumMismatch           = errors.New("checksum mismatch")
	ErrVaultTargetNotFound        = errors.New("vault target not found in .saferc")
	ErrVaultTargetNoURL           = errors.New("vault target has no URL configured")
	ErrNonInteractiveConfirmation = errors.New("interactive confirmation required but terminal is non-interactive")
	// ErrReservedIPsRequiresPVE is returned when a reserved-ips populate
	// phase or migrate/status operation is attempted against a non-PVE
	// provider: the scoped writers it drives exist only on *PVEVaultProvider.
	ErrReservedIPsRequiresPVE = errors.New("reserved-ips is not supported by this provider")

	// ErrFQDNsRequiresPVE is returned when the fqdns populate phase is
	// requested for a provider other than PVE.
	ErrFQDNsRequiresPVE = errors.New("the fqdns phase is not supported by this provider")

	// ErrFQDNFilterWrongPhase is returned when --plane or --key is given to a
	// populate phase other than fqdns.
	ErrFQDNFilterWrongPhase = errors.New("--plane and --key only apply to the fqdns phase")

	// ErrFQDNBaseWrongPhase is returned when --base is given to a populate
	// phase other than fqdns.
	ErrFQDNBaseWrongPhase = errors.New("--base only applies to the fqdns phase")

	// ErrUnknownFQDNPlane is returned when --plane names a plane the fqdns
	// phase does not cover.
	ErrUnknownFQDNPlane = errors.New("unknown fqdns plane")

	// ErrUnknownFQDNKey is returned when --key names a key that no selected
	// plane's computed fqdns record holds.
	ErrUnknownFQDNKey = errors.New("unknown fqdns key")

	// ErrFQDNFilterEmptyValue is returned when --plane or --key is given but
	// holds no usable value, such as an empty string or a stray comma. It
	// would otherwise read as no filter and widen the phase to everything.
	ErrFQDNFilterEmptyValue = errors.New("empty fqdns filter value")

	// ErrFQDNKeysUncheckable is returned when --key is given for a bloc with
	// no fqdns configuration, because the valid keys derive from that block.
	ErrFQDNKeysUncheckable = errors.New("the bloc has no fqdns configuration, so --key cannot be checked")
)

// Manager provides core vault management operations
// This is the Go equivalent of OCFP::Vault::Manager from Perl.
type Manager struct {
	client    *Client
	safe      SafeInterface
	config    *config.Config
	blocName  string
	startTime time.Time
	logger    *zap.SugaredLogger
}

// TreeNode represents a node in the vault hierarchy.
type TreeNode struct {
	Name     string               // Path segment or key name
	IsKey    bool                 // true if this is a key, false if directory
	FullPath string               // Complete vault path
	Children map[string]*TreeNode // Child nodes (sorted for consistent order)
	Keys     []string             // Key names at this path (if not IsKey)
}

// Tree is the root of the hierarchy.
type Tree struct {
	Root *TreeNode
}

// NewManager creates a new vault manager instance.
//
// As with NewManagerFromEnv, a named bloc is bound to its own vault target
// rather than the global current target.
func NewManager(cfg *config.Config, blocName string) (*Manager, error) {
	newClient := func() (*Client, error) { return NewClientFromConfig(cfg) }
	if blocName != "" {
		newClient = func() (*Client, error) { return NewClientForBloc(blocName) }
	}

	client, err := newClient()
	if err != nil {
		return nil, fmt.Errorf("failed to create vault client: %w", err)
	}

	safe := NewSafe(client)

	return &Manager{
		client:    client,
		safe:      safe,
		config:    cfg,
		blocName:  blocName,
		startTime: time.Now(),
		logger:    logger.Get(),
	}, nil
}

// NewManagerFromEnv creates a manager using environment variables.
//
// When a bloc is named the client is bound to that bloc's own vault target
// rather than the `safe` global current target, so concurrent bootstraps for
// different blocs cannot write into each other's vaults.
func NewManagerFromEnv(cfg *config.Config, blocName string) (*Manager, error) {
	newClient := NewClientFromEnv
	if blocName != "" {
		newClient = func() (*Client, error) { return NewClientForBloc(blocName) }
	}

	client, err := newClient()
	if err != nil {
		return nil, fmt.Errorf("failed to create vault client: %w", err)
	}

	safe := NewSafe(client)

	return &Manager{
		client:    client,
		safe:      safe,
		config:    cfg,
		blocName:  blocName,
		startTime: time.Now(),
		logger:    logger.Get(),
	}, nil
}

// PopulateOptions holds options for the populate operation.
type PopulateOptions struct {
	Subcommand       string
	DryRun           bool
	Force            bool
	ProgressReporter ProgressReporter

	// KMSKeyARN is the AWS KMS key ARN supplied via --kms-key-arn.
	// When non-empty, the ARN is written to vault. When empty, the KMS vault path
	// is skipped so kits that require KMS surface a clear missing-path error.
	KMSKeyARN string

	// BlobstoreEndpoint is the S3-compatible endpoint URL supplied via
	// --blobstore-endpoint (PVE only). When non-empty, the endpoint is written
	// to vault so kits can resolve the blobstore URL. When empty, the blobstore
	// endpoint vault write is skipped.
	BlobstoreEndpoint string

	// BlobstoreMode selects the PVE blobstore mode: "local" (default; bucket
	// creation skipped) or "external" (S3-compatible endpoint). Empty falls
	// back to "local" downstream.
	BlobstoreMode string

	// BlobstoreRegion is the S3 region for external mode. Empty falls back to
	// "us-east-1" downstream.
	BlobstoreRegion string

	// BlobstoreAccessKey and BlobstoreSecretKey carry the S3 credentials when
	// external mode is requested. Written to a dedicated vault path so the
	// blobstore config path stays secret-free.
	BlobstoreAccessKey string
	BlobstoreSecretKey string // #nosec -- field name is descriptive

	// ForceReallocate applies the derived reserved IPs over the addresses
	// vault already records, instead of keeping the recorded ones and
	// reporting the divergence. Moving a reserved address means recreating
	// the VM that holds it, so this is never the default.
	ForceReallocate bool

	// FQDNPlanes and FQDNKeys narrow the fqdns phase (--plane and --key).
	// Empty means every plane and every key. They are an error with any
	// other phase.
	FQDNPlanes []string
	FQDNKeys   []string
}

// fqdnFilter returns the fqdns phase filter these options carry.
func (o *PopulateOptions) fqdnFilter() FQDNFilter {
	return FQDNFilter{Planes: o.FQDNPlanes, Keys: o.FQDNKeys}
}

// ProgressReporter defines the interface for progress reporting during vault operations.
type ProgressReporter interface {
	ReportPhaseStart(phase string, index, total int)
	ReportPhaseComplete(phase string, duration time.Duration)
	ReportSubtaskProgress(phase string, current, total int, label string)
	ReportError(phase string, err error, attempt, maxAttempts, number, total int)
	ReportFinalSummary(success bool, duration time.Duration, phases int, errors int)
}

// Populate performs vault populate operation
// This is the Go equivalent of the populate method in OCFP::Vault::Manager.
func (m *Manager) Populate(opts *PopulateOptions) error {
	m.logger.Infow("Starting vault populate", "provider", m.config.Provider)

	// A bad filter is a usage error, so it fails before vault is touched.
	err := opts.fqdnFilter().ValidateScope(opts.Subcommand)
	if err != nil {
		return err
	}

	// Validate vault connection (dry-run needs it too: the plan is computed
	// from reads of the live vault).
	err = m.client.ValidateConnection()
	if err != nil {
		return fmt.Errorf("vault connection validation failed: %w", err)
	}

	if opts.DryRun {
		return m.populateDryRun(opts, m.safe, m.client.GetClient().Address(), os.Stdout)
	}

	return m.populate(opts)
}

// populate dispatches to the phase-specific writer for opts.Subcommand. Kept
// separate from the public Populate wrapper so the dispatch itself needs no
// live vault connection — Populate has already validated one by the time
// this runs.
func (m *Manager) populate(opts *PopulateOptions) error {
	err := opts.fqdnFilter().ValidateScope(opts.Subcommand)
	if err != nil {
		return err
	}

	switch opts.Subcommand {
	case PhasePublicIPs:
		return m.populatePublicIPs(opts.ProgressReporter)
	case PhaseReservedIPs:
		return m.populateReservedIPsPhase(opts.ProgressReporter, opts, os.Stdout)
	case PhaseFQDNs:
		return m.populateFQDNsPhase(opts, os.Stdout)
	case "":
		// Full configuration populate (provider reports all phases)
		return m.populateFullConfiguration(opts.ProgressReporter, opts.KMSKeyARN, opts, os.Stdout)
	default:
		return ErrUnknownSubcommand(opts.Subcommand)
	}
}

// MigrateOptions holds options for the migrate operation.
type MigrateOptions struct {
	DryRun     bool
	Force      bool
	OutputMode output.Mode
}

// Migrate performs vault migration from inception to production
// This is the Go equivalent of the migrate method in OCFP::Vault::Manager.
func (m *Manager) Migrate(opts *MigrateOptions) error {
	inceptionName := m.getInceptionVaultName()

	// Get production vault name from .saferc current target
	productionName, err := m.getProductionVaultName()
	if err != nil {
		return fmt.Errorf("failed to determine production vault: %w", err)
	}

	m.logger.Infow("Starting vault migration", "from", inceptionName, "to", productionName)

	// Step 1: Validate targets
	err = m.migrateStepValidateTargets(opts.DryRun, inceptionName, productionName)
	if err != nil {
		return err
	}

	// Step 2: Create snapshot of inception vault for safety
	snapshotPath, err := m.migrateStepSnapshot(opts.DryRun, inceptionName)
	if err != nil {
		return err
	}

	// Step 3: Streaming migration with inline validation
	migratedCount, err := m.migrateStepStreamingMigration(opts.DryRun, inceptionName, productionName, snapshotPath, opts.OutputMode)
	if err != nil {
		return err
	}

	// The mgmt vault owns the bloc's secrets from here on, so the record is
	// written before decommission stops the inception vault.
	err = m.migrateStepRecordMigrated(opts.DryRun)
	if err != nil {
		return err
	}

	// Step 4: Confirmation prompt and decommission
	canceled, err := m.migrateStepDecommission(opts.DryRun, opts.Force, inceptionName, migratedCount, snapshotPath)
	if err != nil {
		return err
	}

	if canceled {
		return nil
	}

	// Step 5: Update environment secrets-providers
	err = m.migrateStepUpdateSecrets(opts.DryRun)
	if err != nil {
		return err
	}

	duration := time.Since(m.startTime)
	m.logger.Infow("Vault migration completed successfully", "duration", duration)

	if snapshotPath != "" {
		m.logger.Infow("Snapshot can be safely deleted", "path", snapshotPath)
	}

	return nil
}

// RecordOnly records that the bloc's secrets live in its mgmt vault
// without copying anything, once every key of the inception vault is in
// the mgmt vault with the same value. It reads both vaults through the
// bloc's safe targets, writes to neither, and refuses on any difference,
// naming the keys and never a value. A dry run compares and records
// nothing.
func (m *Manager) RecordOnly(ctx context.Context, dryRun bool) error {
	if m.blocName == "" {
		return ErrRecordNeedsBloc
	}

	inceptionName := m.getInceptionVaultName()

	productionName, err := m.getProductionVaultName()
	if err != nil {
		return fmt.Errorf("failed to determine production vault: %w", err)
	}

	err = m.validateTargets(inceptionName, productionName)
	if err != nil {
		return fmt.Errorf("target validation failed: %w", err)
	}

	inceptionClient, err := m.createClientForTarget(inceptionName)
	if err != nil {
		return fmt.Errorf("failed to create inception client: %w", err)
	}

	defer func() { _ = inceptionClient.Close() }()

	productionClient, err := m.createClientForTarget(productionName)
	if err != nil {
		return fmt.Errorf("failed to create production client: %w", err)
	}

	defer func() { _ = productionClient.Close() }()

	r, err := RecordOnly(ctx, NewSafe(inceptionClient), NewSafe(productionClient), m.blocName, dryRun, RecordBlocVaultMigrated)
	if err != nil {
		return err
	}

	if dryRun {
		m.logger.Infow("[DRY RUN] Every key matches, so the migration would be recorded", "matched", r.Matched)

		return nil
	}

	m.logger.Infow("✓ Every key matches, and the mgmt vault now owns the bloc's secrets", "bloc", m.blocName, "matched", r.Matched)

	return nil
}

// Close cleans up the manager.
func (m *Manager) Close() error {
	if m.client != nil {
		return m.client.Close()
	}

	return nil
}

// GetSafe returns the safe wrapper for direct operations.
//
//nolint:ireturn // returning SafeInterface is intentional; callers already consume it polymorphically
func (m *Manager) GetSafe() SafeInterface {
	return m.safe
}

// GetClient returns the vault client for advanced operations.
func (m *Manager) GetClient() *Client {
	return m.client
}

// migrateStepValidateTargets validates inception and production vault targets.
// In dry-run mode, it logs what would happen instead.
func (m *Manager) migrateStepValidateTargets(dryRun bool, inceptionName, productionName string) error {
	if dryRun {
		m.logger.Infow("[DRY RUN] Would validate vault targets", "inception", inceptionName, "production", productionName)

		return nil
	}

	err := m.validateTargets(inceptionName, productionName)
	if err != nil {
		return fmt.Errorf("target validation failed: %w", err)
	}

	return nil
}

// migrateStepSnapshot creates a safety snapshot of the inception vault.
// In dry-run mode, it logs what would happen and returns an empty path.
func (m *Manager) migrateStepSnapshot(dryRun bool, inceptionName string) (string, error) {
	if dryRun {
		m.logger.Info("[DRY RUN] Would create snapshot of inception vault")

		return "", nil
	}

	m.logger.Info("Creating safety snapshot of inception vault...")

	snapshotPath, err := m.snapshotInceptionVault(inceptionName)
	if err != nil {
		return "", fmt.Errorf("snapshot creation failed: %w", err)
	}

	m.logger.Infow("✓ Snapshot created successfully", "path", snapshotPath)

	return snapshotPath, nil
}

// migrateStepStreamingMigration performs the streaming key-by-key migration.
// In dry-run mode, it validates inception vault accessibility without writing to production.
func (m *Manager) migrateStepStreamingMigration(
	dryRun bool, inceptionName, productionName, snapshotPath string, outputMode output.Mode,
) (int, error) {
	if dryRun {
		m.logger.Info("[DRY RUN] Would perform streaming migration with validation")
		// For dry-run, still do the walk but don't write to production
		// This validates inception vault is accessible and shows what would happen
		count, err := m.streamingMigrateWithValidation(inceptionName, inceptionName, outputMode)
		if err != nil {
			return 0, fmt.Errorf("dry-run validation failed: %w", err)
		}

		m.logger.Infow("[DRY RUN] Would migrate %d keys", "count", count)

		return count, nil
	}

	m.logger.Info("\nStarting streaming key-by-key migration...")

	count, err := m.streamingMigrateWithValidation(inceptionName, productionName, outputMode)
	if err != nil {
		return 0, fmt.Errorf("migration failed: %w (snapshot available at: %s)", err, snapshotPath)
	}
	// CRITICAL: Ensure we actually migrated something
	if count == 0 {
		return 0, fmt.Errorf("CRITICAL: %w (snapshot saved at: %s)", ErrZeroKeysMigrated, snapshotPath)
	}

	m.logger.Infow("✓ All secret keys migrated successfully", "migrated", count)

	return count, nil
}

// migrateStepDecommission handles the confirmation prompt and inception vault decommission.
// Returns (canceled, error). canceled is true if the user declined decommission.
// In dry-run mode, it logs what would happen and returns (false, nil).
func (m *Manager) migrateStepDecommission(
	dryRun, force bool, inceptionName string, migratedCount int, snapshotPath string,
) (bool, error) {
	if dryRun {
		m.logger.Info("[DRY RUN] Would prompt for confirmation to decommission inception vault")

		return false, nil
	}

	if !force {
		canceled, err := m.promptDecommissionConfirmation(migratedCount, snapshotPath)
		if err != nil {
			return false, err
		}

		if canceled {
			return true, nil
		}
	}

	// ONLY NOW is it safe to decommission
	err := m.decommissionInception(inceptionName)
	if err != nil {
		return false, fmt.Errorf("decommission failed: %w", err)
	}

	m.logger.Infow("✓ Inception vault decommissioned", "vault", inceptionName)

	return false, nil
}

// migrateStepRecordMigrated records that the bloc's secrets now live in its
// mgmt vault. A dry run moves nothing and records nothing, and a manager with
// no bloc migrated into the operator's current target, which belongs to no
// bloc.
func (m *Manager) migrateStepRecordMigrated(dryRun bool) error {
	if dryRun {
		m.logger.Info("[DRY RUN] Would record that the mgmt vault owns the bloc's secrets")

		return nil
	}

	if m.blocName == "" {
		return nil
	}

	err := RecordBlocVaultMigrated(m.blocName)
	if err != nil {
		return fmt.Errorf("the secrets were migrated, but %w", err)
	}

	m.logger.Infow("✓ Recorded that the mgmt vault owns the bloc's secrets", "bloc", m.blocName)

	return nil
}

// promptDecommissionConfirmation prompts the user to confirm decommission.
// Returns (canceled, error). canceled is true if the user declined.
func (m *Manager) promptDecommissionConfirmation(migratedCount int, snapshotPath string) (bool, error) {
	m.logger.Warn("\n⚠️  CRITICAL OPERATION: About to decommission inception vault")
	m.logger.Infow("Migration Summary",
		"migrated", migratedCount,
		"snapshot", snapshotPath)

	confirmed, err := m.confirmDecommission()
	if err != nil {
		return false, fmt.Errorf("confirmation failed: %w", err)
	}

	if !confirmed {
		m.logger.Info("Decommission canceled by user - inception vault preserved")
		m.logger.Infow("Migration completed but inception vault NOT decommissioned", "snapshot", snapshotPath)

		return true, nil
	}

	return false, nil
}

// migrateStepUpdateSecrets updates environment secrets-providers after migration.
// In dry-run mode, it logs what would happen instead.
func (m *Manager) migrateStepUpdateSecrets(dryRun bool) error {
	if dryRun {
		m.logger.Info("[DRY RUN] Would update environment secrets-providers")

		return nil
	}

	err := m.updateEnvironmentSecrets()
	if err != nil {
		return fmt.Errorf("environment update failed: %w", err)
	}

	return nil
}

// getInceptionVaultName returns the inception vault name for this bloc.
//
// When a bloc is named the bloc-scoped target is the only correct answer: the
// bare "inception" target is shared by every bloc on the workstation, so
// falling back to it would let one bloc's migration read a sibling's secrets.
// Only a manager with no bloc uses the bare name.
func (m *Manager) getInceptionVaultName() string {
	if m.blocName != "" {
		return m.blocName + InceptionTargetSuffix
	}

	return "inception"
}

// getProductionVaultName returns the vault that migration writes into.
//
// For a named bloc this is always that bloc's own mgmt vault. The previous
// behavior — read the .saferc current target — made the migration
// destination depend on whichever bloc most recently ran `safe target`, so a
// concurrent bootstrap could redirect one bloc's secrets into another bloc's
// production vault. Only a manager with no bloc consults the global pointer.
func (m *Manager) getProductionVaultName() (string, error) {
	if m.blocName != "" {
		return m.blocName + MgmtTargetSuffix, nil
	}

	// Read current target from .saferc
	homeDir := os.Getenv("HOME")
	if homeDir == "" {
		return "", ErrHomeNotSet
	}

	saferc := filepath.Join(homeDir, ".saferc")

	data, err := os.ReadFile(saferc) // #nosec G304,G703 -- path is from trusted HOME env
	if err != nil {
		return "", fmt.Errorf("failed to read .saferc: %w", err)
	}

	// Parse .saferc YAML
	var config struct {
		Current string `yaml:"current"`
	}

	err = yaml.Unmarshal(data, &config)
	if err != nil {
		return "", fmt.Errorf("failed to parse .saferc: %w", err)
	}

	if config.Current == "" {
		// Fall back to bloc-mgmt if no current target set
		if m.blocName != "" {
			return m.blocName + "-mgmt", nil
		}

		return "", ErrNoCurrentVaultTarget
	}

	return config.Current, nil
}

// populateFullConfiguration performs full vault configuration.
// kmsKeyARN is threaded from PopulateOptions and applied to AWS providers.
// PVE blobstore fields are threaded via *PopulateOptions so all five
// blobstore-related flags reach the PVEVaultProvider.
func (m *Manager) populateFullConfiguration(
	reporter ProgressReporter, kmsKeyARN string, opts *PopulateOptions, w io.Writer,
) error {
	m.logger.Infow("Populating full vault configuration", "provider", m.config.Provider)

	// Reserved IPs are derived from a compile-time offset table, but for an
	// already-provisioned bloc vault records where those services actually
	// live. The guard keeps the recorded addresses and reports the
	// divergence rather than moving anything (see reserved_ip_guard.go).
	// The stamped scheme comes from the bloc's own resolved layout, so a
	// compact-strategy bloc is stamped "3-compact" rather than wide's "2".
	layout, err := m.config.ResolveReservedIPLayout()
	if err != nil {
		return fmt.Errorf("resolve reserved-ip layout: %w", err)
	}

	guard := newReservedIPGuardWithScheme(m.safe, opts.ForceReallocate, layout.SchemeVersion(), m.logger)

	provider, err := m.createVaultProviderWith(guard)
	if err != nil {
		return fmt.Errorf("failed to create vault provider: %w", err)
	}

	applyPopulateProviderOptions(provider, kmsKeyARN, opts)

	// Perform full configuration (provider reports all phases)
	err = provider.Configure(reporter)
	if err != nil {
		return fmt.Errorf("provider configuration failed: %w", err)
	}

	WriteReservedIPReport(w, guard.Report())

	m.logger.Info("Full vault configuration completed")

	return nil
}

// populateReservedIPsPhase writes only the reserved-ips vault paths across
// both mgmt and ocf, leaving the rest of the configuration tree untouched.
// Reserved IPs stay under the same guard a full populate uses: the address
// vault already records wins unless opts.ForceReallocate is set, because
// moving one recreates the VM that holds it.
//
// PVE-only, via the same *PVEVaultProvider type assertion used at the other
// reserved-IP write sites in this file: the tiered/role-keyed writers this
// phase drives exist only on the PVE provider.
func (m *Manager) populateReservedIPsPhase(reporter ProgressReporter, opts *PopulateOptions, w io.Writer) error {
	m.logger.Infow("Populating reserved IPs to vault", "provider", m.config.Provider)

	layout, err := m.config.ResolveReservedIPLayout()
	if err != nil {
		return fmt.Errorf("resolve reserved-ip layout: %w", err)
	}

	guard := newReservedIPGuardWithScheme(m.safe, opts.ForceReallocate, layout.SchemeVersion(), m.logger)

	provider, err := m.createVaultProviderWith(guard)
	if err != nil {
		return fmt.Errorf("failed to create vault provider: %w", err)
	}

	pveProvider, ok := provider.(reservedIPProvider)
	if !ok {
		return fmt.Errorf("%w: got %q", ErrReservedIPsRequiresPVE, m.config.Provider)
	}

	err = pveProvider.ConfigureReservedIPs(reporter, 1, 1)
	if err != nil {
		return fmt.Errorf("reserved IPs configuration failed: %w", err)
	}

	WriteReservedIPReport(w, guard.Report())

	m.logger.Info("Reserved IPs population completed")

	return nil
}

// applyPopulateProviderOptions threads populate CLI flags into the provider.
func applyPopulateProviderOptions(provider providers.VaultProvider, kmsKeyARN string, opts *PopulateOptions) {
	// For AWS providers, apply the KMS key ARN from the CLI flag before configuring.
	if awsProvider, ok := provider.(*AWSVaultProvider); ok {
		awsProvider.KMSKeyARN = kmsKeyARN
		awsProvider.blobstoreOptions = opts
	}

	if gcpProvider, ok := provider.(*GCPVaultProvider); ok {
		gcpProvider.blobstoreOptions = opts
	}

	// For PVE providers, propagate every blobstore flag in one shot so
	// external-mode bootstraps reach the S3 client with full credentials.
	if pveProvider, ok := provider.(*PVEVaultProvider); ok {
		pveProvider.BlobstoreEndpoint = opts.BlobstoreEndpoint
		pveProvider.BlobstoreMode = opts.BlobstoreMode
		pveProvider.BlobstoreRegion = opts.BlobstoreRegion
		pveProvider.BlobstoreAccessKey = opts.BlobstoreAccessKey
		pveProvider.BlobstoreSecretKey = opts.BlobstoreSecretKey
	}
}

// populateDryRun runs the provider's populate flow against a recording safe:
// reads hit the live vault, writes are captured, and the resulting plan —
// target vault plus path/key names, never values — is printed to w. PVE
// bucket creation is stubbed out so a dry-run cannot touch the blobstore
// either.
func (m *Manager) populateDryRun(opts *PopulateOptions, base SafeInterface, target string, w io.Writer) error {
	err := opts.fqdnFilter().ValidateScope(opts.Subcommand)
	if err != nil {
		return err
	}

	recorder := newRecordingSafe(base)

	// Guard above the recorder, so the plan shows what would actually be
	// written rather than the raw derivation — a dry-run that listed
	// reserved IPs the real run would withhold would be misleading. Stamped
	// with the bloc's own resolved layout scheme, matching the real run.
	layout, err := m.config.ResolveReservedIPLayout()
	if err != nil {
		return fmt.Errorf("resolve reserved-ip layout: %w", err)
	}

	guard := newReservedIPGuardWithScheme(recorder, opts.ForceReallocate, layout.SchemeVersion(), m.logger)

	provider, err := m.createVaultProviderWith(guard)
	if err != nil {
		return fmt.Errorf("failed to create vault provider: %w", err)
	}

	applyPopulateProviderOptions(provider, opts.KMSKeyARN, opts)

	if pveProvider, ok := provider.(*PVEVaultProvider); ok {
		pveProvider.bucketEnsurer = noopBucketEnsurer{}
	}

	switch opts.Subcommand {
	case PhaseFQDNs:
		// The fqdns phase prints its own per-key plan (FQDNs are not
		// secrets, so values are shown) instead of the path/key plan.
		return m.populateFQDNsDryRun(provider, opts.Force, opts.fqdnFilter(), target, w)
	case PhasePublicIPs:
		err = provider.ConfigurePublicIPs(opts.ProgressReporter, 1, 1)
	case PhaseReservedIPs:
		pveProvider, ok := provider.(reservedIPProvider)
		if !ok {
			return fmt.Errorf("%w: got %q", ErrReservedIPsRequiresPVE, m.config.Provider)
		}

		err = pveProvider.ConfigureReservedIPs(opts.ProgressReporter, 1, 1)
	case "":
		err = provider.Configure(opts.ProgressReporter)
	default:
		return ErrUnknownSubcommand(opts.Subcommand)
	}

	if err != nil {
		return fmt.Errorf("dry-run provider configuration failed: %w", err)
	}

	writePopulatePlan(w, target, recorder.Plan())
	WriteReservedIPReport(w, guard.Report())

	return nil
}

// ReservedIPOptions holds options for the reserved-ips operations.
type ReservedIPOptions struct {
	// Apply moves the recorded addresses onto the derived ones. When false
	// the derivation runs against a recording safe and nothing is written,
	// so the divergence can be reviewed before any VM is recreated.
	Apply bool

	ProgressReporter ProgressReporter
}

// ReservedIPs runs the provider's derivation against the addresses vault
// already records and returns the divergence.
//
// Reallocation lives here rather than in populate because moving a reserved
// address recreates the VM holding it: a director, a jumpbox, or a haproxy
// changing address is a deliberate migration, never a side effect of
// refreshing configuration. With Apply set this is populate's write path
// with the guard opened — the same derivation, applied on purpose.
func (m *Manager) ReservedIPs(opts *ReservedIPOptions) (ReservedIPReport, error) {
	empty := ReservedIPReport{Drifts: nil, Schemes: nil, Obsoletes: nil}

	err := m.client.ValidateConnection()
	if err != nil {
		return empty, fmt.Errorf("vault connection validation failed: %w", err)
	}

	return m.reservedIPs(opts)
}

// reservedIPs is ReservedIPs' body, split out so its write-scoping can run
// without the live-connection precondition ReservedIPs already checked —
// letting it run in tests against a fake safe.
func (m *Manager) reservedIPs(opts *ReservedIPOptions) (ReservedIPReport, error) {
	empty := ReservedIPReport{Drifts: nil, Schemes: nil, Obsoletes: nil}

	base := m.safe
	if !opts.Apply {
		base = newRecordingSafe(m.safe)
	}

	layout, err := m.config.ResolveReservedIPLayout()
	if err != nil {
		return empty, fmt.Errorf("resolve reserved-ip layout: %w", err)
	}

	guard := newReservedIPGuardWithScheme(base, opts.Apply, layout.SchemeVersion(), m.logger)

	provider, err := m.createVaultProviderWith(guard)
	if err != nil {
		return empty, fmt.Errorf("failed to create vault provider: %w", err)
	}

	// PVE-only: the tiered/role-keyed reserved-ips writers driven below exist
	// only on *PVEVaultProvider, so any other provider is a clear error
	// rather than a silent no-op or (as Configure would have been) a
	// full-tree write of every other path this operation must leave alone.
	pveProvider, ok := provider.(reservedIPProvider)
	if !ok {
		return empty, fmt.Errorf("%w: got %q", ErrReservedIPsRequiresPVE, m.config.Provider)
	}

	// A status pass must not reach the blobstore any more than a dry-run does.
	if pve, ok := provider.(*PVEVaultProvider); ok && !opts.Apply {
		pve.bucketEnsurer = noopBucketEnsurer{}
	}

	err = pveProvider.ConfigureReservedIPs(opts.ProgressReporter, 1, 1)
	if err != nil {
		return empty, fmt.Errorf("provider configuration failed: %w", err)
	}

	return guard.Report(), nil
}

// populatePublicIPs populates public IP information to vault.
func (m *Manager) populatePublicIPs(reporter ProgressReporter) error {
	m.logger.Infow("Populating public IPs to vault", "provider", m.config.Provider)

	// Create provider-specific vault implementation
	provider, err := m.createVaultProvider()
	if err != nil {
		return fmt.Errorf("failed to create vault provider: %w", err)
	}

	// Configure public IPs (provider reports phase progress)
	err = provider.ConfigurePublicIPs(reporter, 1, 1)
	if err != nil {
		return fmt.Errorf("public IPs configuration failed: %w", err)
	}

	m.logger.Info("Public IPs population completed")

	return nil
}

// validateTargets validates that both inception and production vault instances are accessible.
// This checks TWO DIFFERENT VAULT INSTANCES can be reached.
func (m *Manager) validateTargets(inceptionName, productionName string) error {
	m.logger.Infow("Validating vault targets", "inception", inceptionName, "production", productionName)

	// Validate inception vault target
	m.logger.Infow("Checking inception vault target", "target", inceptionName)

	inceptionClient, err := m.createClientForTarget(inceptionName)
	if err != nil {
		return fmt.Errorf("failed to connect to inception vault: %w", err)
	}

	defer func() { _ = inceptionClient.Close() }()

	err = inceptionClient.ValidateConnection()
	if err != nil {
		return fmt.Errorf("inception vault validation failed: %w", err)
	}

	m.logger.Infow("✓ Inception vault accessible", "target", inceptionName)

	// Validate production vault target
	m.logger.Infow("Checking production vault target", "target", productionName)

	productionClient, err := m.createClientForTarget(productionName)
	if err != nil {
		return fmt.Errorf("failed to connect to production vault: %w", err)
	}

	defer func() { _ = productionClient.Close() }()

	err = productionClient.ValidateConnection()
	if err != nil {
		return fmt.Errorf("production vault validation failed: %w", err)
	}

	m.logger.Infow("✓ Production vault accessible", "target", productionName)

	m.logger.Info("All vault targets validated successfully")

	return nil
}

// streamingMigrateWithValidation performs key-by-key migration with inline validation.
// This replaces the previous batch export → import → validate approach.
//
// For each key in inception vault:
//  1. Export from inception
//  2. Calculate inception checksum
//  3. Import to production
//  4. Read back and verify
//  5. Display result in tree format
//
// Returns count of successfully migrated keys.
//
//nolint:funlen // streaming migration with client setup, tree walking, and summary
func (m *Manager) streamingMigrateWithValidation(
	inceptionName, productionName string,
	mode output.Mode,
) (int, error) {
	// Create clients for both vault instances
	inceptionClient, err := m.createClientForTarget(inceptionName)
	if err != nil {
		return 0, fmt.Errorf("failed to create inception client: %w", err)
	}

	defer func() { _ = inceptionClient.Close() }()

	productionClient, err := m.createClientForTarget(productionName)
	if err != nil {
		return 0, fmt.Errorf("failed to create production client: %w", err)
	}

	defer func() { _ = productionClient.Close() }()

	// Create Safe wrappers for each vault instance
	inceptionSafe := NewSafe(inceptionClient)
	productionSafe := NewSafe(productionClient)

	// Handle structured output modes (JSON/YAML)
	// These need to collect all data first for proper formatting
	if mode == output.ModeJSON || mode == output.ModeYAML {
		return m.streamingMigrateStructured(inceptionSafe, productionSafe, mode)
	}

	// Initialize tree renderer for interactive/concise modes
	renderer := NewTreeRenderer(mode)
	migratedCount := 0

	m.logger.Info("\nMigrating secrets with real-time validation...")

	_, _ = fmt.Fprintln(os.Stdout)
	_, _ = fmt.Fprintln(os.Stdout, "secret/")

	// Walk tree and migrate key-by-key
	visited := make(map[string]bool)

	err = m.walkAndStreamMigrate(
		inceptionSafe,
		productionSafe,
		"secret/",
		"",
		renderer,
		&migratedCount,
		visited,
	)
	if err != nil {
		return migratedCount, fmt.Errorf("migration walk failed: %w", err)
	}

	// Check for validation failures
	hasFailures := len(renderer.failures) > 0

	// Display failure summary if any
	if hasFailures {
		_, _ = fmt.Fprintln(os.Stdout)

		err := renderer.RenderFailureSummary()
		if err != nil {
			return migratedCount, err
		}
	}

	// Print final summary
	totalAttempted := migratedCount + len(renderer.failures)
	_, _ = fmt.Fprintf(os.Stdout, "\nSummary: %d/%d keys migrated successfully\n",
		migratedCount, totalAttempted)

	// Return error if any failures occurred
	if hasFailures {
		return migratedCount, fmt.Errorf("%w: %d failure(s)", ErrMigrationFailures, len(renderer.failures))
	}

	return migratedCount, nil
}

// streamingMigrateStructured handles JSON/YAML output modes.
// These require collecting all data first for proper structure.
func (m *Manager) streamingMigrateStructured(
	inceptionSafe, productionSafe *Safe,
	mode output.Mode,
) (int, error) {
	// For structured output, we still need to collect paths first
	// to build proper JSON/YAML structure
	pathsWithKeys, err := m.getVaultPathsWithKeysFromSafe(inceptionSafe, "secret/")
	if err != nil {
		return 0, fmt.Errorf("failed to get vault paths: %w", err)
	}

	if len(pathsWithKeys) == 0 {
		m.logger.Warn("⚠️  WARNING: No secret paths found in inception vault")

		return 0, nil
	}

	// Build tree for structured output
	tree, err := m.buildTree(pathsWithKeys)
	if err != nil {
		return 0, fmt.Errorf("failed to build vault tree: %w", err)
	}

	// Migrate each key while building validation tree
	migratedCount := 0

	for _, pathWithKey := range pathsWithKeys {
		_, _, err := m.migrateAndValidateSingleKey(
			inceptionSafe,
			productionSafe,
			"secret/",
			pathWithKey,
		)
		if err == nil {
			migratedCount++
		}
		// Continue on error for structured output as well
	}

	// Use existing structured output validation for display
	// Note: This validates again, but ensures consistent output format
	return m.validateWithStructuredOutput(tree, inceptionSafe, productionSafe, mode)
}

// validateSinglePath validates one path:key combination by reading from both vaults.
// This is used by structured output validation (not migration).
func (m *Manager) validateSinglePath(
	inceptionSafe, productionSafe *Safe,
	basePath, pathWithKey string,
) (string, string, error) {
	// Calculate inception checksum
	inceptionHash, err := m.calculatePathChecksumFromSafe(inceptionSafe, basePath, pathWithKey)
	if err != nil {
		return "", "", fmt.Errorf("inception checksum failed: %w", err)
	}

	// Calculate production checksum
	productionHash, err := m.calculatePathChecksumFromSafe(productionSafe, basePath, pathWithKey)
	if err != nil {
		return inceptionHash, "", fmt.Errorf("production checksum failed: %w", err)
	}

	// Compare
	if inceptionHash != productionHash {
		return inceptionHash, productionHash, ErrChecksumMismatch
	}

	return inceptionHash, productionHash, nil
}

// decommissionInception safely removes the inception vault.
// This matches the Perl implementation in OCFP::Vault::Manager::decommission_inception.
//
//nolint:unparam // error return is for future error handling, maintains consistent interface
func (m *Manager) decommissionInception(inceptionName string) error {
	m.logger.Infow("Decommissioning inception vault", "vault", inceptionName)

	// Step 1: Find and kill tmux sessions (matching Perl Manager.pm:423-459)
	err := m.killInceptionTmuxSessions(inceptionName)
	if err != nil {
		m.logger.Warnw("Failed to kill tmux sessions", "error", err)
		// Continue anyway - this is a cleanup operation
	}

	// Step 2: Kill safe local processes on this bloc's inception port (matching
	// Perl Manager.pm:465-489). The port is resolved per bloc so decommission
	// never reaches into a sibling bloc's inception vault when several blocs
	// are being bootstrapped on one workstation.
	inceptionVaultPort := config.InceptionVaultPort(m.blocName)

	err = m.killSafeProcesses(inceptionVaultPort)
	if err != nil {
		m.logger.Warnw("Failed to kill safe processes", "error", err)
		// Continue anyway
	}

	// Step 3: Verify port is freed (matching Perl Manager.pm:492-500)
	err = m.verifyPortFreed(inceptionVaultPort)
	if err != nil {
		m.logger.Warnw("Port verification warning", "error", err)
		// This is just a warning, continue
	}

	// Step 4: Delete vault secrets paths
	inceptionPath := "secret/" + inceptionName

	// List all paths under inception
	paths, err := m.safe.List(inceptionPath)
	if err != nil {
		m.logger.Warnw("Failed to list inception paths", "error", err)
		// Continue with file cleanup even if vault paths cannot be listed
	} else {
		// Delete each path
		for _, path := range paths {
			fullPath := fmt.Sprintf("%s/%s", inceptionPath, strings.TrimSuffix(path, "/"))

			err := m.safe.Delete(fullPath, "")
			if err != nil {
				m.logger.Warnw("Failed to delete path", "path", fullPath, "error", err)
			} else {
				m.logger.Debugw("Deleted path", "path", fullPath)
			}
		}

		// Delete the root inception path
		err = m.safe.Delete(inceptionPath, "")
		if err != nil {
			m.logger.Warnw("Failed to delete inception root", "path", inceptionPath, "error", err)
		}
	}

	// Step 5: File cleanup (matching Perl Manager.pm:502-524)
	err = m.cleanupVaultFiles(inceptionName)
	if err != nil {
		m.logger.Warnw("File cleanup had errors", "error", err)
		// Continue - partial cleanup is better than none
	}

	m.logger.Infow("Inception vault decommissioned", "vault", inceptionName)

	return nil
}

// updateEnvironmentSecrets points every genesis deployment repository at the
// bloc's production vault.
//
// It runs after the inception vault is decommissioned, so it must not depend
// on any live vault. `genesis secrets-provider <alias>` only rewrites the
// repo's .genesis/config, which is why each repo is found on the filesystem
// rather than through `genesis envs`: that command needs the repo's current
// provider, skips every repo whose vault is gone, and still exits 0.
func (m *Manager) updateEnvironmentSecrets() error {
	m.logger.Info("Updating environment secrets-providers")

	vaultName := m.blocName + "-mgmt"

	searchDir, repos, err := findGenesisRepos()
	if err != nil {
		return err
	}

	if len(repos) == 0 {
		m.logger.Errorw("No genesis deployment repositories found", "dir", searchDir)
		m.logger.Warnf("Run `genesis secrets-provider %s` inside each deployment repository", vaultName)

		return fmt.Errorf("%w in %s", ErrNoGenesisRepos, searchDir)
	}

	m.logger.Infow("Found genesis deployment repositories", "dir", searchDir, "count", len(repos))

	var failed []string

	for _, repo := range repos {
		err := m.setRepoSecretsProvider(repo, vaultName)
		if err != nil {
			failed = append(failed, repo)
		}
	}

	if len(failed) > 0 {
		m.logger.Warn("Update these repositories manually:")

		for _, repo := range failed {
			m.logger.Warnf("  cd %s && genesis secrets-provider %s", repo, vaultName)
		}

		return fmt.Errorf("%w: failed to update %d of %d repositories",
			ErrEnvironmentUpdate, len(failed), len(repos))
	}

	m.logger.Infow("Environment secrets-providers updated successfully", "count", len(repos))

	return nil
}

// setRepoSecretsProvider runs `genesis secrets-provider` inside one
// deployment repository, logging the outcome and genesis's output on failure.
func (m *Manager) setRepoSecretsProvider(repo, vaultName string) error {
	m.logger.Infow("Running Genesis command",
		"dir", repo, "command", "genesis secrets-provider "+vaultName)

	ctx := context.Background()
	// #nosec G204 - vaultName is constructed from validated internal state
	cmd := exec.CommandContext(ctx, "genesis", "secrets-provider", vaultName)
	cmd.Dir = repo

	output, err := cmd.CombinedOutput()
	if err != nil {
		m.logger.Errorw("✗ Failed to update", "repo", repo, "error", err, "output", string(output))

		return fmt.Errorf("genesis secrets-provider in %s: %w", repo, err)
	}

	m.logger.Infow("✓ Successfully updated", "repo", repo)

	return nil
}

// findGenesisRepos returns the directory it searched and the genesis
// deployment repositories found there, sorted by name. The search starts at
// genesisWorkDir, or the current directory when that is unset. A directory
// holding .genesis/config is itself the only repository; otherwise each
// immediate subdirectory holding one is a repository.
func findGenesisRepos() (string, []string, error) {
	dir := genesisWorkDir()
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", nil, fmt.Errorf("failed to determine current directory: %w", err)
		}

		dir = cwd
	}

	if isGenesisRepo(dir) {
		return dir, []string{dir}, nil
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return dir, nil, fmt.Errorf("failed to read deployments directory %s: %w", dir, err)
	}

	var repos []string

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		repo := filepath.Join(dir, entry.Name())
		if isGenesisRepo(repo) {
			repos = append(repos, repo)
		}
	}

	sort.Strings(repos)

	return dir, repos, nil
}

// isGenesisRepo reports whether dir holds a regular .genesis/config file.
func isGenesisRepo(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".genesis", "config"))

	return err == nil && info.Mode().IsRegular()
}

// genesisWorkDir returns the directory that holds the genesis deployment
// repositories. Prefer an explicit DEPLOYMENTS_DIR, then the standard
// ~/ocfp/deployments layout; return "" (use the caller cwd) when neither
// exists so an operator running from inside a differently-located
// repository keeps working.
func genesisWorkDir() string {
	if dir := os.Getenv("DEPLOYMENTS_DIR"); dir != "" {
		return dir
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	dir := filepath.Join(home, "ocfp", "deployments")
	if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
		return dir
	}

	return ""
}

// createVaultProvider creates a provider-specific vault implementation.
//
//nolint:ireturn // returning VaultProvider interface is intentional for provider pluggability
func (m *Manager) createVaultProvider() (providers.VaultProvider, error) {
	return m.createVaultProviderWith(m.safe)
}

// createVaultProviderWith builds the provider around an explicit safe, so
// dry-run can substitute a recording decorator for the live one.
//
//nolint:ireturn // returning VaultProvider interface is intentional for provider pluggability
func (m *Manager) createVaultProviderWith(safe SafeInterface) (providers.VaultProvider, error) {
	switch strings.ToLower(m.config.Provider) {
	case "stackit":
		return NewStackitVaultProvider(m.config, safe, m.blocName), nil
	case "openstack":
		// Placeholder - return a not-implemented provider
		return providers.NewPlaceholderProvider("openstack", m.config, safe, m.blocName), nil
	case "aws":
		return NewAWSVaultProvider(m.config, safe, m.blocName), nil
	case "pve":
		return NewPVEVaultProvider(m.config, safe, m.blocName), nil
	case "azure":
		// Placeholder - return a not-implemented provider
		return providers.NewPlaceholderProvider("azure", m.config, safe, m.blocName), nil
	case "gcp":
		return NewGCPVaultProvider(m.config, safe, m.blocName), nil
	case "vmware":
		// Placeholder - return a not-implemented provider
		return providers.NewPlaceholderProvider("vmware", m.config, safe, m.blocName), nil
	default:
		return nil, ErrUnsupportedProvider(m.config.Provider)
	}
}

// killInceptionTmuxSessions finds and kills tmux sessions for the inception vault.
// This matches the Perl implementation in OCFP::Vault::Manager::decommission_inception.
func (m *Manager) killInceptionTmuxSessions(inceptionName string) error {
	sessions, err := m.listTmuxSessions()
	if err != nil {
		return err
	}

	matchedSessions := m.filterInceptionSessions(sessions, inceptionName)
	if len(matchedSessions) == 0 {
		m.logger.Debug("No inception vault tmux sessions found")

		return nil
	}

	ctx := context.Background()

	for _, session := range matchedSessions {
		m.logger.Infow("Found inception vault tmux session", "session", session)

		//nolint:noinlineerr // error is passed to logger for context
		if err := m.killTmuxSession(ctx, session); err != nil {
			m.logger.Warnw("Failed to kill tmux session", "session", session, "error", err)
		} else {
			m.logger.Infow("Stopped inception vault tmux session", "session", session)
		}
	}

	return nil
}

// listTmuxSessions retrieves all active tmux session names.
//
//nolint:unparam // error return for interface consistency and future implementation
func (m *Manager) listTmuxSessions() ([]string, error) {
	ctx := context.Background()
	cmd := exec.CommandContext(ctx, "tmux", "list-sessions", "-F", "#{session_name}")

	output, cmdErr := cmd.Output()
	if cmdErr != nil {
		// No tmux sessions found or tmux not running - intentionally not an error
		m.logger.Debug("No tmux sessions found or tmux not running")

		return nil, nil //nolint:nilerr // No tmux sessions is not an error condition
	}

	var sessions []string

	for _, session := range strings.Split(string(output), "\n") {
		session = strings.TrimSpace(session)
		if session != "" {
			sessions = append(sessions, session)
		}
	}

	return sessions, nil
}

// filterInceptionSessions filters sessions matching inception vault pattern.
func (m *Manager) filterInceptionSessions(sessions []string, inceptionName string) []string {
	expectedSession := inceptionName + "-vault"

	var matchedSessions []string

	for _, session := range sessions {
		// First, exact match for expected session
		if session == expectedSession {
			matchedSessions = append(matchedSessions, session)

			continue
		}

		// Then, the bare legacy session name (pre-bloc-prefix CLIs) as
		// fallback. Exact match only: a substring match would sweep up
		// other blocs' <bloc>-inception-vault sessions on a shared host.
		if session == "inception-vault" {
			matchedSessions = append(matchedSessions, session)
		}
	}

	return matchedSessions
}

// ErrInvalidTmuxSession indicates an invalid tmux session name.
var ErrInvalidTmuxSession = errors.New("invalid tmux session name")

// killTmuxSession attempts graceful shutdown then kills a tmux session.
func (m *Manager) killTmuxSession(ctx context.Context, session string) error {
	// Validate session name to prevent command injection
	if !isValidTmuxSession(session) {
		m.logger.Warnw("Skipping invalid tmux session name", "session", session)

		return fmt.Errorf("%w: %s", ErrInvalidTmuxSession, session)
	}

	// Send Ctrl-C to session
	// #nosec G204 - session name is validated above
	cmd := exec.CommandContext(ctx, "tmux", "send-keys", "-t", session, "C-c")

	err := cmd.Run()
	if err != nil {
		m.logger.Warnw("Failed to send Ctrl-C to tmux session", "session", session, "error", err)
	}

	// Wait for graceful shutdown
	sleepFn(gracefulShutdownWaitSeconds * time.Second)

	// Kill the tmux session
	// #nosec G204 - session name is validated above
	cmd = exec.CommandContext(ctx, "tmux", "kill-session", "-t", session)

	//nolint:noinlineerr // error wrapping provides context
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to kill tmux session: %w", err)
	}

	return nil
}

// killSafeProcesses kills safe local processes running on the specified port,
// and then an engine that outlived its safe while still listening there and
// holding this bloc's raft data. A safe killed by SIGKILL cannot stop its
// engine, which otherwise keeps the port and the data locked.
// This matches the Perl implementation in OCFP::Vault::Manager::decommission_inception.
//
//nolint:unparam // error return maintains consistency; best-effort operations don't fail
func (m *Manager) killSafeProcesses(port int) error {
	err := m.killSafeLocalProcesses(port)

	killOrphanedLocalEngine(context.Background(), m.blocName, strconv.Itoa(port), m.logger)

	return err
}

// killSafeLocalProcesses sends SIGTERM and then SIGKILL to the safe local
// processes serving the port.
//
//nolint:unparam // error return maintains consistency; best-effort operations don't fail
func (m *Manager) killSafeLocalProcesses(port int) error {
	ctx := context.Background()

	// Find processes using ps and grep
	findCmd := fmt.Sprintf("ps aux | grep -E 'safe local.*--port %d' | grep -v grep", port)

	// #nosec G204 - port is an int formatted with %d, findCmd contains no user input
	cmd := exec.CommandContext(ctx, "sh", "-c", findCmd)

	output, cmdErr := cmd.Output()
	if cmdErr != nil {
		// No processes found - intentionally not an error
		m.logger.Debug("No safe local processes found on port", "port", port)

		return nil //nolint:nilerr // No processes found is not an error condition
	}

	if len(output) == 0 {
		m.logger.Debug("No safe local processes found")

		return nil
	}

	// Extract PIDs from ps output
	lines := strings.Split(string(output), "\n")

	for _, line := range lines {
		if line == "" {
			continue
		}

		// Parse PID from ps aux output (second column)
		fields := strings.Fields(line)
		if len(fields) < minPsAuxFields {
			continue
		}

		pid := fields[1]
		m.logger.Infow("Found safe local process", "pid", pid, "port", port)

		// Send SIGTERM first
		killCmd := "kill -TERM " + pid

		// #nosec G204 - pid is extracted from ps aux output and validated as numeric field
		killCmdExec := exec.CommandContext(ctx, "sh", "-c", killCmd)

		killErr := killCmdExec.Run()
		if killErr != nil {
			m.logger.Warnw("Failed to send SIGTERM to process", "pid", pid, "error", killErr)
		}
	}

	// Wait for graceful shutdown
	sleepFn(processTerminationWaitSeconds * time.Second)

	// Check if processes are still running
	// #nosec G204 - findCmd is constructed from integer port constant, no user input
	checkCmd := exec.CommandContext(ctx, "sh", "-c", findCmd)

	checkOutput, checkErr := checkCmd.Output()
	if checkErr == nil && len(checkOutput) > 0 {
		m.logger.Warn("Some processes didn't shutdown gracefully, forcing kill")

		// Force kill with SIGKILL
		forceKillCmd := fmt.Sprintf("pkill -9 -f 'safe local.*--port %d'", port)

		// #nosec G204 - forceKillCmd is constructed from integer port constant, no user input
		forceCmd := exec.CommandContext(ctx, "sh", "-c", forceKillCmd)
		_ = forceCmd.Run() // Ignore errors - best effort
	}

	m.logger.Infow("Killed safe local processes", "port", port)

	return nil
}

// verifyPortFreed checks if the vault port has been freed.
// This matches the Perl implementation in OCFP::Vault::Manager::decommission_inception.
func (m *Manager) verifyPortFreed(port int) error {
	ctx := context.Background()

	// Check if port is still in use
	checkCmd := fmt.Sprintf("lsof -i :%d 2>/dev/null | grep LISTEN", port)

	// #nosec G204 - checkCmd is constructed from integer port constant, no user input
	cmd := exec.CommandContext(ctx, "sh", "-c", checkCmd)

	output, cmdErr := cmd.Output()
	if cmdErr != nil || len(output) == 0 {
		// Port is free - intentionally not an error
		m.logger.Infow("Port is now free", "port", port)

		return nil //nolint:nilerr // Port being free is success, not an error
	}

	// Port is still in use
	m.logger.Warnw("Port is still in use after cleanup attempt", "port", port)
	m.logger.Warn("You may need to manually kill the process using the port")

	return fmt.Errorf("%w: port %d is still in use", ErrPortInUse, port)
}

// cleanupVaultFiles removes vault-related files from the filesystem.
// This matches the Perl implementation in OCFP::Vault::Manager::decommission_inception.
func (m *Manager) cleanupVaultFiles(_ string) error {
	homeDir := os.Getenv("HOME")
	if homeDir == "" {
		return ErrHomeNotSet
	}

	// The bloc's directory is resolved before anything is removed, so a bloc
	// whose vault directory is ambiguous loses no files at all.
	blocDir := ""

	if m.blocName != "" {
		var err error

		blocDir, err = config.OcfpBlocDir(m.blocName)
		if err != nil {
			return fmt.Errorf("removed no vault files: %w", err)
		}
	}

	removedFiles := 0

	removedFiles += m.removeGlobalVaultFiles(homeDir)
	removedFiles += m.removeBlocSpecificVaultFiles(blocDir)

	m.logCleanupResults(removedFiles)

	return nil
}

// removeGlobalVaultFiles removes global vault files (~/.vault.key and ~/.vault).
func (m *Manager) removeGlobalVaultFiles(homeDir string) int {
	removedCount := 0

	vaultKeyFile := filepath.Join(homeDir, ".vault.key")
	if m.removeFileIfExists(vaultKeyFile, "vault key file") {
		removedCount++
	}

	vaultDir := filepath.Join(homeDir, ".vault")
	if m.removeDirIfExists(vaultDir, "vault directory") {
		removedCount++
	}

	return removedCount
}

// removeBlocSpecificVaultFiles removes the vault files under the bloc's
// resolved directory, and nothing when blocDir is empty.
func (m *Manager) removeBlocSpecificVaultFiles(blocDir string) int {
	if blocDir == "" {
		return 0
	}

	removedCount := 0

	blocVaultKeyFile := filepath.Join(blocDir, "vault", "root.key")
	if m.removeFileIfExists(blocVaultKeyFile, "bloc vault key") {
		removedCount++
	}

	unsealKeysFile := filepath.Join(blocDir, "vault", "unseal.keys")
	if m.removeFileIfExists(unsealKeysFile, "unseal keys") {
		removedCount++
	}

	blocVaultDataDir := filepath.Join(blocDir, "vault", "data")
	if m.removeDirIfExists(blocVaultDataDir, "vault data directory") {
		removedCount++
	}

	return removedCount
}

// removeFileIfExists removes a file if it exists and returns true if removed.
func (m *Manager) removeFileIfExists(path, description string) bool {
	_, err := os.Stat(path) // #nosec G703 -- path is a config-derived OCFP-managed file
	if err != nil {
		return false
	}

	err = os.Remove(path) // #nosec G703 -- path is a config-derived OCFP-managed file
	if err != nil {
		m.logger.Warnw("Failed to remove "+description, "file", path, "error", err)

		return false
	}

	m.logger.Infow("Removed "+description, "file", path)

	return true
}

// removeDirIfExists removes a directory if it exists and returns true if removed.
func (m *Manager) removeDirIfExists(path, description string) bool {
	_, err := os.Stat(path) // #nosec G703 -- path is a config-derived OCFP-managed dir
	if err != nil {
		return false
	}

	err = os.RemoveAll(path) // #nosec G703 -- path is a config-derived OCFP-managed dir
	if err != nil {
		m.logger.Warnw("Failed to remove "+description, "dir", path, "error", err)

		return false
	}

	m.logger.Infow("Removed "+description, "dir", path)

	return true
}

// logCleanupResults logs the file cleanup results.
func (m *Manager) logCleanupResults(removedFiles int) {
	if removedFiles > 0 {
		m.logger.Infow("File cleanup completed", "removed", removedFiles)
	} else {
		m.logger.Info("No vault files found to remove")
	}
}

// isValidTmuxSession validates a tmux session name to prevent command injection.
// Tmux session names should only contain alphanumeric characters, hyphens, and underscores.
func isValidTmuxSession(session string) bool {
	// Allow alphanumeric, hyphens, underscores, and dots (common in session names)
	validPattern := regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

	return validPattern.MatchString(session)
}

// createClientForTarget creates a vault client for a specific safe target by reading ~/.saferc.
func (m *Manager) createClientForTarget(targetName string) (*Client, error) {
	m.logger.Debugw("Creating client for vault target", "target", targetName)

	// Read .saferc to get target configuration
	homeDir := os.Getenv("HOME")
	if homeDir == "" {
		return nil, ErrHomeNotSet
	}

	saferc := filepath.Join(homeDir, ".saferc")

	data, err := os.ReadFile(saferc) // #nosec G304,G703 -- path is from trusted HOME env
	if err != nil {
		return nil, fmt.Errorf("failed to read .saferc: %w", err)
	}

	// Parse .saferc YAML
	var config struct {
		Vaults map[string]struct {
			URL        string `yaml:"url"`
			Token      string `yaml:"token"`
			SkipVerify bool   `yaml:"skip_verify"`
		} `yaml:"vaults"`
	}

	err = yaml.Unmarshal(data, &config)
	if err != nil {
		return nil, fmt.Errorf("failed to parse .saferc: %w", err)
	}

	// Look up the target
	target, ok := config.Vaults[targetName]
	if !ok {
		return nil, fmt.Errorf("%w: '%s'", ErrVaultTargetNotFound, targetName)
	}

	if target.URL == "" {
		return nil, fmt.Errorf("%w: '%s'", ErrVaultTargetNoURL, targetName)
	}

	m.logger.Infow("Found vault target", "target", targetName, "url", target.URL, "skip_verify", target.SkipVerify)

	// Create client for this specific vault instance
	vaultConfig := &Config{
		Address:   target.URL,
		Token:     target.Token,
		Namespace: "", // Targets typically don't use namespaces
		TLSSkip:   target.SkipVerify,
	}

	client, err := NewClient(vaultConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create client for target '%s': %w", targetName, err)
	}

	return client, nil
}

// getVaultPathsWithKeysFromSafe gets all secret paths from a specific Safe instance.
func (m *Manager) getVaultPathsWithKeysFromSafe(safe *Safe, basePath string) ([]string, error) {
	var paths []string

	err := m.walkVaultPathsFromSafe(safe, basePath, "", &paths)
	if err != nil {
		return nil, fmt.Errorf("failed to walk vault paths: %w", err)
	}

	// Remove duplicates and sort
	uniquePaths := make(map[string]bool)
	for _, path := range paths {
		uniquePaths[path] = true
	}

	sortedPaths := make([]string, 0, len(uniquePaths))
	for path := range uniquePaths {
		sortedPaths = append(sortedPaths, path)
	}

	// Sort for consistent ordering
	sort.Strings(sortedPaths)

	return sortedPaths, nil
}

// walkVaultPathsFromSafe recursively walks vault paths from a specific Safe instance.
func (m *Manager) walkVaultPathsFromSafe(safe *Safe, basePath, currentPath string, paths *[]string) error {
	fullPath := basePath
	if currentPath != "" {
		fullPath = joinVaultPath(basePath, currentPath)
	}

	// Try to read as a secret first
	data, getErr := safe.GetAll(fullPath)
	secretFound := (getErr == nil)

	if secretFound {
		// This is a secret with keys - add each key as a path:key combination
		// Store as relative path from basePath (or empty string if at base)
		for key := range data {
			// Always use currentPath (relative to basePath), never fullPath
			*paths = append(*paths, currentPath+":"+key)
		}
		// DON'T return yet - this path might ALSO have subdirectories
		// In Vault, a path can contain BOTH keys AND subdirectories
	}

	// Try to list as a directory (even if we found a secret above)
	// In Vault, a path can contain BOTH keys AND subdirectories
	subPaths, listErr := safe.List(fullPath)
	if listErr != nil {
		if secretFound {
			// We got the secret data, so this is not an error - just no subdirectories
			return nil
		}
		// Neither a secret nor a directory - intentionally not an error
		return nil //nolint:nilerr // Empty or non-existent paths are expected during vault walk
	}

	// Process each sub-path
	for _, subPath := range subPaths {
		subPath = strings.TrimSuffix(subPath, "/")

		var newCurrentPath string
		if currentPath == "" {
			newCurrentPath = subPath
		} else {
			newCurrentPath = currentPath + "/" + subPath
		}

		err := m.walkVaultPathsFromSafe(safe, basePath, newCurrentPath, paths)
		if err != nil {
			return err
		}
	}

	return nil
}

// buildTree converts flat path:key list to hierarchical tree.
//
//nolint:unparam // error return kept for interface consistency and future validation
func (m *Manager) buildTree(pathsWithKeys []string) (*Tree, error) {
	root := &TreeNode{
		Name:     "secret",
		IsKey:    false,
		Children: make(map[string]*TreeNode),
		Keys:     []string{},
	}

	for _, pathWithKey := range pathsWithKeys {
		parts := strings.SplitN(pathWithKey, ":", 2) //nolint:mnd // splitting "path:key" always yields 2 parts
		if len(parts) != 2 {                         //nolint:mnd // path:key format
			continue // Skip malformed entries
		}

		path := parts[0]
		key := parts[1]

		// Split path into segments
		segments := strings.Split(path, "/")
		if len(segments) > 0 && segments[0] == "" {
			segments = segments[1:] // Remove leading empty segment from absolute paths
		}

		// Navigate/create tree structure
		current := root
		currentPath := "secret"

		for _, segment := range segments {
			if segment == "" {
				continue
			}

			currentPath += "/" + segment

			if current.Children == nil {
				current.Children = make(map[string]*TreeNode)
			}

			if _, exists := current.Children[segment]; !exists {
				current.Children[segment] = &TreeNode{
					Name:     segment,
					IsKey:    false,
					FullPath: currentPath,
					Children: make(map[string]*TreeNode),
					Keys:     []string{},
				}
			}

			current = current.Children[segment]
		}

		// Add key to current path
		if current.Keys == nil {
			current.Keys = []string{}
		}

		current.Keys = append(current.Keys, key)
	}

	return &Tree{Root: root}, nil
}

// calculatePathChecksumFromSafe calculates SHA256 checksum from a specific Safe instance.
func (m *Manager) calculatePathChecksumFromSafe(safe *Safe, basePath, pathWithKey string) (string, error) {
	// Parse path:key format
	parts := strings.SplitN(pathWithKey, ":", pathKeyDelimiterParts)
	if len(parts) != pathKeyDelimiterParts {
		return "", fmt.Errorf("%w: %s (expected path:key)", ErrInvalidPathFormat, pathWithKey)
	}

	relativePath := parts[0]
	key := parts[1]

	// Build full path from base + relative path
	// relativePath is relative to basePath (may be empty for base-level secrets)
	fullPath := basePath
	if relativePath != "" && !strings.HasPrefix(relativePath, ":") {
		fullPath = joinVaultPath(basePath, relativePath)
	}

	// Get the value from vault
	value, err := safe.Get(fullPath, key)
	if err != nil {
		return "", fmt.Errorf("failed to get value for %s: %w", pathWithKey, err)
	}

	// Convert value to string for consistent hashing
	var valueStr string

	switch typedValue := value.(type) {
	case string:
		valueStr = typedValue
	case []byte:
		valueStr = string(typedValue)
	default:
		// For other types, marshal to JSON
		jsonBytes, err := json.Marshal(typedValue)
		if err != nil {
			return "", fmt.Errorf("failed to marshal value: %w", err)
		}

		valueStr = string(jsonBytes)
	}

	// Calculate SHA256 of the value
	hash := sha256.Sum256([]byte(valueStr))

	return hex.EncodeToString(hash[:]), nil
}

// checksumValue calculates SHA256 checksum of a vault value.
// Handles different value types (string, []byte, other JSON-serializable).
func (m *Manager) checksumValue(value interface{}) (string, error) {
	var valueStr string

	switch typedValue := value.(type) {
	case string:
		valueStr = typedValue
	case []byte:
		valueStr = string(typedValue)
	default:
		// For other types, marshal to JSON
		jsonBytes, err := json.Marshal(typedValue)
		if err != nil {
			return "", fmt.Errorf("failed to marshal value: %w", err)
		}

		valueStr = string(jsonBytes)
	}

	// Calculate SHA256 of the value
	hash := sha256.Sum256([]byte(valueStr))

	return hex.EncodeToString(hash[:]), nil
}

// migrateAndValidateSingleKey migrates a single key from inception to production
// with inline validation. Returns checksums from both vaults for display.
//
// Algorithm:
//  1. Export value from inception vault
//  2. Calculate inception checksum
//  3. Import value to production vault with CopyKey, which skips an
//     equal key and reads a written one back
//  4. Read the production value
//  5. Calculate production checksum
//  6. Validate checksums match
//
// Returns: (inceptionHash, productionHash, error).
func (m *Manager) migrateAndValidateSingleKey(
	inceptionSafe, productionSafe *Safe,
	basePath, pathWithKey string,
) (string, string, error) {
	// Parse path:key format
	parts := strings.SplitN(pathWithKey, ":", pathKeyDelimiterParts)
	if len(parts) != pathKeyDelimiterParts {
		return "", "", fmt.Errorf("%w: %s (expected path:key)", ErrInvalidPathFormat, pathWithKey)
	}

	relativePath := parts[0]
	key := parts[1]

	// Build full path from base + relative path
	fullPath := basePath
	if relativePath != "" && !strings.HasPrefix(relativePath, ":") {
		fullPath = joinVaultPath(basePath, relativePath)
	}

	// STEP 1: EXPORT from inception vault
	value, err := inceptionSafe.Get(fullPath, key)
	if err != nil {
		return "", "", fmt.Errorf("export failed: %w", err)
	}

	// STEP 2: CHECKSUM inception value
	inceptionHash, err := m.checksumValue(value)
	if err != nil {
		return "", "", fmt.Errorf("inception checksum failed: %w", err)
	}

	// STEP 3: IMPORT to production vault through the shared per-key copier,
	// which leaves an equal key unwritten and reads a written one back
	_, err = CopyKey(inceptionSafe, productionSafe, fullPath, key, true)
	if err != nil {
		return inceptionHash, "", fmt.Errorf("import failed: %w", err)
	}

	// STEP 4: READ the production value for the checksum shown
	verifyValue, err := productionSafe.Get(fullPath, key)
	if err != nil {
		return inceptionHash, "", fmt.Errorf("verification read failed: %w", err)
	}

	// STEP 5: CHECKSUM production value
	productionHash, err := m.checksumValue(verifyValue)
	if err != nil {
		return inceptionHash, "", fmt.Errorf("production checksum failed: %w", err)
	}

	// STEP 6: VALIDATE checksums match
	if inceptionHash != productionHash {
		return inceptionHash, productionHash, ErrChecksumMismatch
	}

	return inceptionHash, productionHash, nil
}

// walkAndStreamMigrate walks vault tree and migrates keys as encountered.
// This is the core of streaming migration - no upfront path collection.
//
// Algorithm:
//  1. Check current path for keys and subdirectories
//  2. Process subdirectories first (DFS, maintains tree structure)
//  3. For each key at current path:
//     - Migrate and validate inline
//     - Render result immediately
//     - Collect errors but continue (per user requirement)
//  4. Return nil (errors collected in renderer)
//
//nolint:unparam,funlen // error return for recursive call; DFS walk with migration is inherently detailed
func (m *Manager) walkAndStreamMigrate(
	inceptionSafe, productionSafe *Safe,
	basePath, currentPath string,
	renderer *TreeRenderer,
	migratedCount *int,
	visited map[string]bool,
) error {
	fullPath := joinVaultPath(basePath, currentPath)

	// Skip if we've already processed this path
	if visited[fullPath] {
		return nil
	}

	visited[fullPath] = true

	// Try to read as a secret first (check for keys at this path)
	data, getErr := inceptionSafe.GetAll(fullPath)
	hasKeys := (getErr == nil && len(data) > 0)

	// Try to list as a directory (check for subdirectories)
	subPaths, listErr := inceptionSafe.List(fullPath)
	hasSubPaths := (listErr == nil && len(subPaths) > 0)

	// If neither keys nor subdirectories, this path is empty/inaccessible
	if !hasKeys && !hasSubPaths {
		return nil
	}

	childNames := sortedChildNames(subPaths)
	keys := sortedMapKeys(data)

	// Calculate total items for isLast determination
	totalItems := len(childNames) + len(keys)
	currentItem := 0

	// Process subdirectories first (DFS - maintains tree structure)
	for _, childName := range childNames {
		currentItem++
		isLast := currentItem == totalItems

		// Render directory node
		renderer.StartDirectory(childName, isLast)

		// Recursively walk subdirectory
		err := m.walkAndStreamMigrate(
			inceptionSafe,
			productionSafe,
			basePath,
			joinChildPath(currentPath, childName),
			renderer,
			migratedCount,
			visited,
		)
		// Error in subdirectory - continue to siblings
		// Errors are collected in renderer
		_ = err

		renderer.EndDirectory()
	}

	// Process keys at current path
	for _, key := range keys {
		currentItem++
		isLast := currentItem == totalItems

		// MIGRATE + VALIDATE inline
		inceptionHash, prodHash, err := m.migrateAndValidateSingleKey(
			inceptionSafe,
			productionSafe,
			basePath,
			buildPathWithKey(currentPath, key),
		)

		// RENDER immediately (real-time feedback)
		renderer.RenderKeyValidation(key, inceptionHash, prodHash, err, isLast)

		if err == nil {
			*migratedCount++
		}
		// Continue on error (collect all errors per user requirement)
	}

	return nil
}

// joinVaultPath joins a base vault path and a relative path with exactly one slash between them.
// The base path is returned unchanged when the relative path is empty, so a base that already
// ends in a slash keeps it.
func joinVaultPath(basePath, relativePath string) string {
	if relativePath == "" {
		return basePath
	}

	return strings.TrimSuffix(basePath, "/") + "/" + strings.TrimPrefix(relativePath, "/")
}

// sortedChildNames extracts child directory names from vault list output, sorted alphabetically.
func sortedChildNames(subPaths []string) []string {
	if len(subPaths) == 0 {
		return nil
	}

	names := make([]string, 0, len(subPaths))
	for _, subPath := range subPaths {
		names = append(names, strings.TrimSuffix(subPath, "/"))
	}

	sort.Strings(names)

	return names
}

// sortedMapKeys returns the keys of a map sorted alphabetically.
func sortedMapKeys(data map[string]interface{}) []string {
	if len(data) == 0 {
		return nil
	}

	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}

// joinChildPath builds the next current path for a child directory.
func joinChildPath(currentPath, childName string) string {
	if currentPath == "" {
		return childName
	}

	return currentPath + "/" + childName
}

// buildPathWithKey builds the path:key format used for vault operations.
func buildPathWithKey(currentPath, key string) string {
	if currentPath == "" {
		return ":" + key
	}

	return strings.TrimPrefix(currentPath, "/") + ":" + key
}

// snapshotInceptionVault creates a safety snapshot of the inception vault before migration.
// The snapshot is saved to {OcfpHome}/{bloc}/vault/snapshots/inception/{timestamp}.json
// Returns the path to the snapshot file.
func (m *Manager) snapshotInceptionVault(inceptionName string) (string, error) {
	// Create snapshot directory
	blocDir, err := config.OcfpBlocDir(m.blocName)
	if err != nil {
		return "", err
	}

	if blocDir == "" {
		return "", ErrHomeNotSet
	}

	snapshotDir := filepath.Join(blocDir, "vault", "snapshots", "inception")

	// #nosec -- path components are from trusted config
	err = os.MkdirAll(snapshotDir, 0700) //nolint:mnd // path components are from trusted config
	if err != nil {
		return "", fmt.Errorf("failed to create snapshot directory: %w", err)
	}

	// Generate snapshot filename with timestamp
	timestamp := time.Now().Format("20060102-150405")
	snapshotPath := filepath.Join(snapshotDir, timestamp+".json")

	// Create inception client
	inceptionClient, err := m.createClientForTarget(inceptionName)
	if err != nil {
		return "", fmt.Errorf("failed to create inception client: %w", err)
	}

	defer func() { _ = inceptionClient.Close() }()

	// Export all secrets from inception
	inceptionSafe := NewSafe(inceptionClient)

	secrets, err := inceptionSafe.Export("secret/")
	if err != nil {
		return "", fmt.Errorf("failed to export inception vault for snapshot: %w", err)
	}

	// Marshal to JSON with indentation for human readability
	jsonData, err := json.MarshalIndent(secrets, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to marshal snapshot data: %w", err)
	}

	// Write to file
	// #nosec -- path components are from trusted config
	err = os.WriteFile(snapshotPath, jsonData, 0600) //nolint:mnd // path components are from trusted config
	if err != nil {
		return "", fmt.Errorf("failed to write snapshot file: %w", err)
	}

	m.logger.Infow("Created snapshot", "path", snapshotPath, "size_bytes", len(jsonData))

	return snapshotPath, nil
}

// confirmDecommission prompts the user for confirmation before decommissioning the inception vault.
// Returns true if the user confirms, false if they decline.
func (m *Manager) confirmDecommission() (bool, error) {
	// Check if we're in an interactive terminal
	// If stdin is not a terminal, we can't prompt
	if !m.isInteractiveTerminal() {
		m.logger.Warn("Non-interactive terminal detected - use --force to skip confirmation")

		return false, ErrNonInteractiveConfirmation
	}

	// Print confirmation prompt
	_, _ = fmt.Fprintln(os.Stdout)
	_, _ = fmt.Fprintln(os.Stdout, "╔═══════════════════════════════════════════════════════════════════╗")
	_, _ = fmt.Fprintln(os.Stdout, "║                    ⚠️  CRITICAL OPERATION ⚠️                      ║")
	_, _ = fmt.Fprintln(os.Stdout, "║                                                                   ║")
	_, _ = fmt.Fprintln(os.Stdout, "║  About to PERMANENTLY DECOMMISSION the inception vault:           ║")
	_, _ = fmt.Fprintln(os.Stdout, "║                                                                   ║")
	_, _ = fmt.Fprintln(os.Stdout, "║  This will:                                                       ║")
	_, _ = fmt.Fprintln(os.Stdout, "║    • Kill all inception vault processes                           ║")
	_, _ = fmt.Fprintln(os.Stdout, "║    • Delete all inception vault data                              ║")
	_, _ = fmt.Fprintln(os.Stdout, "║    • Remove all inception vault files                             ║")
	_, _ = fmt.Fprintln(os.Stdout, "║                                                                   ║")
	_, _ = fmt.Fprintln(os.Stdout, "║  This operation CANNOT be undone!                                 ║")
	_, _ = fmt.Fprintln(os.Stdout, "╚═══════════════════════════════════════════════════════════════════╝")
	_, _ = fmt.Fprintln(os.Stdout)
	_, _ = fmt.Fprint(os.Stdout, "Type 'yes' to proceed with decommission: ")

	// Read user input
	var response string

	_, err := fmt.Scanln(&response)
	if err != nil {
		return false, fmt.Errorf("failed to read confirmation: %w", err)
	}

	// Check for exact "yes" response
	response = strings.TrimSpace(strings.ToLower(response))
	if response == "yes" {
		m.logger.Info("User confirmed decommission")

		return true, nil
	}

	m.logger.Info("User declined decommission")

	return false, nil
}

// isInteractiveTerminal checks if the program is running in an interactive terminal.
func (m *Manager) isInteractiveTerminal() bool {
	// Check if stdin is a terminal
	fileInfo, err := os.Stdin.Stat()
	if err != nil {
		return false
	}

	// If stdin is a character device, it's interactive
	return (fileInfo.Mode() & os.ModeCharDevice) != 0
}
