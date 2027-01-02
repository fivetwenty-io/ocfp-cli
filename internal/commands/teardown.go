package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocmark"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/verify"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	// InitialResourcesBufferSize is the initial buffer capacity for discovered resources.
	InitialResourcesBufferSize = 16

	// CloudResourcesBufferSize is the buffer capacity for cloud resource discovery.
	CloudResourcesBufferSize = 32

	// NukeModeResourcesBufferSize is the buffer capacity for nuke mode resource discovery.
	NukeModeResourcesBufferSize = 64
	// StateResourcesBufferInitSize is the initial buffer size for state-based resource lists.
	StateResourcesBufferInitSize = 0

	// ExpectedResourceKeyParts is the expected number of parts when splitting resource keys.
	ExpectedResourceKeyParts = 2

	// MaxRetryAttempts is the maximum number of retry attempts for 409 conflict errors.
	MaxRetryAttempts = 3
	// InitialRetryDelay is the initial delay before the first retry on conflict errors.
	InitialRetryDelay = 5 * time.Second
	// MaxRetryDelay is the maximum delay between retry attempts.
	MaxRetryDelay = 30 * time.Second
	// RetryDelayMultiplier is the multiplier applied to the delay between successive retries.
	RetryDelayMultiplier = 2
	// ConflictErrorIndicator is the HTTP status code string indicating a conflict error.
	ConflictErrorIndicator = "409"

	// LoadBalancerPriority defines the teardown order for load balancers (deleted first).
	// Teardown order priorities are the reverse of bootstrap order.
	// CRITICAL: Instances and NICs must be deleted BEFORE security groups to avoid 409 conflicts.
	LoadBalancerPriority = 1
	// InstancePriority is the teardown order for compute instances.
	InstancePriority = 2
	// NetworkInterfacePriority is the teardown order for network interfaces.
	NetworkInterfacePriority = 3
	// BucketPriority is the teardown order for storage buckets.
	BucketPriority = 4
	// SnapshotPriority is the teardown order for volume snapshots.
	SnapshotPriority = 5
	// VolumePriority is the teardown order for block volumes.
	VolumePriority = 6
	// KeyPairPriority is the teardown order for SSH key pairs.
	KeyPairPriority = 7
	// FloatingIPPriority is the teardown order for floating IP addresses.
	FloatingIPPriority = 8
	// SecurityGroupPriority is the teardown order for security groups.
	SecurityGroupPriority = 9
	// SubnetRouterPriority is the teardown order for subnets and routers.
	SubnetRouterPriority = 10
	// NetworkPriority is the teardown order for networks (deleted last).
	NetworkPriority = 11
)

var (
	// ErrTeardownCanceled indicates the user canceled the teardown operation.
	ErrTeardownCanceled = errors.New("teardown canceled by user")
	// ErrResourceSkipped indicates a resource was intentionally skipped during teardown.
	ErrResourceSkipped = errors.New("resource skipped (not an error)")
	// ErrTeardownIncomplete indicates that something teardown tried to delete is still there.
	ErrTeardownIncomplete = errors.New("some deletions failed")
)

// NewTeardownCmd creates the teardown command.
func NewTeardownCmd() *cobra.Command {
	var (
		force     bool
		dryRun    bool
		skip      []string
		publicIPs bool
		all       bool
		nuke      bool
		servers   bool
		volumes   bool
		snapshots bool
		buckets   bool
		secGroups bool
		network   bool
		bastion   bool
		keypairs  bool
		empty     bool
		output    string
	)

	//nolint:exhaustruct // Using zero values for optional fields
	cmd := &cobra.Command{
		Use:     "teardown",
		Short:   "Remove all resources created by bootstrap",
		Long:    getTeardownLongDescription(),
		Example: getTeardownExamples(),
		RunE:    runTeardown,
	}

	addTeardownFlags(cmd, &force, &dryRun, &skip, &publicIPs, &all, &nuke, &servers, &volumes, &snapshots, &buckets, &secGroups, &network, &bastion, &keypairs, &empty, &output)
	bindTeardownViperFlags(cmd)

	cmd.AddCommand(newTeardownRescueExportCmd())
	cmd.AddCommand(newTeardownPVECheckCmd())

	return cmd
}

func getTeardownLongDescription() string {
	return `Teardown removes resources created by OCFP bootstrap and BOSH deployments.

SAFETY: Teardown ONLY manages resources with proper OCFP metadata (managed-by=ocfp, bloc=<name>).
Resources without these required metadata tags are NOT in scope and will be ignored completely.
This strict metadata filtering prevents accidental deletion of resources from other environments
or manually created resources.

EXCEPTION: Key pairs and buckets carry no tag, so teardown takes only the exact
names ocfp gives the bloc, such as {bloc-name}-keypair and
{bloc-name}-mgmt-bosh. A configured bucket counts when its name holds the
bloc's name.

The command supports different modes:
- Default: Delete only bootstrap-created resources
- Selective: Delete only specified resource types (--servers, --volumes, --snapshots, --buckets, --security-groups, --network)
- Bastion: Delete only the bastion instance (--bastion)
- All: Delete all OCFP/BOSH-managed resources (--all)
- Nuke: Discover the bloc's resources from the cloud instead of the state file
  (--nuke, requires --force). Use it when the state file is lost or wrong.
  Nuke still deletes only what belongs to the bloc; it widens where we look,
  not what we delete. It leaves the bloc's security groups, key pairs, and
  other types in place, and its plan names them. Run teardown again with
  --force and without --nuke to delete those.

On Proxmox, every bloc shares one cluster. A guest is the bloc's when its one
bloc-- tag names the bloc, or when its director-- tag names the bloc's mgmt or
ocf director beside exactly one deployment-- tag, which is how BOSH marks its
VMs. A guest with another bloc's bloc--, director--, or deployment-- tag is
never deleted. On a guest of the bloc's director, a deployment named for a mgmt
or ocf environment of another name is another bloc's. Disk parkers and
templates are never deleted either, and the parkers are named at the end.

A guest that has the bloc's director-- tag and no deployment-- tag is left, and
the plan lists it. A run that would delete guests goes on with the rest, names
it, and exits with an error. A nuke that finds one stops before it deletes
anything.

A guest with no such tag counts only by its name, and only when no longer bloc
name fits it. The plan lists those apart. --force doesn't delete them: it
names them and exits with an error, and a nuke that finds one stops before it
deletes anything.

When the bloc's director runs another bloc's machines, nobody could manage them
without it. A run that would delete guests then deletes nothing, not even DNS
records, and names them.

Selective mode allows you to specify one or more resource types to delete.
Multiple flags can be combined (e.g., --bastion --security-groups):
- --bastion: Delete only the bastion instance
- --servers: Delete compute instances and associated keypairs
- --volumes: Delete persistent volumes
- --snapshots: Delete volume snapshots
- --buckets: Delete storage buckets
- --security-groups: Delete security groups
- --network: Delete networks, subnets, routers, and load balancers

Bucket Deletion Behavior:
By default, non-empty buckets are skipped with a warning. Use the --empty flag to
automatically empty buckets before deletion. This prevents accidental data loss.
- Default (no --empty): Skip non-empty buckets with warning
- With --empty: Empty non-empty buckets before deletion

Teardown lists everything before it changes anything. When it can't read one of
the listings it needs, it deletes nothing, names what it couldn't read, and exits
with an error. Use --skip to leave a resource type out, as in --skip bucket.

Resources are deleted in dependency order to avoid conflicts:
1. Load balancers
2. Servers (to free volumes, network interfaces, and security groups)
3. Network interfaces (after server detachment)
4. Buckets (checked for emptiness, emptied if --empty flag provided)
5. Snapshots (to allow volume deletion)
6. Volumes
7. Key pairs
8. Public IPs (only if --public-ips flag is used)
9. Security groups (after all attachments removed)
10. Subnets
11. Networks (last)

The bloc's DNS records at Cloudflare and its tunnel are removed first, after the
plan has named them and we have confirmed it.

When something can't be deleted, teardown goes on with the rest, tries it once
more at the end, and then exits with an error that names what is still there.`
}

func getTeardownExamples() string {
	return `  # Interactive teardown (with confirmation)
  ocfp teardown --bloc production

  # Force teardown (no confirmation)
  ocfp teardown --bloc production --force

  # Dry run to preview deletions
  ocfp teardown --bloc production --dry-run

  # Delete only the bastion instance
  ocfp teardown --bloc production --bastion

  # Delete bastion without confirmation
  ocfp teardown --bloc production --bastion --force

  # Delete bastion and security groups (flags can be combined)
  ocfp teardown --bloc production --bastion --security-groups

  # Delete only servers (instances and keypairs)
  ocfp teardown --bloc production --servers

  # Delete only SSH key pairs
  ocfp teardown --bloc production --key-pairs

  # Delete only volumes and snapshots
  ocfp teardown --bloc production --volumes --snapshots

  # Delete buckets (skips non-empty buckets with warning)
  ocfp teardown --bloc production --buckets

  # Delete buckets and empty non-empty ones before deletion
  ocfp teardown --bloc production --buckets --empty

  # Delete only network resources
  ocfp teardown --bloc production --network

  # Delete multiple specific resource types
  ocfp teardown --bloc production --servers --volumes --buckets

  # Delete network resources including public IPs
  ocfp teardown --bloc production --network --public-ips

  # Delete all resources (default behavior)
  ocfp teardown --bloc production --all

  # Delete all resources and empty non-empty buckets
  ocfp teardown --bloc production --all --empty

  # Skip specific resource types
  ocfp teardown --bloc production --skip network --skip storage

  # Rediscover the bloc's resources from the cloud when the state file is gone
  ocfp teardown --bloc production --nuke --force`
}

func addTeardownFlags(cmd *cobra.Command, force, dryRun *bool, skip *[]string, publicIPs, all, nuke, servers, volumes, snapshots, buckets, secGroups, network, bastion, keypairs, empty *bool, output *string) {
	cmd.Flags().BoolVar(force, "force", false, "skip confirmation prompts")
	cmd.Flags().BoolVar(dryRun, "dry-run", false, "preview what would be deleted without actually deleting")
	cmd.Flags().StringSliceVar(skip, "skip", []string{}, "skip deletion of specific resource types")
	cmd.Flags().BoolVar(publicIPs, "public-ips", false, "include public IPs in deletion")
	cmd.Flags().BoolVar(all, "all", false, "delete all OCFP/BOSH-managed resources")
	cmd.Flags().BoolVar(nuke, "nuke", false, "discover the bloc's resources from the cloud rather than the state file")
	cmd.Flags().BoolVar(empty, "empty", false, "empty non-empty buckets before deletion")
	cmd.Flags().StringVar(output, "output", OutputTable, "output format: table|json|yaml (for dry-run plan)")

	cmd.Flags().BoolVar(servers, "servers", false, "delete servers")
	cmd.Flags().BoolVar(volumes, "volumes", false, "delete volumes")
	cmd.Flags().BoolVar(snapshots, "snapshots", false, "delete snapshots")
	cmd.Flags().BoolVar(buckets, "buckets", false, "delete buckets")
	cmd.Flags().BoolVar(secGroups, "security-groups", false, "delete security groups")
	cmd.Flags().BoolVar(network, "network", false, "delete networks")
	cmd.Flags().BoolVar(bastion, "bastion", false, "delete only the bastion instance")
	cmd.Flags().BoolVar(keypairs, "key-pairs", false, "delete SSH key pairs")
	cmd.Flags().BoolVar(keypairs, "keys", false, "alias for --key-pairs")
}

func bindTeardownViperFlags(cmd *cobra.Command) {
	_ = viper.BindPFlag("teardown.force", cmd.Flags().Lookup("force"))
	_ = viper.BindPFlag("teardown.dry_run", cmd.Flags().Lookup("dry-run"))
	_ = viper.BindPFlag("teardown.skip", cmd.Flags().Lookup("skip"))
	_ = viper.BindPFlag("teardown.public_ips", cmd.Flags().Lookup("public-ips"))
	_ = viper.BindPFlag("teardown.all", cmd.Flags().Lookup("all"))
	_ = viper.BindPFlag("teardown.nuke", cmd.Flags().Lookup("nuke"))
	_ = viper.BindPFlag("teardown.bastion", cmd.Flags().Lookup("bastion"))
	_ = viper.BindPFlag("teardown.servers", cmd.Flags().Lookup("servers"))
	_ = viper.BindPFlag("teardown.volumes", cmd.Flags().Lookup("volumes"))
	_ = viper.BindPFlag("teardown.snapshots", cmd.Flags().Lookup("snapshots"))
	_ = viper.BindPFlag("teardown.buckets", cmd.Flags().Lookup("buckets"))
	_ = viper.BindPFlag("teardown.security_groups", cmd.Flags().Lookup("security-groups"))
	_ = viper.BindPFlag("teardown.network", cmd.Flags().Lookup("network"))
	_ = viper.BindPFlag("teardown.key_pairs", cmd.Flags().Lookup("key-pairs"))
	_ = viper.BindPFlag("teardown.empty", cmd.Flags().Lookup("empty"))
	_ = viper.BindPFlag("teardown.output", cmd.Flags().Lookup("output"))
}

func runTeardown(cmd *cobra.Command, _args []string) error {
	// Silence usage on execution errors
	cmd.SilenceUsage = true

	ctx := context.Background()

	teardownConfig := getTeardownConfig()

	log, err := initializeTeardownLogger(teardownConfig.BlocName)
	if err != nil {
		return err
	}

	defer func() { _ = logger.Sync() }()

	err = validateTeardownConfig(teardownConfig)
	if err != nil {
		return err
	}

	cfg, provider, err := setupTeardownProvider(ctx, teardownConfig)
	if err != nil {
		return err
	}

	defer func() { _ = provider.Cleanup(ctx) }()

	// Look at the bloc's guests over a connection of our own first. A teardown
	// that can't see them would work from a partial picture, so it stops here.
	// Finding none doesn't end it, because a bloc whose guests are gone can
	// still own networks, security groups, buckets, and DNS records.
	if strings.EqualFold(cfg.Provider, "pve") {
		if _, probeErr := pveBlocGuestsGone(ctx, cfg, log); probeErr != nil {
			return fmt.Errorf("teardown stopped and nothing was deleted, because Proxmox didn't list the bloc's guests "+
				"(a node that has left the cluster has to come out of the bloc's region and nodes): %w", probeErr)
		}
	}

	stateManager, err := setupTeardownState(teardownConfig.BlocName)
	if err != nil {
		return err
	}

	teardownConfig.KnownBlocs, err = config.ListBlocNames(teardownConfig.ConfigFile)
	if err != nil {
		return fmt.Errorf("teardown stopped and nothing was deleted, because the configured blocs can't be listed: %w", err)
	}

	teardownManager := createTeardownManager(cfg, provider, stateManager, teardownConfig)
	log.Infow("Starting teardown", "mode", teardownConfig.Mode, "bloc", teardownConfig.BlocName)

	err = teardownManager.Execute(ctx)
	if err != nil {
		return fmt.Errorf("teardown failed: %w", err)
	}

	teardownManager.tellFinished()

	return nil
}

type teardownConfig struct {
	BlocName       string
	ConfigFile     string
	Force          bool
	DryRun         bool
	Nuke           bool
	All            bool
	PublicIPs      bool
	Bastion        bool
	Servers        bool
	Volumes        bool
	Snapshots      bool
	Buckets        bool
	SecurityGroups bool
	Network        bool
	KeyPairs       bool
	Empty          bool
	Skip           []string
	Mode           string
	Output         string
	KnownBlocs     []string
}

func getTeardownConfig() *teardownConfig {
	all := viper.GetBool("teardown.all")
	nuke := viper.GetBool("teardown.nuke")
	bastion := viper.GetBool("teardown.bastion")
	servers := viper.GetBool("teardown.servers")
	volumes := viper.GetBool("teardown.volumes")
	snapshots := viper.GetBool("teardown.snapshots")
	buckets := viper.GetBool("teardown.buckets")
	securityGroups := viper.GetBool("teardown.security_groups")
	network := viper.GetBool("teardown.network")
	publicIPs := viper.GetBool("teardown.public_ips")
	keypairs := viper.GetBool("teardown.key_pairs") || viper.GetBool("teardown.keys")

	return &teardownConfig{
		BlocName:       viper.GetString("bloc"),
		ConfigFile:     viper.GetString("config"),
		Force:          viper.GetBool("teardown.force"),
		DryRun:         viper.GetBool("teardown.dry_run"),
		Nuke:           nuke,
		All:            all,
		PublicIPs:      publicIPs,
		Bastion:        bastion,
		Servers:        servers,
		Volumes:        volumes,
		Snapshots:      snapshots,
		Buckets:        buckets,
		SecurityGroups: securityGroups,
		Network:        network,
		KeyPairs:       keypairs,
		Empty:          viper.GetBool("teardown.empty"),
		Skip:           viper.GetStringSlice("teardown.skip"),
		Mode:           getTeardownMode(all, nuke, bastion, servers, volumes, snapshots, buckets, securityGroups, network, publicIPs),
		Output:         viper.GetString("teardown.output"),
	}
}

func initializeTeardownLogger(blocName string) (logger.Logger, error) {
	// Logger appends {bloc}/logs/{command} itself; pass the state-class
	// root, not the legacy flat ~/.ocfp home.
	logDir := config.StateHome()

	err := logger.Initialize(logger.Config{
		Level:      viper.GetString("log_level"),
		Debug:      viper.GetBool("debug"),
		Verbose:    viper.GetBool("verbose"),
		Trace:      viper.GetBool("trace"),
		NoLog:      viper.GetBool("no_log"),
		LogDir:     logDir,
		BlocName:   blocName,
		Command:    "teardown",
		Subcommand: "", // Teardown has no subcommands
		RequestID:  os.Getenv("OCFP_REQUEST_ID"),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize logger: %w", err)
	}

	return logger.Get(), nil
}

func validateTeardownConfig(cfg *teardownConfig) error {
	if cfg.BlocName == "" {
		return ErrBlocIsRequired
	}

	if cfg.Nuke && !cfg.Force {
		return ErrNukeRequiresForceForSafety
	}

	return nil
}

//nolint:ireturn // Returns interface by design for provider abstraction
func setupTeardownProvider(ctx context.Context, teardownCfg *teardownConfig) (*config.Config, cpi.Provider, error) {
	cfg, err := config.LoadWithParams(teardownCfg.ConfigFile, teardownCfg.BlocName)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load config: %w", err)
	}

	provider, err := cpi.GetProvider(cfg.Provider)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get provider: %w", err)
	}

	err = provider.Initialize(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize provider: %w", err)
	}

	return cfg, provider, nil
}

func setupTeardownState(blocName string) (*state.Manager, error) {
	// Get standard state directory for this bloc
	stateDir, err := state.GetStateDir(blocName)
	if err != nil {
		return nil, fmt.Errorf("failed to determine state directory: %w", err)
	}

	stateManager, err := state.NewManager(stateDir)
	if err != nil {
		return nil, fmt.Errorf("failed to create state manager: %w", err)
	}

	// A bloc without a state file loads as an empty state. An error means there
	// is a file, and it can hold resources the cloud can't attribute to the bloc.
	_, err = stateManager.Load(blocName)
	if err != nil {
		return nil, fmt.Errorf("teardown stopped and nothing was deleted, because the bloc's state file in %s can't be read "+
			"(move the file aside to have teardown ask the cloud alone): %w", stateDir, err)
	}

	return stateManager, nil
}

func createTeardownManager(cfg *config.Config, provider cpi.Provider, stateManager *state.Manager, teardownCfg *teardownConfig) *TeardownManager {
	teardownOpts := &TeardownOptions{
		BlocName:       teardownCfg.BlocName,
		Provider:       cfg.Provider,
		Force:          teardownCfg.Force,
		DryRun:         teardownCfg.DryRun,
		All:            teardownCfg.All,
		Nuke:           teardownCfg.Nuke,
		PublicIPs:      teardownCfg.PublicIPs,
		Bastion:        teardownCfg.Bastion,
		Servers:        teardownCfg.Servers,
		Volumes:        teardownCfg.Volumes,
		Snapshots:      teardownCfg.Snapshots,
		Buckets:        teardownCfg.Buckets,
		SecurityGroups: teardownCfg.SecurityGroups,
		Network:        teardownCfg.Network,
		KeyPairs:       teardownCfg.KeyPairs,
		Empty:          teardownCfg.Empty,
		Skip:           teardownCfg.Skip,
		Mode:           teardownCfg.Mode,
		Output:         teardownCfg.Output,
		KnownBlocs:     teardownCfg.KnownBlocs,
	}

	return NewTeardownManager(cfg, provider, stateManager, teardownOpts)
}

func getTeardownMode(all, nuke, bastion, servers, volumes, snapshots, buckets, securityGroups, network, publicIPs bool) string {
	if nuke {
		return "NUKE (delete ALL resources)"
	}

	if all {
		return "ALL (delete all OCFP/BOSH resources)"
	}

	// Check if any selective resource type flags are set (including bastion)
	if bastion || servers || volumes || snapshots || buckets || securityGroups || network || publicIPs {
		selectedTypes := collectTeardownTypes(bastion, servers, volumes, snapshots, buckets, securityGroups, network, publicIPs)

		return "SELECTIVE (delete: " + strings.Join(selectedTypes, ", ") + ")"
	}

	return "BOOTSTRAP (delete bootstrap-created resources)"
}

// collectTeardownTypes returns a list of selected resource types for teardown.
func collectTeardownTypes(bastion, servers, volumes, snapshots, buckets, securityGroups, network, publicIPs bool) []string {
	selectedTypes := []string{}

	if bastion {
		selectedTypes = append(selectedTypes, "bastion")
	}

	if servers {
		selectedTypes = append(selectedTypes, "servers")
	}

	if volumes {
		selectedTypes = append(selectedTypes, "volumes")
	}

	if snapshots {
		selectedTypes = append(selectedTypes, "snapshots")
	}

	if buckets {
		selectedTypes = append(selectedTypes, "buckets")
	}

	if securityGroups {
		selectedTypes = append(selectedTypes, "security-groups")
	}

	if network {
		selectedTypes = append(selectedTypes, "networks")
	}

	if publicIPs {
		selectedTypes = append(selectedTypes, "public-ips")
	}

	return selectedTypes
}

// TeardownOptions represents teardown configuration.
type TeardownOptions struct {
	BlocName       string
	Provider       string
	Force          bool
	DryRun         bool
	All            bool
	Nuke           bool
	PublicIPs      bool
	Bastion        bool
	Servers        bool
	Volumes        bool
	Snapshots      bool
	Buckets        bool
	SecurityGroups bool
	Network        bool
	KeyPairs       bool
	Empty          bool
	Skip           []string
	Mode           string
	Output         string

	// KnownBlocs names the blocs in the loaded configuration, which teardown
	// needs to tell their guests from this bloc's.
	KnownBlocs []string
}

// TeardownManager handles the teardown process.
type TeardownManager struct {
	config       *config.Config
	provider     cpi.Provider
	stateManager *state.Manager
	options      *TeardownOptions

	// rule says which guests are the bloc's, and ruleErr why that can't be
	// said. leftByName holds the guests --force leaves.
	rule       *blocmark.Rule
	ruleErr    error
	leftByName []*ResourceToDelete
	// stranded holds the guests the bloc's director runs for another bloc,
	// conflicted those whose tags disagree about whose they are, and parkers
	// the disk parkers of the bloc's directors.
	stranded   []*ResourceToDelete
	conflicted []*ResourceToDelete
	parkers    []*ResourceToDelete
	// unproven holds the guests that name the bloc's director and no
	// deployment.
	unproven []*ResourceToDelete

	// unread holds the listings this run needed and couldn't read.
	unread []unreadListing

	// unattributed holds what a listing returned that nothing shows is the
	// bloc's.
	unattributed []*ResourceToDelete
	// unlabeled holds the load balancers that fit the bloc's name and that
	// teardown doesn't delete, because they carry no labels.
	unlabeled []*ResourceToDelete

	// left holds the bloc's resources that a nuke leaves in place.
	left []leftResource

	// skipped holds the resources this run was going to delete and left in
	// place, such as a bucket that isn't empty.
	skipped []*ResourceToDelete

	// kept holds the volumes the state marks to be kept, detached the guest
	// each one came off, holders the guest each one was found on, and stayed
	// the guests that couldn't give one up.
	kept     []keptDisk
	detached map[string]string
	holders  map[string]string
	stayed   map[string]bool

	// locked names the guests Proxmox had locked when the plan was made.
	locked []lockedGuest

	// unseen is why a guest stayed, when a node didn't answer for it.
	unseen map[string]error

	// offline names the nodes that were offline when they were last read.
	offline []string
}

// NewTeardownManager creates a new teardown manager.
func NewTeardownManager(cfg *config.Config, provider cpi.Provider, stateManager *state.Manager, opts *TeardownOptions) *TeardownManager {
	return &TeardownManager{
		config:       cfg,
		provider:     provider,
		stateManager: stateManager,
		options:      opts,
	}
}

// Execute performs the teardown process.
func (m *TeardownManager) Execute(ctx context.Context) error {
	log := logger.Get()

	// Try to acquire lock with force option support
	err := m.acquireLockWithForce()
	if err != nil {
		return err
	}

	defer func() { _ = m.stateManager.Unlock(m.options.BlocName) }()
	defer m.reportUnattributed()

	// List everything first, so that a teardown that can't read something stops
	// before it changes anything.
	sortedResources, err := m.prepareResourcesForDeletion(ctx)
	if err != nil {
		return err
	}

	defer m.reportParkers()
	defer m.reportKept()

	dnsEntries := append(m.tunnelEntries(), m.ingressEntries()...)

	offline := m.offlineStop(ctx)

	// A nuke with nothing to delete can still leave something behind, so it
	// shows its plan either way.
	if len(sortedResources) == 0 && len(dnsEntries) == 0 && m.leftError() == nil && offline == nil && !m.options.Nuke && len(m.kept) == 0 {
		m.handleEmptyResources()

		return nil
	}

	stop := errors.Join(offline, m.deletionStop(sortedResources), m.lockStop(ctx, sortedResources))

	err = m.handleDeletionPlan(sortedResources, dnsEntries, stop, log)
	if err != nil {
		return err
	}

	if m.options.DryRun {
		if stop != nil {
			log.Warnw("A real run stops before it deletes anything", "reason", stop.Error())
		}

		log.Info("Dry run completed - no resources were deleted")

		return nil
	}

	// The plan may have waited at the question, so the nodes and the locks
	// are read again.
	if err := m.offlineStop(ctx); err != nil {
		return err
	}

	if err := m.lockStop(ctx, sortedResources); err != nil {
		return err
	}

	// The DNS goes before the guests, because one of them can hold the vault
	// that has the tunnel's ID.
	failedDNS := m.removeDNS(ctx)

	if len(sortedResources) == 0 {
		return errors.Join(incompleteError(failedDNS), m.leftError())
	}

	deletedCount, failed := m.executeResourceDeletion(ctx, sortedResources, log)

	_, _ = fmt.Fprintf(os.Stdout, "\n📊 Summary: %d/%d resources deleted\n", deletedCount, len(sortedResources))
	log.Infow("Teardown finished", "deleted", deletedCount, "failed", len(failed), "skipped", len(m.skipped), "total", len(sortedResources))

	return errors.Join(incompleteError(append(failedDNS, failed...)), m.unseenError(), m.leftError())
}

// DeleteResource deletes a single resource.
func (m *TeardownManager) DeleteResource(ctx context.Context, resource *ResourceToDelete) error {
	if m.isImportedNetworkResource(resource) {
		return fmt.Errorf("refusing to delete imported network resource %s", resource.ID)
	}

	if m.heldForGuest(resource) {
		return errHeldForGuest
	}

	switch resource.Type {
	case ResourceInstance, ResourceArtifacts:
		err := m.deleteComputeResource(ctx, resource)
		m.noteStayed(resource.ID, err)

		return err
	case ResourceVolume, ResourceSnapshot, ResourceBucket, "credentials_group":
		return m.deleteStorageResource(ctx, resource)
	case ResourceLoadBalancer, "floating_ip", "public_ip", ResourceSubnet, ResourceNetworkInterface, CategoryNetwork:
		return m.deleteNetworkResource(ctx, resource)
	case ResourceSecurityGroup:
		return m.deleteSecurityResource(ctx, resource)
	case "keypair":
		return m.deleteKeyPairResource(ctx, resource)
	default:
		return ErrUnsupportedResourceType(resource.Type)
	}
}

// ResourceToDelete represents a resource marked for deletion.
type ResourceToDelete struct {
	Type         string // Normalized type for deletion handlers (e.g., "instance", "volume")
	StateType    string // Original type from state file (e.g., "compute_instance", "block_volume")
	ID           string
	Name         string
	Dependencies []string
	State        string
	Properties   map[string]interface{}
	Tags         map[string]string
	// FromState marks a resource discovered from the bloc state file, where the
	// bloc ownership has already been verified (getResourcesFromState). Resources
	// discovered from the cloud (e.g. --force supplement) are NOT bloc-verified at
	// discovery time and must pass belongsToTargetBloc before deletion.
	FromState bool

	// NameOnly marks a Proxmox guest that is the bloc's by its name alone.
	NameOnly bool
}

// TestFilterResources exposes filterResources for testing.
func (m *TeardownManager) TestFilterResources(resources []*ResourceToDelete) []*ResourceToDelete {
	return m.filterResources(resources)
}

// TestBelongsToTargetBloc exposes belongsToTargetBloc for testing.
func (m *TeardownManager) TestBelongsToTargetBloc(r *ResourceToDelete) bool {
	return m.belongsToTargetBloc(r)
}

// mergeResources adds cloud-discovered resources that are not already present
// (by ID) in the existing resource list. This prevents duplicates when
// supplementing state-based discovery with cloud-based discovery.
func mergeResources(existing, discovered []*ResourceToDelete) []*ResourceToDelete {
	seen := make(map[string]bool, len(existing))
	for _, r := range existing {
		if r.ID != "" {
			seen[r.ID] = true
		}
	}

	for _, r := range discovered {
		if r.ID != "" && !seen[r.ID] {
			existing = append(existing, r)
			seen[r.ID] = true
		}
	}

	return existing
}

// TestMergeResources exposes mergeResources for testing.
func TestMergeResources(existing, discovered []*ResourceToDelete) []*ResourceToDelete {
	return mergeResources(existing, discovered)
}

// DiscoverResourcesForTest exposes discoverResources for testing.
func (m *TeardownManager) DiscoverResourcesForTest(ctx context.Context) ([]*ResourceToDelete, error) {
	return m.discoverResources(ctx)
}

// PrepareResourcesForTest exposes prepareResourcesForDeletion for testing.
func (m *TeardownManager) PrepareResourcesForTest(ctx context.Context) ([]*ResourceToDelete, error) {
	return m.prepareResourcesForDeletion(ctx)
}

// TestPVEBlocGuestsGone exposes pveBlocGuestsGone for testing.
func TestPVEBlocGuestsGone(ctx context.Context, cfg *config.Config, log logger.Logger) (bool, error) {
	return pveBlocGuestsGone(ctx, cfg, log)
}

// acquireLockWithForce attempts to acquire state lock, using force if enabled.
func (m *TeardownManager) acquireLockWithForce() error {
	log := logger.Get()

	err := m.stateManager.Lock(m.options.BlocName)
	if err != nil {
		// If force flag is set, break the lock and retry
		if m.options.Force {
			log.Warn("State is locked, but --force flag is set. Breaking lock...")

			_ = m.stateManager.Unlock(m.options.BlocName) // Force unlock
			err = m.stateManager.Lock(m.options.BlocName)
		}

		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "\n💡 Hint: If the previous teardown was interrupted, use --force to break the lock:\n")
			_, _ = fmt.Fprintf(os.Stderr, "   ocfp --bloc %s teardown --force\n\n", m.options.BlocName)

			return fmt.Errorf("failed to acquire state lock: %w", err)
		}
	}

	return nil
}

// handleEmptyResources handles the case when no resources are found for deletion.
func (m *TeardownManager) handleEmptyResources() {
	log := logger.Get()
	log.Info("No resources found to delete")

	// In dry-run mode, still show a plan (even if empty) for clarity
	if m.options.DryRun {
		_, _ = fmt.Fprintf(os.Stdout, "\n📋 No resources found matching criteria for bloc '%s'\n", m.options.BlocName)
		if m.options.Bastion || m.options.SecurityGroups || m.options.Servers || m.options.Volumes || m.options.Snapshots || m.options.Buckets || m.options.Network {
			_, _ = fmt.Fprintf(os.Stdout, "   Mode: %s\n", m.options.Mode)
		}
	}
}

func (m *TeardownManager) prepareResourcesForDeletion(ctx context.Context) ([]*ResourceToDelete, error) {
	m.unattributed = nil
	m.unread = nil
	m.rule, m.ruleErr, m.leftByName = nil, nil, nil
	m.stranded, m.conflicted, m.parkers = nil, nil, nil
	m.unproven = nil
	m.kept, m.detached, m.holders, m.stayed = nil, nil, nil, nil
	m.unseen = nil

	resourcesToDelete, err := m.discoverResources(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to discover resources: %w", err)
	}

	m.findUnlabeledBalancers(ctx, resourcesToDelete)
	m.resolveArtifactsVMIDs(ctx, resourcesToDelete)
	resourcesToDelete = m.claimRecordedGuests(ctx, resourcesToDelete)
	// A run that wouldn't delete a guest has nothing to say about leaving it.
	m.leftByName = m.filterResources(m.leftByName)
	// A name given to --skip that also fits a stranded machine must not hide it
	// from a run that deletes the director.
	if !m.deletesGuestsAtLarge() {
		m.stranded = m.filterResources(m.stranded)
	}

	m.conflicted, m.unproven = m.filterResources(m.conflicted), m.filterResources(m.unproven)
	m.parkers = m.filterResources(m.parkers)

	if m.ruleErr != nil {
		return nil, m.ruleErr
	}

	resourcesToDelete = m.leaveKeptDisks(resourcesToDelete)

	if err = m.unreadError(); err != nil {
		return nil, err
	}

	m.unattributed = unplanned(m.filterResources(m.unattributed), resourcesToDelete)

	return m.sortResourcesForDeletion(resourcesToDelete), nil
}

// resolveArtifactsVMIDs rewrites each artifacts resource's ID to the guest's
// VMID. Bootstrap records the artifacts VM under its name rather than its VMID,
// so the row arrives carrying "<bloc>-artifacts" in both fields. Deleting a
// guest needs the VMID, and an operator reading a dry run needs to see which
// VMID teardown resolved before agreeing to delete it, so the lookup happens
// here rather than at delete time.
func (m *TeardownManager) resolveArtifactsVMIDs(ctx context.Context, resources []*ResourceToDelete) {
	log := logger.Get()

	compute := m.provider.ComputeManager()
	if compute == nil {
		return
	}

	for _, resource := range resources {
		if resource.Type != ResourceArtifacts || isNumericID(resource.ID) {
			continue
		}

		instances, err := listInstances(ctx, compute, map[string]string{"name": resource.Name})
		if err != nil {
			m.noteUnread("instances", err, ResourceArtifacts)

			continue
		}

		switch len(instances) {
		case 0:
			log.Infow("artifacts VM is already gone", "name", resource.Name)
		case 1:
			log.Infow("resolved the artifacts VMID", "name", resource.Name, "vmid", instances[0].ID)

			resource.ID = instances[0].ID
		default:
			log.Warnw("several guests share the artifacts VM name, leaving the recorded id in place",
				"name", resource.Name, "matches", len(instances))
		}
	}
}

// isNumericID reports whether an id is already a VMID rather than a name.
func isNumericID(id string) bool {
	if id == "" {
		return false
	}

	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}

// handleDeletionPlan shows the plan and, unless the run has to stop or nothing
// is to be asked, asks for a yes.
func (m *TeardownManager) handleDeletionPlan(sortedResources, dnsEntries []*ResourceToDelete, stop error, log logger.Logger) error {
	err := m.showDeletionPlan(sortedResources, dnsEntries)
	if err != nil {
		return fmt.Errorf("failed to show deletion plan: %w", err)
	}

	// A run that has to stop does so here, so that nothing of the bloc is gone,
	// its DNS included, when a person comes to deal with it.
	if stop != nil && !m.options.DryRun {
		return stop
	}

	// A plan can be there only to name what stays, with nothing to ask about.
	if !m.options.Force && !m.options.DryRun && len(sortedResources)+len(dnsEntries) > 0 {
		if !m.confirmDeletion(len(sortedResources), len(dnsEntries)) {
			log.Info("Teardown canceled by user")

			return ErrTeardownCanceled
		}
	}

	return nil
}

// executeResourceDeletion deletes the resources in order, and tries the ones
// that failed once more at the end. It returns how many it deleted and which
// ones it couldn't.
func (m *TeardownManager) executeResourceDeletion(ctx context.Context, sortedResources []*ResourceToDelete, log logger.Logger) (int, []*ResourceToDelete) {
	deletedCount := 0
	failedResources := []*ResourceToDelete{}

	_, _ = fmt.Fprintf(os.Stdout, "\n🗑️  Deleting %d resources...\n\n", len(sortedResources))

	for i, resource := range sortedResources {
		progress := fmt.Sprintf("[%d/%d]", i+1, len(sortedResources))
		_, _ = fmt.Fprintf(os.Stdout, "%s Deleting %s: %s (ID: %s)...\n", progress, resource.Type, resource.Name, resource.ID)
		log.Infow("Deleting resource", "type", resource.Type, "name", resource.Name, "progress", progress)

		err := m.deleteResourceWithRetry(ctx, resource, log)
		if err != nil {
			// Check if resource was skipped (not an actual error)
			if errors.Is(err, ErrResourceSkipped) {
				// Resource was skipped (e.g., non-empty bucket without --empty flag)
				// Warning already printed, just continue without counting as deleted or failed
				m.skipped = append(m.skipped, resource)

				continue
			}

			_, _ = fmt.Fprintf(os.Stderr, "  ✗ Failed to delete %s %s: %v\n", resource.Type, resource.Name, err)
			log.Errorw("Failed to delete resource", "type", resource.Type, "name", resource.Name, "error", err)
			failedResources = append(failedResources, resource)

			continue
		}

		_, _ = fmt.Fprintf(os.Stdout, "  ✓ Deleted %s: %s\n", resource.Type, resource.Name)
		deletedCount++

		m.updateStateAfterDeletion(resource, log)
	}

	// Retry failed resources that might have been blocked by dependencies
	if len(failedResources) > 0 {
		log.Infow("Retrying failed resources after initial deletion pass", "count", len(failedResources))
		_, _ = fmt.Fprintf(os.Stdout, "\n🔄 Retrying %d failed resources...\n\n", len(failedResources))

		var retryDeleted int

		retryDeleted, failedResources = m.retryFailedResources(ctx, failedResources, log)
		deletedCount += retryDeleted
	}

	return deletedCount, failedResources
}

// deleteResourceWithRetry attempts to delete a resource with exponential backoff for 409 conflicts.
func (m *TeardownManager) deleteResourceWithRetry(ctx context.Context, resource *ResourceToDelete, log logger.Logger) error {
	var lastErr error

	maxAttempts := MaxRetryAttempts
	retryDelay := InitialRetryDelay

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err := m.DeleteResource(ctx, resource)
		if err == nil {
			return nil
		}

		lastErr = err

		// A refusal over a kept disk is never read as "already deleted",
		// whatever the provider's error under it says.
		refused := errors.Is(err, errKeptDisk) || errors.Is(err, errKeptDiskStays) || errors.Is(err, errGuestUnseen) || errors.Is(err, errHeldForGuest) ||
			errors.Is(err, errGuestLocked) || errors.Is(err, errLockUnread)
		if errors.Is(err, errHeldForGuest) {
			return err
		}

		// Check if it's a 404 Not Found error (already deleted) - treat as success
		if !refused && cpi.IsNotFound(err) {
			log.Debugw("Resource not found (already deleted)", "resource", resource.Name, "type", resource.Type)

			return nil
		}

		// Check if it's a 409 Conflict error (resource in use)
		if !strings.Contains(err.Error(), ConflictErrorIndicator) {
			// Not a conflict error, don't retry
			return err
		}

		if attempt < maxAttempts {
			log.Debugw("Resource deletion failed with conflict, retrying",
				"resource", resource.Name,
				"type", resource.Type,
				"attempt", attempt,
				"max_attempts", maxAttempts,
				"retry_delay", retryDelay)

			_, _ = fmt.Fprintf(os.Stdout, "  ⏳ Resource in use, waiting %v before retry (attempt %d/%d)...\n",
				retryDelay, attempt, maxAttempts)

			time.Sleep(retryDelay)

			// Exponential backoff with maximum cap
			retryDelay *= RetryDelayMultiplier
			if retryDelay > MaxRetryDelay {
				retryDelay = MaxRetryDelay
			}
		}
	}

	return fmt.Errorf("failed after %d attempts: %w", maxAttempts, lastErr)
}

// retryFailedResources attempts to delete previously failed resources after other resources are deleted.
// It returns how many it deleted and which ones failed again.
func (m *TeardownManager) retryFailedResources(ctx context.Context, failedResources []*ResourceToDelete, log logger.Logger) (int, []*ResourceToDelete) {
	retryDeleted := 0
	stillFailed := []*ResourceToDelete{}

	for i, resource := range failedResources {
		progress := fmt.Sprintf("[%d/%d]", i+1, len(failedResources))
		_, _ = fmt.Fprintf(os.Stdout, "%s Retrying %s: %s (ID: %s)...\n", progress, resource.Type, resource.Name, resource.ID)
		log.Infow("Retrying resource deletion", "type", resource.Type, "name", resource.Name, "progress", progress)

		err := m.deleteResourceWithRetry(ctx, resource, log)
		if errors.Is(err, ErrResourceSkipped) {
			m.skipped = append(m.skipped, resource)

			continue
		}

		if err != nil {
			stillFailed = append(stillFailed, resource)

			_, _ = fmt.Fprintf(os.Stderr, "  ✗ Still failed to delete %s %s: %v\n", resource.Type, resource.Name, err)
			log.Errorw("Failed to delete resource on retry", "type", resource.Type, "name", resource.Name, "error", err)

			continue
		}

		_, _ = fmt.Fprintf(os.Stdout, "  ✓ Deleted %s: %s\n", resource.Type, resource.Name)
		retryDeleted++

		m.updateStateAfterDeletion(resource, log)
	}

	return retryDeleted, stillFailed
}

func (m *TeardownManager) updateStateAfterDeletion(resource *ResourceToDelete, log logger.Logger) {
	// Use StateType if available (resources from state), otherwise fall back to Type (resources from cloud)
	typeForRemoval := resource.Type
	if resource.StateType != "" {
		typeForRemoval = resource.StateType
	}

	err := m.stateManager.RemoveResource(typeForRemoval, resource.Name)
	if err != nil {
		// This can happen when resources are discovered from cloud but not in state
		// or when duplicate resources were filtered. It's informational, not an error.
		log.Debugw("Resource not found in state (may have been discovered from cloud)", "resource", resource.Name, "type", typeForRemoval)
	}

	err = m.stateManager.Save()
	if err != nil {
		log.Warnw("Failed to save state", "error", err)
	}
}

// discoverResources finds all resources that should be deleted.
func (m *TeardownManager) discoverResources(ctx context.Context) ([]*ResourceToDelete, error) {
	log := logger.Get()

	// Start with a small preallocation to reduce growth
	resources := make([]*ResourceToDelete, 0, InitialResourcesBufferSize)

	if m.options.Nuke {
		// Nuke mode: ask the cloud rather than the state file, still scoped to
		// the bloc's own guests and their storage.
		return m.discoverAllResources(ctx)
	}

	// Get resources from state first
	stateResources, err := m.getResourcesFromState()
	if err == nil && len(stateResources) > 0 {
		log.Infow("Found resources in state", "count", len(stateResources))
		resources = append(resources, stateResources...)

		// Discover subnets for any networks found in state (subnets not always in state)
		m.discoverSubnetsForNetworks(ctx, stateResources, &resources, log)

		// Discover network interfaces for any networks found in state (NICs not always in state)
		// This is critical to avoid 409 conflicts when deleting networks and security groups
		m.discoverNetworkInterfacesForNetworks(ctx, stateResources, &resources, log)

		// Force mode: also discover from cloud to catch orphaned resources
		// that exist in the cloud but were lost from state (e.g., bastion
		// removed from state by a previous failed teardown but not terminated)
		if m.options.Force {
			log.Info("Force mode: supplementing state with cloud discovery to find orphaned resources")

			cloudResources := m.discoverResourcesFromCloud(ctx)
			resources = mergeResources(resources, cloudResources)
		}
	} else {
		log.Info("No state found or state is empty, discovering from cloud")
		// Fallback: discover from cloud using tags
		cloudResources := m.discoverResourcesFromCloud(ctx)

		resources = append(resources, cloudResources...)
	}

	// Filter resources based on options
	return m.filterResources(resources), nil
}

// normalizeResourceType converts state file resource types to canonical handler types.
// This handles the mismatch between how resources are stored in state (e.g., "compute_instance")
// and how they're identified in the DeleteResource handler (e.g., "instance").
func normalizeResourceType(stateType string) string {
	typeMap := map[string]string{
		"compute_instance":      ResourceInstance,      // "compute_instance" -> "instance"
		"block_volume":          ResourceVolume,        // "block_volume" -> "volume"
		"ssh_key_pair":          "keypair",             // "ssh_key_pair" -> "keypair"
		"object_storage_bucket": ResourceBucket,        // "object_storage_bucket" -> "bucket"
		"public_ip":             ResourcePublicIP,      // Ensure consistency
		"floating_ip":           ResourceFloatingIP,    // Ensure consistency
		"security_group":        ResourceSecurityGroup, // Already matches but include for completeness
	}

	if normalized, ok := typeMap[stateType]; ok {
		return normalized
	}

	// Return as-is if no mapping exists (already canonical or unknown type)
	return stateType
}

// getResourcesFromState retrieves resources from the state file.
func (m *TeardownManager) getResourcesFromState() ([]*ResourceToDelete, error) {
	log := logger.Get()

	if m.stateManager.Current() == nil {
		return nil, ErrNoStateLoaded
	}

	resources := make([]*ResourceToDelete, 0, len(m.stateManager.Current().Resources))
	skippedCount := 0

	for key, resource := range m.stateManager.Current().Resources {
		parts := strings.SplitN(key, ".", ExpectedResourceKeyParts)
		if len(parts) != ExpectedResourceKeyParts {
			continue
		}

		// Normalize resource type from state format to canonical format
		resourceType := normalizeResourceType(parts[0])

		// Skip if resource type should be skipped
		if m.shouldSkipResourceType(resourceType) {
			continue
		}

		// SAFETY: Validate bloc name matches to prevent cross-bloc deletion
		// Only delete resources that belong to the current bloc
		if resource.Tags != nil {
			if blocTag, ok := resource.Tags["bloc"]; ok {
				if blocTag != m.options.BlocName {
					log.Debugw("Skipping resource from different bloc",
						"resource", parts[1],
						"resource_bloc", blocTag,
						"target_bloc", m.options.BlocName)

					skippedCount++

					continue
				}
			}
		}

		deps, _ := m.stateManager.GetDependencies(key)

		resources = append(resources, &ResourceToDelete{
			Type:         resourceType, // Normalized type for deletion handler
			StateType:    parts[0],     // Original type from state for RemoveResource()
			ID:           resource.ID,
			Name:         parts[1],
			Dependencies: deps,
			State:        resource.State,
			Properties:   resource.Properties,
			Tags:         resource.Tags,
			FromState:    true,
		})
	}

	if skippedCount > 0 {
		log.Infow("Skipped resources from other blocs for safety",
			"skipped_count", skippedCount,
			"target_bloc", m.options.BlocName)
	}

	return resources, nil
}

// discoverResourcesFromCloud discovers resources by querying the cloud provider.
func (m *TeardownManager) discoverResourcesFromCloud(ctx context.Context) []*ResourceToDelete {
	log := logger.Get()
	resources := make([]*ResourceToDelete, 0, CloudResourcesBufferSize)

	tagFilter := buildTagFilter(m.options.BlocName)

	// Discover compute resources
	m.discoverComputeResources(ctx, tagFilter, &resources, log)

	// Discover storage resources
	m.discoverStorageResources(ctx, tagFilter, &resources, log)

	// Discover network resources
	m.discoverNetworkResources(ctx, tagFilter, &resources, log)

	// Discover security resources
	m.discoverSecurityResources(ctx, tagFilter, &resources, log)

	return resources
}

func buildTagFilter(blocName string) map[string]string {
	return map[string]string{
		"managed-by": "ocfp",
		"bloc":       blocName,
	}
}

// extractSubnetProperties extracts CIDR and type from subnet resource properties.
func extractSubnetProperties(resource *ResourceToDelete) (string, string) {
	var cidr, subnetType string

	if resource.Properties != nil {
		if c, ok := resource.Properties["cidr"].(string); ok {
			cidr = c
		}

		if t, ok := resource.Properties["type"].(string); ok {
			subnetType = t
		}
	}

	return cidr, subnetType
}

// formatMetadataForDisplay formats metadata tags for display in tables.
// Returns a compact string representation: "key1=val1, key2=val2".
// formatMetadataForDisplay formats metadata tags for display in tables.
// Note: Requires strict metadata format with hyphenated keys (managed-by, created-at).
// Resources without proper metadata will not be displayed.
func formatMetadataForDisplay(tags map[string]string) string {
	if len(tags) == 0 {
		return "-"
	}

	// Order: bloc, managed-by, created-at for consistent display
	result := ""
	if bloc, ok := tags["bloc"]; ok {
		result += "bloc=" + bloc
	}

	if managedBy, ok := tags["managed-by"]; ok && managedBy != "" {
		if result != "" {
			result += ", "
		}

		result += "managed-by=" + managedBy
	}

	if createdAt, ok := tags["created-at"]; ok && createdAt != "" {
		if result != "" {
			result += ", "
		}

		result += "created-at=" + createdAt
	}

	if result == "" {
		return "-"
	}

	return result
}

func (m *TeardownManager) discoverComputeResources(ctx context.Context, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	compute := m.provider.ComputeManager()
	if compute == nil {
		return
	}

	// Discover instances. Proxmox can't match these tag keys and refuses
	// them, so it lists every VM, and the check below picks the bloc's own.
	listFilter := tagFilter
	if m.onPVE() {
		listFilter = nil
	}

	instances, err := listInstances(ctx, compute, listFilter)
	if err != nil {
		m.noteUnread("instances", err, ResourceInstance)
	} else {
		included := 0

		var rule *blocmark.Rule
		if m.onPVE() {
			rule = m.guestRule(instances)
		}

		for _, instance := range instances {
			// SAFETY: on PVE the listing is unfiltered and returns every VM in
			// the cluster — including other blocs' VMs and shared templates.
			// Only delete an instance we can positively attribute to the target
			// bloc (bloc tag or the OCFP "<bloc>-" name convention).
			candidate := &ResourceToDelete{
				Type: "instance",
				ID:   instance.ID,
				Name: instance.Name,
				Tags: instance.Tags,
			}
			if m.onPVE() {
				if !m.claimGuest(candidate, instance, rule) {
					continue
				}
			} else if !m.belongsToTargetBloc(candidate) {
				log.Warnw("Teardown safety: skipping cloud-discovered instance not attributable to target bloc",
					"name", instance.Name, "id", instance.ID, "bloc", m.options.BlocName)

				continue
			}

			*resources = append(*resources, candidate)
			included++
		}

		log.Infow("Discovered instances", "count", included, "total_listed", len(instances))
	}

	m.discoverKeyPairs(ctx, compute, tagFilter, resources, log)
}

func (m *TeardownManager) discoverKeyPairs(ctx context.Context, compute cpi.ComputeManager, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	keypairs, err := compute.ListKeyPairs(ctx)
	if err != nil {
		m.noteUnread("key pairs", err, resourceKeyPair)

		return
	}

	matchingKeypairs := 0

	for _, keypair := range keypairs {
		// EXCEPTION: Keypairs don't support tags/labels in most cloud providers.
		// Filter by name pattern instead: OCFP keypairs follow the pattern {bloc-name}-keypair.
		// This is the only resource type that uses name-based filtering instead of metadata filtering.
		if keypair.Name == blocKeyPairName(tagFilter["bloc"]) {
			*resources = append(*resources, &ResourceToDelete{
				Type:         resourceKeyPair,
				ID:           keypair.ID,
				Name:         keypair.Name,
				Dependencies: nil,
				State:        "",
				Properties:   nil,
			})
			matchingKeypairs++
		}
	}

	log.Infow("Discovered keypairs", "count", matchingKeypairs)
}

func (m *TeardownManager) discoverStorageResources(ctx context.Context, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	storage := m.provider.StorageManager()
	if storage == nil {
		return
	}

	// Discover volumes
	volumes, err := storage.ListVolumes(ctx, tagFilter)
	if err != nil {
		m.noteUnread("volumes", err, ResourceVolume)
	} else {
		included := 0

		for _, volume := range volumes {
			// SAFETY: PVE volumes are named by VMID (e.g. base-9001-disk-0,
			// vm-100-disk-0) and carry no bloc tag, and ListVolumes ignores the
			// tag filter — so the cluster's shared template disks would otherwise
			// be swept. Only delete a volume positively attributable to the target
			// bloc. The bloc's own VM disks are removed when their instance is
			// destroyed (PVE cascades disk deletion), not here.
			candidate := &ResourceToDelete{
				Type: ResourceVolume,
				ID:   volume.ID,
				Name: volume.Name,
				Tags: volume.Tags,
			}
			if !m.belongsToTargetBloc(candidate) {
				log.Warnw("Teardown safety: skipping cloud-discovered volume not attributable to target bloc",
					"name", volume.Name, "id", volume.ID, "bloc", m.options.BlocName)

				continue
			}

			*resources = append(*resources, candidate)
			included++
		}

		log.Infow("Discovered volumes", "count", included, "total_listed", len(volumes))
	}

	m.discoverSnapshots(ctx, storage, tagFilter, resources, log)

	// Discover buckets
	buckets, err := storage.ListBuckets(ctx)
	if err != nil {
		m.noteUnread("buckets", err, ResourceBucket)
	} else {
		configured := make([]string, 0, len(m.config.Buckets))
		for _, each := range m.config.Buckets {
			configured = append(configured, each.Name)
		}

		for _, bucket := range buckets {
			// Buckets carry no tag, so only the bloc's exact names count.
			if isBlocBucket(bucket.Name, m.config.Name, configured) {
				*resources = append(*resources, &ResourceToDelete{
					Type:         "bucket",
					ID:           bucket.Name,
					Name:         bucket.Name,
					Dependencies: nil,
					State:        "",
					Properties:   nil,
				})
			}
		}

		log.Infow("Discovered buckets", "count", len(buckets))
	}
}

func (m *TeardownManager) discoverSnapshots(ctx context.Context, storage cpi.StorageManager, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	// A Proxmox snapshot lives in its guest and goes with it, and Proxmox can
	// only list the snapshots of one guest at a time.
	if m.onPVE() {
		return
	}

	snapshots, err := storage.ListSnapshots(ctx, "", tagFilter)
	if err != nil {
		m.noteUnread("snapshots", err, ResourceSnapshot)

		return
	}

	included := 0

	for _, snapshot := range snapshots {
		candidate := &ResourceToDelete{
			Type: ResourceSnapshot,
			ID:   snapshot.ID,
			Name: snapshot.Name,
			Tags: snapshot.Tags,
		}
		if !m.belongsToTargetBloc(candidate) {
			log.Warnw("Teardown safety: skipping cloud-discovered snapshot not attributable to target bloc",
				"name", snapshot.Name, "id", snapshot.ID, "bloc", m.options.BlocName)

			continue
		}

		*resources = append(*resources, candidate)
		included++
	}

	log.Infow("Discovered snapshots", "count", included, "total_listed", len(snapshots))
}

func (m *TeardownManager) discoverNetworkResources(ctx context.Context, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	network := m.provider.NetworkManager()
	if network == nil {
		return
	}

	m.discoverNetworks(ctx, network, tagFilter, resources, log)
	m.discoverFloatingIPs(ctx, network, tagFilter, resources, log)

	if m.options.PublicIPs {
		m.discoverStackitPublicIPs(ctx, network, resources, log)
	}

	m.discoverNetworkInterfaces(ctx, network, tagFilter, resources, log)
	m.discoverLoadBalancers(ctx, network, tagFilter, resources, log)
}

func (m *TeardownManager) discoverNetworks(ctx context.Context, network cpi.NetworkManager, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	networks, err := network.ListNetworks(ctx, tagFilter)
	if err != nil {
		m.noteUnread("networks", err, CategoryNetwork)

		return
	}

	included := 0

	for _, net := range networks {
		// SAFETY: some providers (notably PVE) cannot tag networks, so
		// ListNetworks ignores the bloc tag filter and returns every network in
		// the cluster — including other blocs' SDN vnets and the host bridges
		// (vmbrN). Deleting those is catastrophic on shared infrastructure.
		// Only delete a cloud-discovered network we can positively attribute to
		// the target bloc (matching bloc tag, or the OCFP "<bloc>-" name
		// convention). The bloc's own untagged network, if any, is recovered
		// from state (getResourcesFromState), not here.
		candidate := &ResourceToDelete{
			Type: CategoryNetwork,
			ID:   net.ID,
			Name: net.Name,
			Tags: net.Tags,
		}
		if !m.belongsToTargetBloc(candidate) {
			log.Warnw("Teardown safety: skipping cloud-discovered network not attributable to target bloc",
				"name", net.Name, "id", net.ID, "bloc", m.options.BlocName)

			continue
		}

		*resources = append(*resources, candidate)

		m.discoverSubnetsForNetwork(ctx, network, net, resources, log)

		included++
	}

	log.Infow("Discovered networks", "count", included, "total_listed", len(networks))
}

func (m *TeardownManager) discoverSubnetsForNetwork(ctx context.Context, network cpi.NetworkManager, net *cpi.Network, resources *[]*ResourceToDelete, log logger.Logger) {
	subnets, err := network.ListSubnets(ctx, net.ID)
	if err != nil {
		if !cpi.IsNotFound(err) {
			m.noteUnread("subnets of network "+net.Name, err, ResourceSubnet)
		}

		return
	}

	for _, subnet := range subnets {
		*resources = append(*resources, &ResourceToDelete{
			Type:         ResourceSubnet,
			ID:           subnet.ID,
			Name:         subnet.Name,
			Dependencies: nil,
			State:        "",
			Properties: map[string]interface{}{
				"cidr":              subnet.CIDR,
				"type":              subnet.Type,
				"availability_zone": subnet.AvailabilityZone,
			},
		})
	}

	log.Infow("Discovered subnets for network", "network", net.Name, "count", len(subnets))
}

func (m *TeardownManager) discoverFloatingIPs(ctx context.Context, network cpi.NetworkManager, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	floatingIPs, err := network.ListFloatingIPs(ctx, tagFilter)
	if err != nil {
		m.noteUnread("floating IPs", err, ResourceFloatingIP)

		return
	}

	included := 0

	for _, fip := range floatingIPs {
		candidate := &ResourceToDelete{
			Type: ResourceFloatingIP,
			ID:   fip.ID,
			Name: fip.Address,
			Tags: fip.Tags,
		}
		// An address says nothing about whose it is, so only its tag counts.
		if !m.claimListed(candidate, false) {
			continue
		}

		*resources = append(*resources, candidate)
		included++
	}

	log.Infow("Discovered floating IPs", "count", included, "total_listed", len(floatingIPs))
}

func (m *TeardownManager) discoverLoadBalancers(ctx context.Context, network cpi.NetworkManager, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	lbs, err := network.ListLoadBalancers(ctx, tagFilter)
	if err != nil {
		m.noteUnread("load balancers", err, ResourceLoadBalancer)

		return
	}

	included := 0

	for _, lb := range lbs {
		candidate := &ResourceToDelete{
			Type: ResourceLoadBalancer,
			ID:   lb.ID,
			Name: lb.Name,
			Tags: pairedTags(lb.Tags),
		}
		if !m.claimListed(candidate, true) {
			continue
		}

		*resources = append(*resources, candidate)
		included++
	}

	log.Infow("Discovered load balancers", "count", included, "total_listed", len(lbs))
}

func (m *TeardownManager) discoverStackitPublicIPs(ctx context.Context, network cpi.NetworkManager, resources *[]*ResourceToDelete, log logger.Logger) {
	type stackitPublicIPLister interface {
		ListPublicIPsWithFilters(ctx context.Context, filters map[string]string) ([]*cpi.PublicIP, error)
	}

	stackitPublicIPList, ok := network.(stackitPublicIPLister)
	if !ok {
		return
	}

	filters := map[string]string{
		"label:managed-by": "ocfp",
		"label:bloc":       m.config.Name,
	}

	ips, err := stackitPublicIPList.ListPublicIPsWithFilters(ctx, filters)
	if err != nil {
		m.noteUnread("public IPs", err, ResourcePublicIP)

		return
	}

	included := 0

	for _, publicIP := range ips {
		candidate := &ResourceToDelete{
			Type:         ResourcePublicIP,
			ID:           publicIP.ID,
			Name:         publicIP.Address,
			Dependencies: nil,
			State:        "",
			Properties: map[string]interface{}{
				"job":   publicIP.Labels["job"],
				"index": publicIP.Labels["index"],
			},
			Tags: publicIP.Labels,
		}
		if !m.claimListed(candidate, false) {
			continue
		}

		// The floating IP listing returns the same address, and it is deleted once.
		*resources = append(withoutFloatingIP(*resources, candidate.ID), candidate)
		included++
	}

	log.Infow("Discovered public IPs", "count", included, "total_listed", len(ips))
}

func (m *TeardownManager) discoverNetworkInterfaces(ctx context.Context, network cpi.NetworkManager, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	// Type assertion to check if NetworkManager supports ListNetworkInterfaces
	type networkInterfaceLister interface {
		ListNetworkInterfaces(ctx context.Context, filters map[string]string) ([]*cpi.NetworkInterface, error)
	}

	niLister, ok := network.(networkInterfaceLister)
	if !ok {
		// Provider doesn't support network interface listing (e.g., AWS)
		log.Debug("Provider does not support network interface discovery")

		return
	}

	nics, err := niLister.ListNetworkInterfaces(ctx, tagFilter)
	if err != nil {
		m.noteUnread("network interfaces", err, ResourceNetworkInterface)

		return
	}

	networks := m.ownNetworks(*resources)
	included := 0

	for _, nic := range nics {
		candidate := nicCandidate(nic)
		if !m.claimNIC(candidate, networks[nic.NetworkID]) {
			continue
		}

		*resources = append(*resources, candidate)
		included++
	}

	log.Infow("Discovered network interfaces", "count", included, "total_listed", len(nics))
}

func (m *TeardownManager) discoverSubnetsForNetworks(ctx context.Context, stateResources []*ResourceToDelete, allResources *[]*ResourceToDelete, log logger.Logger) {
	network := m.provider.NetworkManager()
	if network == nil {
		return
	}

	// Build set of existing subnet IDs to prevent duplicates
	existingSubnetIDs := make(map[string]bool)

	for _, resource := range *allResources {
		if resource.Type == ResourceSubnet {
			existingSubnetIDs[resource.ID] = true
		}
	}

	// Find all network resources in state
	for _, resource := range stateResources {
		if resource.Type == CategoryNetwork {
			// Discover subnets for this network from the cloud
			subnets, err := network.ListSubnets(ctx, resource.ID)
			if err != nil {
				if !cpi.IsNotFound(err) {
					m.noteUnread("subnets of network "+resource.Name, err, ResourceSubnet)
				}

				continue
			}

			addedCount := 0

			for _, subnet := range subnets {
				// Skip if subnet is already in the resources list
				if existingSubnetIDs[subnet.ID] {
					continue
				}

				*allResources = append(*allResources, &ResourceToDelete{
					Type:         ResourceSubnet,
					ID:           subnet.ID,
					Name:         subnet.Name,
					Dependencies: nil,
					State:        "",
					Properties: map[string]interface{}{
						"cidr":              subnet.CIDR,
						"type":              subnet.Type,
						"availability_zone": subnet.AvailabilityZone,
					},
				})
				existingSubnetIDs[subnet.ID] = true
				addedCount++
			}

			if addedCount > 0 {
				log.Infow("Discovered subnets for network", "network", resource.Name, "count", addedCount)
			}
		}
	}
}

// discoverNetworkInterfacesForNetworks discovers and adds network interfaces for networks found in state.
// This is critical to avoid 409 conflicts when deleting networks and security groups, as orphaned NICs
// can block deletion even after their associated servers are deleted.
//
// NOTE: NICs may not have OCFP labels/tags (especially when created pre-attached to servers),
// so we discover them per-network without tag filtering, similar to subnet discovery.
// claimNIC then leaves another bloc's, and on an imported network the unlabeled ones.
//
//nolint:funlen // NIC discovery with deduplication and property mapping is inherently detailed
func (m *TeardownManager) discoverNetworkInterfacesForNetworks(ctx context.Context, stateResources []*ResourceToDelete, allResources *[]*ResourceToDelete, log logger.Logger) {
	network := m.provider.NetworkManager()
	if network == nil {
		return
	}

	// Type assertion to check if NetworkManager supports ListNetworkInterfaces
	type networkInterfaceLister interface {
		ListNetworkInterfaces(ctx context.Context, filters map[string]string) ([]*cpi.NetworkInterface, error)
	}

	niLister, ok := network.(networkInterfaceLister)
	if !ok {
		// Provider doesn't support network interface listing (e.g., AWS manages NICs with instances)
		log.Debug("Provider does not support network interface discovery")

		return
	}

	// Build set of existing NIC IDs to prevent duplicates
	existingNICIDs := make(map[string]bool)

	for _, resource := range *allResources {
		if resource.Type == ResourceNetworkInterface {
			existingNICIDs[resource.ID] = true
		}
	}

	// Find all network resources in state and discover their NICs
	// We don't use tag filters because NICs may not have OCFP labels (created pre-attached to servers)
	for _, resource := range stateResources {
		if resource.Type == CategoryNetwork {
			// Discover NICs for this network WITHOUT tag filtering
			// This ensures we catch orphaned NICs without labels
			nics, err := niLister.ListNetworkInterfaces(ctx, nil)
			if err != nil {
				m.noteUnread("network interfaces of network "+resource.Name, err, ResourceNetworkInterface)

				continue
			}

			addedCount := 0

			for _, nic := range nics {
				// Only include NICs that belong to this network
				if nic.NetworkID != resource.ID {
					continue
				}

				// Skip if NIC is already in the resources list
				if existingNICIDs[nic.ID] {
					continue
				}

				candidate := nicCandidate(nic)
				if !m.claimNIC(candidate, !m.isImportedNetworkResource(resource)) {
					continue
				}

				*allResources = append(*allResources, candidate)
				existingNICIDs[nic.ID] = true
				addedCount++
			}

			if addedCount > 0 {
				log.Infow("Discovered network interfaces for network", "network", resource.Name, "count", addedCount)
			}
		}
	}
}

func (m *TeardownManager) discoverSecurityResources(ctx context.Context, tagFilter map[string]string, resources *[]*ResourceToDelete, log logger.Logger) {
	security := m.provider.SecurityManager()
	if security == nil {
		return
	}

	secGroups, err := security.ListSecurityGroups(ctx, tagFilter)
	if err != nil {
		m.noteUnread("security groups", err, ResourceSecurityGroup)

		return
	}

	filteredCount := 0

	for _, secGroup := range secGroups {
		// Exclude the 'default' security group - it's provider-managed and cannot be deleted
		if secGroup.Name == "default" {
			log.Debugw("Skipping default security group", "id", secGroup.ID, "name", secGroup.Name)

			continue
		}

		// Skip load balancer-managed security groups - they are automatically deleted with the LB
		// STACKIT creates these with names like: loadbalancer/load-balancer-name/backend
		if strings.HasPrefix(secGroup.Name, "loadbalancer/") {
			log.Debugw("Skipping load balancer-managed security group", "id", secGroup.ID, "name", secGroup.Name)

			continue
		}

		candidate := &ResourceToDelete{
			Type: ResourceSecurityGroup,
			ID:   secGroup.ID,
			Name: secGroup.Name,
			Tags: secGroup.Tags,
		}

		// SAFETY: like networks, security groups can be returned cluster-wide by
		// providers that don't honor the tag filter. Only delete one positively
		// attributable to the target bloc (bloc tag or "<bloc>-" name), so a
		// --force teardown never removes another bloc's security groups.
		if !m.belongsToTargetBloc(candidate) {
			log.Warnw("Teardown safety: skipping cloud-discovered security group not attributable to target bloc",
				"name", secGroup.Name, "id", secGroup.ID, "bloc", m.options.BlocName)

			continue
		}

		*resources = append(*resources, candidate)
		filteredCount++
	}

	log.Infow("Discovered security groups", "count", filteredCount, "total", len(secGroups))
}

// discoverAllResources finds every resource belonging to the bloc (nuke mode).
// Nuke skips the state file and asks the cloud directly, which is the point of
// the flag: it catches resources a failed teardown dropped from state. It does
// not skip the bloc scope. Every candidate is identified by the bloc's own
// names and VMIDs, never by a storage path, a band, or an apparent lack of an
// owner.
func (m *TeardownManager) discoverAllResources(ctx context.Context) ([]*ResourceToDelete, error) {
	log := logger.Get()
	log.Warnw("NUKE MODE: discovering every resource belonging to the bloc", "bloc", m.options.BlocName)

	guests := m.discoverNukeGuests(ctx)

	resources := make([]*ResourceToDelete, 0, NukeModeResourcesBufferSize)
	resources = append(resources, guests...)
	resources = append(resources, m.discoverNukeVolumes(ctx, guests)...)
	resources = append(resources, m.discoverNukeNetworks()...)
	m.left = m.findNukeLeftovers(ctx)

	log.Warnw("NUKE MODE: found resources", "count", len(resources), "guests", len(guests))

	return m.filterResources(resources), nil
}

// discoverNukeGuests returns the QEMU guests that belong to the bloc, across
// every node the provider reports. Nuke mode is still bloc-scoped: a guest
// named for another bloc is another team's machine, and a shared cluster is the
// normal case rather than the exception. ListInstances already leaves templates
// out of its result, so a template is never a deletion candidate here.
func (m *TeardownManager) discoverNukeGuests(ctx context.Context) []*ResourceToDelete {
	log := logger.Get()

	compute := m.provider.ComputeManager()
	if compute == nil {
		return nil
	}

	instances, err := listInstances(ctx, compute, nil)
	if err != nil {
		// The volumes in scope are the ones these guests use, so without the
		// guests no volume can be found either.
		m.noteUnread("instances", err, ResourceInstance, ResourceVolume)

		return nil
	}

	guests := make([]*ResourceToDelete, 0, len(instances))

	var rule *blocmark.Rule
	if m.onPVE() {
		rule = m.guestRule(instances)
	}

	for _, instance := range instances {
		guest := &ResourceToDelete{
			Type:         ResourceInstance,
			ID:           instance.ID,
			Name:         instance.Name,
			Dependencies: nil,
			State:        string(instance.State),
			Properties:   map[string]interface{}{"node": instance.AvailabilityZone},
			Tags:         instance.Tags,
		}

		if m.onPVE() {
			if !m.claimGuest(guest, instance, rule) {
				continue
			}
		} else if !belongsToBlocByName(instance.Name, m.options.BlocName) {
			log.Debugw("NUKE MODE: skipping guest outside the bloc", "name", instance.Name, "id", instance.ID)

			continue
		}

		guests = append(guests, guest)
	}

	return guests
}

// nukeStorageScope records which storages the bloc's guests actually use, and
// on which node each of those storages was seen.
type nukeStorageScope struct {
	// vmids holds the VMIDs of the guests nuke is about to delete.
	vmids map[string]bool

	// nodeStorages maps a cluster node to the storages the bloc's guests use
	// on it.
	nodeStorages map[string]map[string]bool
}

// buildNukeStorageScope reads each guest's config to learn which storages it
// uses. Nothing here guesses: the storages come from the guests' own disks, so
// a pool no bloc guest ever touched is never even listed.
func (m *TeardownManager) buildNukeStorageScope(ctx context.Context, guests []*ResourceToDelete) nukeStorageScope {
	scope := nukeStorageScope{
		vmids:        make(map[string]bool, len(guests)),
		nodeStorages: make(map[string]map[string]bool, len(guests)),
	}

	compute := m.provider.ComputeManager()
	if compute == nil {
		return scope
	}

	for _, guest := range guests {
		scope.vmids[guest.ID] = true

		instance, err := compute.GetInstance(m.expectGuest(ctx, guest), guest.ID)
		if err != nil {
			if !cpi.IsNotFound(err) {
				m.noteUnread("guest config of "+guest.Name, err, ResourceVolume)
			}

			continue
		}

		node := instance.AvailabilityZone
		if scope.nodeStorages[node] == nil {
			scope.nodeStorages[node] = make(map[string]bool, len(instance.Volumes))
		}

		for _, volID := range instance.Volumes {
			if storage := storageFromVolID(volID); storage != "" {
				scope.nodeStorages[node][storage] = true
			}
		}
	}

	return scope
}

// discoverNukeVolumes returns the volumes attributable to the guests nuke is
// deleting. A volume qualifies when PVE names one of those guests as its owner,
// or when its volid carries one of their VMIDs. Everything else on the pool is
// left alone, however abandoned it looks: an unattributed volume on a shared
// cluster belongs to somebody, and teardown is not the code that gets to guess
// whose.
func (m *TeardownManager) discoverNukeVolumes(ctx context.Context, guests []*ResourceToDelete) []*ResourceToDelete {
	storage := m.provider.StorageManager()
	if storage == nil || len(guests) == 0 {
		return nil
	}

	scope := m.buildNukeStorageScope(ctx, guests)

	var (
		volumes []*ResourceToDelete
		seen    = make(map[string]bool)
	)

	for node, storages := range scope.nodeStorages {
		for pool := range storages {
			listed, err := storage.ListVolumes(ctx, map[string]string{"node": node, "storage": pool})
			if err != nil {
				m.noteUnread("volumes in storage "+pool+" on node "+node, err, ResourceVolume)

				continue
			}

			for _, volume := range listed {
				if seen[volume.ID] || !volumeBelongsToVMIDs(volume, scope.vmids) {
					continue
				}

				seen[volume.ID] = true

				volumes = append(volumes, &ResourceToDelete{
					Type:         ResourceVolume,
					ID:           volume.ID,
					Name:         volume.Name,
					Dependencies: nil,
					State:        string(volume.State),
					Properties:   map[string]interface{}{"node": node, "storage": pool},
					Tags:         volume.Tags,
				})
			}
		}
	}

	return volumes
}

// discoverNukeNetworks returns the network and subnet resources the bloc's own
// state file records. Nuke never enumerates the cluster's networks: an SDN vnet,
// subnet, or zone that bootstrap did not record is not ours to delete, and on a
// shared cluster deleting one would cut off somebody else's guests. Bridge mode
// stays a no-op either way, because DeleteNetwork refuses to remove a host
// bridge it cannot prove it created.
func (m *TeardownManager) discoverNukeNetworks() []*ResourceToDelete {
	log := logger.Get()

	stateResources, err := m.getResourcesFromState()
	if err != nil {
		log.Warnw("NUKE MODE: cannot read state, no networks are in scope", "error", err)

		return nil
	}

	networks := make([]*ResourceToDelete, 0, len(stateResources))

	for _, resource := range stateResources {
		if resource.Type == CategoryNetwork || resource.Type == ResourceSubnet {
			networks = append(networks, resource)
		}
	}

	return networks
}

// storageFromVolID returns the storage pool of a PVE volid. A volid is
// "<storage>:<path>", and the path may itself contain colons, so only the first
// separator counts.
func storageFromVolID(volID string) string {
	storage, _, found := strings.Cut(volID, ":")
	if !found {
		return ""
	}

	return strings.TrimSpace(storage)
}

// volumeBelongsToVMIDs reports whether a volume is attributable to one of the
// given guests. PVE's own owner field settles it when present. Failing that the
// volid has to carry the VMID the way PVE names guest disks, as "vm-<vmid>-" on
// block storage, "base-<vmid>-" for a template's disks, or a "<vmid>/" path
// segment on file-backed storage. A volume matching none of these is not ours.
func volumeBelongsToVMIDs(volume *cpi.Volume, vmids map[string]bool) bool {
	if volume == nil || len(vmids) == 0 {
		return false
	}

	if volume.AttachedTo != "" {
		return vmids[volume.AttachedTo]
	}

	for vmid := range vmids {
		if vmid == "" {
			continue
		}

		if strings.Contains(volume.ID, "vm-"+vmid+"-") ||
			strings.Contains(volume.ID, "base-"+vmid+"-") ||
			strings.Contains(volume.ID, ":"+vmid+"/") ||
			strings.Contains(volume.ID, "/"+vmid+"/") {
			return true
		}
	}

	return false
}

// isSelectiveModeActive checks if any selective resource type flags are set.
func (m *TeardownManager) isSelectiveModeActive() bool {
	return m.options.Bastion || m.options.Servers || m.options.Volumes ||
		m.options.Snapshots || m.options.Buckets || m.options.SecurityGroups || m.options.Network || m.options.KeyPairs || m.options.PublicIPs
}

// shouldIncludeResource checks if a resource should be included based on all filters.
func (m *TeardownManager) shouldIncludeResource(resource *ResourceToDelete, bastionName string) bool {
	if m.isImportedNetworkResource(resource) {
		return false
	}

	selectiveModeActive := m.isSelectiveModeActive()

	if selectiveModeActive {
		// In selective mode, only include resources of the specified types
		// Check if this is the bastion instance and bastion flag is set
		isBastionResource := resource.Type == "instance" && resource.Name == bastionName && m.options.Bastion

		// Check if resource matches other selective flags
		matchesOtherFlags := m.shouldIncludeResourceInSelectiveMode(resource)

		// Include resource if it matches bastion flag OR other selective flags
		if !isBastionResource && !matchesOtherFlags {
			return false
		}
	}

	// Skip resources matching a --skip directive, by resource type/category OR
	// by name role (e.g. "--skip artifacts" must protect the artifacts VM even
	// when cloud discovery types it as a generic "instance").
	if m.shouldSkipResource(resource) {
		return false
	}

	// In selective mode, skip floating/public IPs unless explicitly requested
	// In "delete all" mode (no flags), include all resources
	if selectiveModeActive {
		if resource.Type == ResourceFloatingIP && !m.options.PublicIPs {
			return false
		}

		if resource.Type == ResourcePublicIP && !m.options.PublicIPs {
			return false
		}
	}

	return true
}

func (m *TeardownManager) filterResources(resources []*ResourceToDelete) []*ResourceToDelete {
	filtered := make([]*ResourceToDelete, 0, len(resources))

	bastionName := m.options.BlocName + "-bastion"

	for _, resource := range resources {
		if m.shouldIncludeResource(resource, bastionName) {
			filtered = append(filtered, resource)
		}
	}

	return filtered
}

// shouldIncludeResourceInSelectiveMode checks if a resource should be included when selective flags are set.
func (m *TeardownManager) shouldIncludeResourceInSelectiveMode(resource *ResourceToDelete) bool {
	switch resource.Type {
	case "instance":
		return m.options.Servers
	case ResourceVolume:
		return m.options.Volumes
	case ResourceSnapshot:
		return m.options.Snapshots
	case ResourceBucket:
		return m.options.Buckets
	case ResourceSecurityGroup:
		return m.options.SecurityGroups
	case CategoryNetwork, ResourceSubnet, "router":
		return m.options.Network
	case "keypair":
		return m.options.KeyPairs || m.options.Servers
	default:
		// For other resource types (like floating_ips), include them based on related flags
		// Floating/public IPs require explicit --public-ips flag
		if resource.Type == ResourceFloatingIP || resource.Type == ResourcePublicIP {
			return m.options.PublicIPs
		}
		// Load balancers are network-related
		if resource.Type == "loadbalancer" {
			return m.options.Network
		}

		return false
	}
}

// shouldSkipResourceType checks if a resource type should be skipped.
func (m *TeardownManager) shouldSkipResourceType(resourceType string) bool {
	for _, skip := range m.options.Skip {
		if skip == resourceType {
			return true
		}
		// Support skipping by category
		if (skip == "storage" && (resourceType == ResourceVolume || resourceType == ResourceSnapshot || resourceType == ResourceBucket)) ||
			(skip == CategoryNetwork && (resourceType == CategoryNetwork || resourceType == ResourceSubnet || resourceType == "router")) ||
			(skip == "security" && (resourceType == ResourceSecurityGroup)) {
			return true
		}
	}

	return false
}

// shouldSkipResource reports whether a resource matches any --skip directive,
// either by resource type/category (shouldSkipResourceType) or by a name role
// token. The name-role form lets "--skip artifacts" protect the artifacts VM
// (named "<bloc>-artifacts") even when cloud discovery classifies it as a
// generic "instance" rather than its state type "artifacts" — the exact gap
// that previously let --force teardown delete the retained artifacts VM.
func (m *TeardownManager) shouldSkipResource(r *ResourceToDelete) bool {
	if m.shouldSkipResourceType(r.Type) {
		return true
	}

	for _, skip := range m.options.Skip {
		// Type/category skips are handled above; do not also treat them as name
		// tokens (which could match unrelated resource names).
		if skip == "" || isKnownResourceTypeOrCategory(skip) {
			continue
		}

		// Role/name-token skip: protect "<bloc>-<token>" and any "*-<token>*"
		// resource (covers the VM, its security group, volumes, etc.).
		if r.Name == m.options.BlocName+"-"+skip || strings.Contains(r.Name, "-"+skip) {
			return true
		}
	}

	return false
}

// isKnownResourceTypeOrCategory reports whether a --skip value names a resource
// type or category handled by shouldSkipResourceType, rather than a name role.
func isKnownResourceTypeOrCategory(skip string) bool {
	switch skip {
	case ResourceInstance, ResourceInstances, ResourceVolume, ResourceSnapshot,
		ResourceBucket, ResourceSecurityGroup, ResourceSubnet,
		ResourceNetworkInterface, ResourceFloatingIP, ResourcePublicIP,
		ResourceLoadBalancer, ResourceRouter, ResourceRouters, CategoryNetwork,
		"storage", "security", "keypair", "keys":
		return true
	default:
		return false
	}
}

// belongsToTargetBloc reports whether a resource can be positively attributed to
// the teardown's target bloc. It is the last line of defense against deleting
// resources that belong to another bloc or to shared host infrastructure.
//
// A resource qualifies when ANY of the following hold:
//   - it was discovered from the bloc state file (already bloc-verified), or
//   - it carries a bloc tag equal to the target bloc, or
//   - its name equals the bloc name or is prefixed with "<bloc>-" (the OCFP
//     naming convention for bloc-owned resources, e.g. "<bloc>-bastion").
//
// Resources without tags and without the bloc-name prefix (e.g. PVE SDN vnets
// "lvnetNNN" belonging to other blocs, or host bridges "vmbrN") do NOT qualify
// and are excluded. Nuke mode bypasses this gate (it does not call
// filterResources) — that is the explicit, --force-gated "delete everything"
// escape hatch.
func (m *TeardownManager) belongsToTargetBloc(r *ResourceToDelete) bool {
	if r.FromState {
		return true
	}

	bloc := m.options.BlocName
	if bloc == "" {
		return false
	}

	if r.Tags != nil {
		if b, ok := r.Tags["bloc"]; ok {
			return b == bloc
		}
	}

	// A name counts only when no longer bloc name fits it, because bloc "lab"
	// would otherwise take what is named for bloc "lab-two".
	if m.onPVE() && m.rule != nil {
		return m.rule.NamedFor(r.Name)
	}

	return blocmark.NamedFor(r.Name, bloc, m.options.KnownBlocs)
}

// sortResourcesForDeletion sorts resources in the correct order for deletion.
// Order is the reverse of bootstrap creation order.
// CRITICAL: Instances/NICs must be deleted before security groups to avoid 409 conflicts.
func (m *TeardownManager) sortResourcesForDeletion(resources []*ResourceToDelete) []*ResourceToDelete {
	// Define deletion order (dependency-aware, optimized to prevent 409 conflicts)
	order := map[string]int{
		"loadbalancer":           LoadBalancerPriority,     // 1: Delete load balancers first
		"instance":               InstancePriority,         // 2: Delete instances early (releases volumes, NICs, SGs)
		ResourceArtifacts:        InstancePriority,         // 2: The artifacts VM is a guest like any other
		ResourceNetworkInterface: NetworkInterfacePriority, // 3: Delete network interfaces (after instances detached)
		"bucket":                 BucketPriority,           // 4: Delete buckets
		ResourceSnapshot:         SnapshotPriority,         // 5: Delete snapshots before volumes
		ResourceVolume:           VolumePriority,           // 6: Delete volumes (after instances released them)
		"keypair":                KeyPairPriority,          // 7: Delete key pairs
		ResourceFloatingIP:       FloatingIPPriority,       // 8: Delete floating IPs
		ResourcePublicIP:         FloatingIPPriority,       // 8: Delete public IPs
		ResourceSecurityGroup:    SecurityGroupPriority,    // 9: Delete security groups (after NICs removed)
		ResourceSubnet:           SubnetRouterPriority,     // 10: Delete subnets
		"router":                 SubnetRouterPriority,     // 10: Delete routers
		CategoryNetwork:          NetworkPriority,          // 11: Delete networks last
	}

	sort.Slice(resources, func(first, second int) bool {
		orderI := order[resources[first].Type]

		orderJ := order[resources[second].Type]
		if orderI == orderJ {
			// Same order, sort by name
			return resources[first].Name < resources[second].Name
		}

		return orderI < orderJ
	})

	return resources
}

// groupResourcesByType groups resources by their type for deletion plan.
func groupResourcesByType(resources []*ResourceToDelete) (map[string][]*ResourceToDelete, []string) {
	typeGroups := make(map[string][]*ResourceToDelete)
	types := []string{}

	for _, r := range resources {
		if _, ok := typeGroups[r.Type]; !ok {
			types = append(types, r.Type)
		}

		typeGroups[r.Type] = append(typeGroups[r.Type], r)
	}

	sort.Strings(types)

	return typeGroups, types
}

// buildResourceSection builds a table section for a specific resource type.
func buildResourceSection(typ string, resources []*ResourceToDelete) ui.Section {
	sort.Slice(resources, func(i, j int) bool { return resources[i].Name < resources[j].Name })

	// Use different headers for subnets to include CIDR and Type
	var headers []string
	if typ == ResourceSubnet {
		headers = []string{"NAME", "ID", "CIDR", "TYPE", "STATE", "METADATA"}
	} else {
		headers = []string{"NAME", "ID", "STATE", "METADATA"}
	}

	rows := make([][]string, 0, len(resources))
	for _, resource := range resources {
		state := resource.State
		metadata := formatMetadataForDisplay(resource.Tags)

		// Include CIDR and Type for subnets
		if typ == ResourceSubnet {
			cidr, subnetType := extractSubnetProperties(resource)
			rows = append(rows, []string{resource.Name, resource.ID, cidr, subnetType, state, metadata})
		} else {
			rows = append(rows, []string{resource.Name, resource.ID, state, metadata})
		}
	}

	return ui.Section{
		Title:   fmt.Sprintf("%s (%d)", strings.ToUpper(typ), len(resources)),
		Headers: headers,
		Rows:    rows,
	}
}

// showDeletionPlan displays what will be deleted.
func (m *TeardownManager) showDeletionPlan(resources, dnsEntries []*ResourceToDelete) error {
	typeGroups, types := groupResourcesByType(resources)

	// Build plan table
	title := fmt.Sprintf("Teardown Plan for bloc '%s' (%s)", m.options.BlocName, m.options.Mode)
	if m.options.DryRun {
		title = "DRY RUN — " + title
	}

	summary := fmt.Sprintf("Delete %d resources across %d types", len(resources), len(types))
	planTable := &ui.Table{
		Title:    title,
		Summary:  summary,
		Sections: nil,
	}

	for _, typ := range types {
		section := buildResourceSection(typ, typeGroups[typ])
		planTable.Sections = append(planTable.Sections, section)
	}

	var byName []*ResourceToDelete

	for _, resource := range resources {
		if resource.NameOnly {
			byName = append(byName, resource)
		}
	}

	if len(byName) > 0 {
		planTable.Sections = append(planTable.Sections, byNameSection("Counted only by name, and deleted with the rest", byName))
	}

	if len(m.leftByName) > 0 {
		planTable.Sections = append(planTable.Sections, byNameSection("Left by --force, counted only by name", m.leftByName))
	}

	if len(m.stranded) > 0 {
		planTable.Sections = append(planTable.Sections,
			byNameSection("Run by this bloc's director for another bloc", m.stranded))
	}

	if len(m.unproven) > 0 {
		planTable.Sections = append(planTable.Sections,
			byNameSection("Left, because they name this bloc's director and no deployment", m.unproven))
	}

	if len(m.conflicted) > 0 {
		planTable.Sections = append(planTable.Sections, byNameSection("Left, because their tags disagree", m.conflicted))
	}

	if len(m.offline) > 0 {
		planTable.Sections = append(planTable.Sections, m.offlineSection())
	}

	if len(m.locked) > 0 {
		planTable.Sections = append(planTable.Sections, m.lockedSection())
	}

	if len(dnsEntries) > 0 {
		planTable.Sections = append(planTable.Sections, dnsSection(dnsEntries))
	}

	if m.options.Nuke {
		planTable.Sections = append(planTable.Sections, m.leftInPlaceSection())
	}

	if len(m.kept) > 0 {
		planTable.Sections = append(planTable.Sections, m.keptSection())
	}

	if len(m.options.Skip) > 0 {
		planTable.Sections = append(planTable.Sections, ui.Section{
			Title:   "Skipped",
			Headers: []string{"TYPES"},
			Rows:    [][]string{{strings.Join(m.options.Skip, ", ")}},
		})
	}

	format := strings.ToLower(strings.TrimSpace(m.options.Output))
	if format == "" {
		format = OutputTable
	}

	err := ui.Render(planTable, format)
	if err != nil {
		return fmt.Errorf("failed to render teardown plan: %w", err)
	}

	return nil
}

// confirmDeletion asks user for confirmation.
func (m *TeardownManager) confirmDeletion(resourceCount, dnsCount int) bool {
	atCloudflare := ""
	if dnsCount > 0 {
		atCloudflare = fmt.Sprintf(", and the %d entries at Cloudflare that the plan names", dnsCount)
	}

	// Include bloc name in confirmation for safety
	confirmMsg := fmt.Sprintf("\nThis will permanently delete %d resources from bloc '%s'%s. Continue? [y/N]: ",
		resourceCount, m.options.BlocName, atCloudflare)

	_, err := fmt.Fprint(os.Stdout, confirmMsg)
	if err != nil {
		logger.Get().Error(fmt.Sprintf("Failed to write confirmation prompt: %v", err))

		return false
	}

	var response string

	_, _ = fmt.Scanln(&response)

	return strings.HasPrefix(strings.ToLower(response), "y")
}

func (m *TeardownManager) deleteComputeResource(ctx context.Context, resource *ResourceToDelete) error {
	compute := m.provider.ComputeManager()
	if compute == nil {
		return ErrProviderDoesNotSupportComputeMgmt
	}

	// The guest is read again before anything happens to it, because the
	// listing is old by now and a VMID can be given out again.
	if gone, err := m.recheckGuest(ctx, compute, resource); err != nil || gone {
		return err
	}

	if err := m.refuseLockedGuest(ctx, compute, resource); err != nil {
		return err
	}

	// Detach any disk recorded as preserved BEFORE destroying the guest.
	// PVE's DeleteInstance purges with purge=true, which destroys every disk
	// the VM config still references, so a data disk left attached dies with
	// the machine it was meant to outlive.
	if err := m.detachPreservedVolumes(ctx, compute, resource); err != nil {
		return err
	}

	if gone, err := m.recheckGuest(ctx, compute, resource); err != nil || gone {
		return err
	}

	if err := m.refuseUnknownDisk(ctx, resource); err != nil {
		return err
	}

	if err := m.refuseLockedGuest(ctx, compute, resource); err != nil {
		return err
	}

	err := deleteGuest(m.expectGuest(ctx, resource), compute, resource)
	if err == nil {
		return nil
	}

	gone, goneErr := m.guestIsGone(ctx, compute, resource)

	switch {
	case gone:
		logger.Get().Infow("Guest was already gone", "name", resource.Name, "id", resource.ID, "error", err)

		return nil
	case goneErr != nil:
		return fmt.Errorf("%w: %w", goneErr, err)
	}

	return err
}

// expectGuest tells the provider which VM the resource's ID means, so it can
// follow the bloc's own VM to another node and leaves any other alone.
func (m *TeardownManager) expectGuest(ctx context.Context, resource *ResourceToDelete) context.Context {
	return cpi.ExpectGuest(ctx, cpi.ExpectedGuest{Name: resource.Name, Bloc: m.options.BlocName})
}

// deleteGuest clears a guest's protection and deletes it.
func deleteGuest(ctx context.Context, compute cpi.ComputeManager, resource *ResourceToDelete) error {
	// Only this authorized deletion path clears protection, after preserved
	// disks are safely detached. Ordinary DeleteInstance retains its guard.
	if optioner, ok := compute.(interface {
		EnsureGuestOptions(ctx context.Context, id string, opts cpi.GuestOptions) error
	}); ok {
		if err := optioner.EnsureGuestOptions(ctx, resource.ID, cpi.GuestOptions{Protected: false}); err != nil {
			if cpi.IsNotFound(err) {
				return nil
			}

			return fmt.Errorf("refusing to delete %s: cannot clear guest protection: %w", resource.ID, err)
		}
	}

	err := compute.DeleteInstance(ctx, resource.ID)
	if err != nil {
		// If resource doesn't exist, that's success (already deleted)
		if cpi.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to delete instance %s: %w", resource.ID, err)
	}

	return nil
}

func (m *TeardownManager) deleteStorageResource(ctx context.Context, resource *ResourceToDelete) error {
	storage := m.provider.StorageManager()
	if storage == nil {
		return ErrProviderDoesNotSupportStorageMgmt
	}

	switch resource.Type {
	case ResourceVolume:
		if err := m.refuseKeptDisk(resource.ID); err != nil {
			return err
		}

		if err := m.refuseUnknownVolume(ctx, resource.ID); err != nil {
			return err
		}

		err := storage.DeleteVolume(ctx, resource.ID)
		if err != nil {
			// If resource doesn't exist, that's success (already deleted)
			if cpi.IsNotFound(err) {
				return nil
			}

			return fmt.Errorf("failed to delete volume %s: %w", resource.ID, err)
		}

		return nil
	case ResourceSnapshot:
		err := storage.DeleteSnapshot(ctx, resource.ID)
		if err != nil {
			// If resource doesn't exist, that's success (already deleted)
			if cpi.IsNotFound(err) {
				return nil
			}

			return fmt.Errorf("failed to delete snapshot %s: %w", resource.ID, err)
		}

		return nil
	case "bucket":
		return m.deleteBucket(ctx, storage, resource)
	case "credentials_group":
		return m.deleteCredentialsGroup(ctx, storage, resource)
	default:
		return ErrUnsupportedStorageResourceType(resource.Type)
	}
}

func (m *TeardownManager) deleteBucket(ctx context.Context, storage cpi.StorageManager, resource *ResourceToDelete) error {
	log := logger.Get()

	// Check if bucket is empty
	isEmpty, err := storage.IsBucketEmpty(ctx, resource.ID)
	if err != nil {
		// If we can't check, treat as non-empty for safety
		log.Warnw("Failed to check if bucket is empty", "bucket", resource.ID, "error", err)

		isEmpty = false
	}

	// If bucket is not empty and --empty flag is not set, skip deletion
	if !isEmpty && !m.options.Empty {
		_, _ = fmt.Fprintf(os.Stderr, "  ⚠️  Bucket %s is not empty, skipped. Use --empty to empty and delete.\n", resource.Name)
		log.Infow("Skipping non-empty bucket deletion", "bucket", resource.ID, "name", resource.Name)

		return ErrResourceSkipped
	}

	// If bucket is not empty but --empty flag is set, empty it first
	if !isEmpty && m.options.Empty {
		log.Infow("Emptying bucket before deletion", "bucket", resource.ID, "name", resource.Name)
		_, _ = fmt.Fprintf(os.Stdout, "  🗑️  Emptying bucket %s before deletion...\n", resource.Name)

		err := storage.EmptyBucket(ctx, resource.ID)
		if err != nil && !cpi.IsNotFound(err) {
			log.Warnw("Failed to empty bucket", "bucket", resource.ID, "error", err)

			return fmt.Errorf("failed to empty bucket %s: %w", resource.ID, err)
		}
	}

	// Delete the bucket
	err = storage.DeleteBucket(ctx, resource.ID)
	if err != nil {
		// If resource doesn't exist, that's success (already deleted)
		if cpi.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to delete bucket %s: %w", resource.ID, err)
	}

	return nil
}

func (m *TeardownManager) deleteCredentialsGroup(ctx context.Context, storage cpi.StorageManager, resource *ResourceToDelete) error {
	// STACKIT-specific
	type stackitCreds interface {
		DeleteCredentialsGroup(ctx context.Context, id string) error
	}

	s, ok := storage.(stackitCreds)
	if !ok {
		return ErrProviderDoesNotSupportCredGroupDeletion
	}

	err := s.DeleteCredentialsGroup(ctx, resource.ID)
	if err != nil {
		// If resource doesn't exist, that's success (already deleted)
		if cpi.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to delete credentials group %s: %w", resource.ID, err)
	}

	return nil
}

func (m *TeardownManager) deleteNetworkResource(ctx context.Context, resource *ResourceToDelete) error {
	network := m.provider.NetworkManager()
	if network == nil {
		return ErrProviderDoesNotSupportNetworkMgmt
	}

	switch resource.Type {
	case "loadbalancer":
		err := network.DeleteLoadBalancer(ctx, resource.ID)
		if err != nil {
			// If resource doesn't exist, that's success (already deleted)
			if cpi.IsNotFound(err) {
				return nil
			}

			return fmt.Errorf("failed to delete load balancer %s: %w", resource.ID, err)
		}

		// Wait for load balancer deletion to propagate and auto-created security groups to be cleaned up
		// STACKIT load balancers create security groups that are automatically deleted when the LB is deleted
		// but this happens asynchronously and may take a few seconds
		const loadBalancerDeletionWaitDuration = 3 * time.Second
		time.Sleep(loadBalancerDeletionWaitDuration)

		return nil
	case "floating_ip":
		err := network.ReleaseFloatingIP(ctx, resource.ID)
		if err != nil {
			// If resource doesn't exist, that's success (already deleted)
			if cpi.IsNotFound(err) {
				return nil
			}

			return fmt.Errorf("failed to release floating IP %s: %w", resource.ID, err)
		}

		return nil
	case "public_ip":
		return m.deletePublicIP(ctx, network, resource)
	case ResourceNetworkInterface:
		return m.deleteNetworkInterface(ctx, network, resource)
	case ResourceSubnet:
		return m.deleteSubnet(ctx, network, resource)
	case CategoryNetwork:
		err := network.DeleteNetwork(ctx, resource.ID)
		if err != nil {
			// If resource doesn't exist, that's success (already deleted)
			if cpi.IsNotFound(err) {
				return nil
			}

			return fmt.Errorf("failed to delete network %s: %w", resource.ID, err)
		}

		return nil
	default:
		return ErrUnsupportedNetworkResourceType(resource.Type)
	}
}

func (m *TeardownManager) deletePublicIP(ctx context.Context, network cpi.NetworkManager, resource *ResourceToDelete) error {
	// STACKIT-specific public IP deletion via type assertion
	type stackitPublicIP interface {
		DeletePublicIP(ctx context.Context, id string) error
	}

	s, ok := network.(stackitPublicIP)
	if !ok {
		return ErrProviderDoesNotSupportPublicIPDeletion
	}

	err := s.DeletePublicIP(ctx, resource.ID)
	if err != nil {
		// If resource doesn't exist, that's success (already deleted)
		if cpi.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to delete public IP %s: %w", resource.ID, err)
	}

	return nil
}

func (m *TeardownManager) deleteNetworkInterface(ctx context.Context, network cpi.NetworkManager, resource *ResourceToDelete) error {
	// Type assertion for providers that support network interface deletion
	type networkInterfaceDeleter interface {
		DeleteNetworkInterface(ctx context.Context, nicID string) error
	}

	niDeleter, ok := network.(networkInterfaceDeleter)
	if !ok {
		// Provider doesn't support network interface deletion (e.g., AWS manages NICs with instances)
		return nil
	}

	err := niDeleter.DeleteNetworkInterface(ctx, resource.ID)
	if err != nil {
		// If resource doesn't exist, that's success (already deleted)
		if cpi.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to delete network interface %s: %w", resource.ID, err)
	}

	return nil
}

func (m *TeardownManager) deleteSubnet(ctx context.Context, network cpi.NetworkManager, resource *ResourceToDelete) error {
	// AWS requires subnets to be deleted before VPC can be deleted
	err := network.DeleteSubnet(ctx, resource.ID)
	if err != nil {
		// If resource doesn't exist, that's success (already deleted)
		if cpi.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to delete subnet %s: %w", resource.ID, err)
	}

	return nil
}

func (m *TeardownManager) deleteSecurityResource(ctx context.Context, resource *ResourceToDelete) error {
	security := m.provider.SecurityManager()
	if security == nil {
		return ErrProviderDoesNotSupportSecurityMgmt
	}

	err := security.DeleteSecurityGroup(ctx, resource.ID)
	if err != nil {
		// If resource doesn't exist, that's success (already deleted)
		if cpi.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to delete security group %s: %w", resource.ID, err)
	}

	return nil
}

// StateIsEmpty reports whether the BOSH state file at path is absent or
// contains no meaningful BOSH state (no "bosh" or "deployments" top-level
// key).
//
// Return semantics (conservative for teardown safety):
//   - Absent file    → true  (nothing to delete)
//   - Empty content  → true  (nothing to delete)
//   - Bare "{}"      → true  (nothing to delete)
//   - Valid JSON with "bosh" or "deployments" key → false (run delete-env)
//   - Valid JSON without those keys → true (nothing to delete)
//   - Malformed JSON → false (conservative: let bosh delete-env fail loudly)
//   - OS read error  → false (conservative: let bosh delete-env fail loudly)
func StateIsEmpty(path string) (bool, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is operator-supplied create-env state file
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}

		return false, fmt.Errorf("teardown StateIsEmpty: read %s: %w", path, err)
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "{}" {
		return true, nil
	}

	var data map[string]json.RawMessage

	jsonErr := json.Unmarshal(raw, &data)
	if jsonErr != nil {
		// Corrupted/truncated: conservative — treat as non-empty so delete-env runs.
		return false, nil //nolint:nilerr // intentional: malformed → conservative false
	}

	_, hasBosh := data["bosh"]
	_, hasDeployments := data["deployments"]

	return !hasBosh && !hasDeployments, nil
}

// pveAPIToken builds the PVE API token string from bloc config fields.
// Returns empty string when token auth is not configured.
func pveAPIToken(cfg *config.Config) string {
	if cfg.AuthToken != "" && cfg.TokenSecret != "" {
		return cfg.AuthToken + "=" + cfg.TokenSecret
	}

	return ""
}

// pveProbeNodes returns the cluster nodes the teardown probe must look at. A
// bloc can spread its guests across every node in cfg.Nodes, so checking only
// the first one would report a bloc as gone while its VMs are still running
// somewhere else in the cluster.
func pveProbeNodes(cfg *config.Config) []string {
	seen := make(map[string]bool, len(cfg.Nodes)+1)
	nodes := make([]string, 0, len(cfg.Nodes)+1)

	for _, node := range append([]string{cfg.Region}, cfg.Nodes...) {
		node = strings.TrimSpace(node)
		if node == "" || seen[node] {
			continue
		}

		seen[node] = true

		nodes = append(nodes, node)
	}

	return nodes
}

// pveOnlineNodes returns the cluster's online nodes. A bloc config may leave
// out both region and nodes, and its guests can then be on any of them.
func pveOnlineNodes(ctx context.Context, cfg *config.Config) ([]string, error) {
	v, err := pveVerifierFromConfig(cfg, "")
	if err != nil {
		return nil, err
	}

	online, offline, err := v.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("pve teardown probe ListNodes: %w", err)
	}

	if len(online) == 0 {
		return nil, errors.New("pve teardown probe: no cluster node is online") //nolint:err113 // descriptive error, not caller-testable
	}

	if len(offline) > 0 {
		logger.Get().Warnw("Nodes are offline, so any guests of the bloc on them won't be seen", "nodes", offline)
	}

	return online, nil
}

// pveVerifierFromConfig constructs a PVEVerifier from bloc config, scoped to
// the given cluster node. An empty node gives a verifier that can only make
// cluster-wide reads.
func pveVerifierFromConfig(cfg *config.Config, node string) (*verify.PVEVerifier, error) {
	if cfg.APIEndpoint == "" {
		return nil, errors.New("pve teardown probe: api_endpoint is required in bloc config")
	}

	base, err := verify.APIBase(cfg.APIEndpoint)
	if err != nil {
		return nil, fmt.Errorf("pve teardown probe: %w", err)
	}

	apiToken := pveAPIToken(cfg)

	v := verify.NewVerifier(base, node, apiToken, cfg.Username, cfg.Password)
	v.VerifySSL = cfg.VerifySSL

	v.RootCAs, err = cafile.Pool(cafile.Path(cfg.VerifySSL, cfg.APICAFile))
	if err != nil {
		return nil, fmt.Errorf("pve teardown probe: %w", err)
	}

	return v, nil
}

// belongsToBlocByName reports whether a PVE guest name identifies a VM of the
// named bloc. A bloc's guests are named after it: the bloc name on its own, or
// the bloc name followed by a hyphen and a role, as in "<bloc>-bastion" and
// "<bloc>-artifacts". The hyphen matters — without it "ocfp-cf1-lab" would
// also claim the guests of "ocfp-cf1-lab2".
func belongsToBlocByName(vmName, blocName string) bool {
	vmName = strings.TrimSpace(vmName)
	if vmName == "" || blocName == "" {
		return false
	}

	return strings.EqualFold(vmName, blocName) ||
		strings.HasPrefix(strings.ToLower(vmName), strings.ToLower(blocName)+"-")
}

// pveBlocVMs returns the names of every guest on the bloc's cluster nodes that
// belongs to the bloc.
func pveBlocVMs(ctx context.Context, cfg *config.Config) ([]string, error) {
	nodes := pveProbeNodes(cfg)
	if len(nodes) == 0 {
		var err error

		nodes, err = pveOnlineNodes(ctx, cfg)
		if err != nil {
			return nil, err
		}
	}

	var found []string

	for _, node := range nodes {
		v, err := pveVerifierFromConfig(cfg, node)
		if err != nil {
			return nil, err
		}

		vms, err := v.ListVMs(ctx)
		if err != nil {
			return nil, fmt.Errorf("pve teardown probe ListVMs(node=%q): %w", node, err)
		}

		for _, vm := range vms {
			if belongsToBlocByName(vm.Name, cfg.Name) {
				found = append(found, vm.Name)
			}
		}
	}

	return found, nil
}

// pveBlocGuestsGone reports whether every guest of a PVE bloc is gone. It
// returns an error when it can't tell.
//
// The probe matches every guest belonging to the bloc, not one VM named after
// it. Bootstrap names its guests "<bloc>-bastion" and "<bloc>-artifacts", so a
// probe that looked only for a guest named exactly "<bloc>" would find no
// guests in any bloc.
func pveBlocGuestsGone(ctx context.Context, cfg *config.Config, log logger.Logger) (bool, error) {
	if cfg.Name == "" {
		return false, errors.New("pve teardown probe: bloc name is required in bloc config")
	}

	found, err := pveBlocVMs(ctx, cfg)
	if err != nil {
		return false, fmt.Errorf("pve teardown probe for bloc %q: %w", cfg.Name, err)
	}

	if len(found) == 0 {
		log.Infow("teardown: no VMs left for bloc, looking for what else remains", "bloc", cfg.Name)
		// Standard error, so that a plan printed as JSON or YAML stays readable.
		_, _ = fmt.Fprintf(os.Stderr, "teardown: no VMs left for bloc %s, looking for what else remains\n", cfg.Name)

		return true, nil
	}

	log.Infow("teardown: bloc VMs present, proceeding with teardown", "bloc", cfg.Name, "vms", found)

	return false, nil
}

func (m *TeardownManager) deleteKeyPairResource(ctx context.Context, resource *ResourceToDelete) error {
	compute := m.provider.ComputeManager()
	if compute == nil {
		return ErrProviderDoesNotSupportComputeMgmt
	}

	err := compute.DeleteKeyPair(ctx, resource.ID)
	if err != nil {
		// If resource doesn't exist, that's success (already deleted)
		if cpi.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to delete key pair %s: %w", resource.ID, err)
	}

	return nil
}
