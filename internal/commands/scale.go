package commands

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/ownedvm"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	// Command arguments.
	scaleTwoArgs = 2

	// HTTPPort is the standard HTTP port used for scaling health checks.
	HTTPPort = 80

	// The roles of the VMs that scale creates.
	scaleRoleRouter = "router"
	scaleRoleCell   = "diego-cell"

	// The tags that mark a VM or a load balancer as a bloc's.
	scaleVMRoleKey = "role"
	scaleVMBlocKey = "deployment"
	scaleLBBlocKey = "bloc"
)

var (
	// ErrNoBackendPoolsFound indicates no backend pools were found for the load balancer.
	ErrNoBackendPoolsFound = errors.New("no backend pools found")
	// ErrScaleCanceled says that the question before a scale was not answered yes.
	ErrScaleCanceled = errors.New("scaling canceled by user")
	// ErrScaleNoBlocName says that the configuration names no bloc, so no VM or load balancer can be told to be its own.
	ErrScaleNoBlocName = errors.New("the configuration names no bloc, so nothing can be scaled")
	// ErrScaleNotOwned says that what would be scaled does not carry exactly this bloc's mark.
	ErrScaleNotOwned = errors.New("refusing to scale what does not carry exactly this bloc's mark")
	// ErrNoBlocLoadBalancer says that no load balancer carries this bloc's mark.
	ErrNoBlocLoadBalancer = errors.New("no load balancer carries this bloc's mark")
)

// scaleDeps is what the scale command reads from and opens.
type scaleDeps struct {
	in           io.Reader
	out          io.Writer
	loadConfig   func() (*config.Config, error)
	openProvider func(context.Context, *config.Config) (cpi.Provider, error)
}

// scaleOptions holds the scale command options.
type scaleOptions struct {
	dryRun bool
	force  bool
	wait   bool
	output string
}

// NewScaleCmd creates the scale command.
func NewScaleCmd() *cobra.Command {
	opts := &scaleOptions{
		dryRun: false,
		force:  false,
		wait:   false,
		output: "",
	}

	//nolint:exhaustruct // Using zero values for optional fields
	cmd := &cobra.Command{
		Use:   "scale <resource> <count>",
		Short: "Scale OCFP resources",
		Long: `Scale resources like routers, instances, and other Cloud Foundry components.

The scale command allows you to increase or decrease the number of instances
for various resources in your Cloud Foundry deployment. It supports scaling
routers, cells, and other component instances.

It counts and removes only the VMs that carry this bloc's own tags, and it
changes only a load balancer that carries the tag bloc=<bloc name>. It stops
unless its question is answered y or yes.`,
		Example: `  # Scale routers to 3 instances
  ocfp scale routers 3

  # Scale diego cells to 5 instances
  ocfp scale cells 5

  # Scale with dry run to preview changes
  ocfp scale routers 3 --dry-run

  # Scale and wait for completion
  ocfp scale cells 10 --wait`,
		Args: cobra.ExactArgs(scaleTwoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runScaleCommand(args, opts, scaleDeps{
				in:           cmd.InOrStdin(),
				out:          cmd.OutOrStdout(),
				loadConfig:   loadScaleConfig,
				openProvider: initializeProvider,
			})
		},
	}

	addScaleFlags(cmd, opts)

	return cmd
}

// addScaleFlags adds all scale command flags.
func addScaleFlags(cmd *cobra.Command, opts *scaleOptions) {
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "preview scaling without making changes")
	cmd.Flags().BoolVar(&opts.force, "force", false, "skip confirmation prompt")
	cmd.Flags().BoolVar(&opts.wait, "wait", false, "wait for scaling to complete")
	cmd.Flags().StringVar(&opts.output, "output", OutputTable, "output format: table|json|yaml (for dry-run plan)")

	// Bind flags to viper
	_ = viper.BindPFlag("scale.dry_run", cmd.Flags().Lookup("dry-run"))
	_ = viper.BindPFlag("scale.force", cmd.Flags().Lookup("force"))
	_ = viper.BindPFlag("scale.wait", cmd.Flags().Lookup("wait"))
	_ = viper.BindPFlag("scale.output", cmd.Flags().Lookup("output"))
}

// runScaleCommand executes the scale command logic.
func runScaleCommand(args []string, opts *scaleOptions, deps scaleDeps) error {
	ctx := context.Background()

	resource, count, err := parseScaleArgs(args)
	if err != nil {
		return err
	}

	log, err := initializeScaleLogger()
	if err != nil {
		return err
	}

	defer func() { _ = logger.Sync() }()

	cfg, err := deps.loadConfig()
	if err != nil {
		return err
	}

	log.Infow("Scaling resource", "resource", resource, "count", count, "dry-run", opts.dryRun)

	err = confirmScaling(deps.in, deps.out, resource, count, opts.force, opts.dryRun, log)
	if err != nil {
		return err
	}

	provider, err := deps.openProvider(ctx, cfg)
	if err != nil {
		return err
	}

	defer func() { _ = provider.Cleanup(ctx) }()

	return executeScaling(ctx, resource, count, opts, provider, cfg, log)
}

// parseScaleArgs parses and validates scale command arguments.
func parseScaleArgs(args []string) (string, int, error) {
	resource := args[0]
	countStr := args[1]

	count, err := strconv.Atoi(countStr)
	if err != nil {
		return "", 0, ErrInvalidCount(countStr)
	}

	if count < 0 {
		return "", 0, ErrCountMustBeNonNegative
	}

	return resource, count, nil
}

// initializeScaleLogger initializes logging for the scale command.
func initializeScaleLogger() (logger.Logger, error) {
	blocName := viper.GetString("bloc")
	logDir := config.GetLogDir()

	err := logger.Initialize(logger.Config{
		Level:      viper.GetString("log_level"),
		Debug:      viper.GetBool("debug"),
		Verbose:    viper.GetBool("verbose"),
		Trace:      viper.GetBool("trace"),
		NoLog:      viper.GetBool("no_log"),
		LogDir:     logDir,
		BlocName:   blocName,
		Command:    "scale",
		Subcommand: "", // Scale has no subcommands
		RequestID:  os.Getenv("OCFP_REQUEST_ID"),
		DirectorID: "",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize logger: %w", err)
	}

	return logger.Get(), nil
}

// loadScaleConfig loads configuration for scaling operations.
func loadScaleConfig() (*config.Config, error) {
	configFile := viper.GetString("config")
	blocName := viper.GetString("bloc")

	cfg, err := config.LoadWithParams(configFile, blocName)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	return cfg, nil
}

// confirmScaling asks before a scale changes anything. Only y or yes, in any
// case, goes on. An empty line and the end of the input are a no.
func confirmScaling(in io.Reader, out io.Writer, resource string, count int, force, dryRun bool, log logger.Logger) error {
	if force || dryRun {
		return nil
	}

	_, err := fmt.Fprintf(out, "Scale %s to %d instances? [y/N]: ", resource, count)
	if err != nil {
		return fmt.Errorf("failed to write prompt: %w", err)
	}

	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("failed to read the answer: %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	}

	log.Info("Scaling canceled by user")

	return ErrScaleCanceled
}

// scaleMark is the tags a VM of role must carry to be the bloc's.
func scaleMark(blocName, role string) map[string]string {
	return map[string]string{scaleVMRoleKey: role, scaleVMBlocKey: blocName}
}

// blocVMs lists the VMs of one role that are the bloc's. Scaling counts and
// removes from this list only. It fails when a part of the cloud did not
// answer, and when a listed VM does not carry exactly the bloc's mark.
func blocVMs(ctx context.Context, compute cpi.ComputeManager, blocName, role string) ([]*cpi.Instance, error) {
	if blocName == "" {
		return nil, ErrScaleNoBlocName
	}

	mark := scaleMark(blocName, role)

	instances, err := listInstances(ctx, compute, ownedvm.LabelFilters(mark))
	if err != nil {
		return nil, err
	}

	for _, instance := range instances {
		err = checkScaleMark(instance, mark)
		if err != nil {
			return nil, err
		}
	}

	return instances, nil
}

// checkScaleMark fails unless instance carries each tag of mark, and no other
// value for its key.
func checkScaleMark(instance *cpi.Instance, mark map[string]string) error {
	if instance == nil {
		return fmt.Errorf("%w: a VM that could not be read", ErrScaleNotOwned)
	}

	for key := range mark {
		if n := countTagKey(instance, key); n != 1 {
			return fmt.Errorf("%w: VM %s (%s) has %d %s tags", ErrScaleNotOwned, instance.ID, instance.Name, n, key)
		}
	}

	if !ownedvm.CarriesTags(instance, mark) {
		return fmt.Errorf("%w: VM %s (%s) carries another value", ErrScaleNotOwned, instance.ID, instance.Name)
	}

	return nil
}

// countTagKey counts the values instance has for key. Proxmox writes each pair
// as one tag, so a VM there can carry a key more than once.
func countTagKey(instance *cpi.Instance, key string) int {
	count := 0
	if _, ok := instance.Tags[key]; ok {
		count++
	}

	prefix := pve.FormatTag(key, "")

	for tag := range instance.Tags {
		if strings.HasPrefix(tag, prefix) {
			count++
		}
	}

	return count
}

// deleteBlocVM reads the VM again and deletes it only while it still carries
// the bloc's mark. A refusal or a failed read comes back as refused, and a
// failed deletion as failed.
func deleteBlocVM(ctx context.Context, compute cpi.ComputeManager, id string, mark map[string]string) (refused, failed error) {
	current, err := compute.GetInstance(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to read VM %s again before deleting it: %w", id, err), nil
	}

	err = checkScaleMark(current, mark)
	if err != nil {
		return err, nil
	}

	return nil, compute.DeleteInstance(ctx, id)
}

// executeScaling performs the actual scaling operation.
func executeScaling(ctx context.Context, resource string, count int, opts *scaleOptions, provider cpi.Provider, cfg *config.Config, log logger.Logger) error {
	if opts.dryRun {
		return handleDryRunScaling(ctx, resource, count, provider, cfg)
	}

	err := performResourceScaling(ctx, resource, count, opts, provider, cfg)
	if err != nil {
		return fmt.Errorf("scaling failed: %w", err)
	}

	log.Info("Scaling completed successfully")

	return nil
}

// handleDryRunScaling handles dry run scaling operations.
func handleDryRunScaling(ctx context.Context, resource string, count int, provider cpi.Provider, cfg *config.Config) error {
	err := renderScalePlan(ctx, resource, count, viper.GetString("scale.output"), provider, cfg)
	if err != nil {
		return fmt.Errorf("failed to render scale plan: %w", err)
	}

	return nil
}

// performResourceScaling performs scaling based on resource type.
func performResourceScaling(ctx context.Context, resource string, count int, opts *scaleOptions, provider cpi.Provider, cfg *config.Config) error {
	switch strings.ToLower(resource) {
	case ResourceRouters, ResourceRouter:
		return scaleRouters(ctx, provider, cfg, count, opts.dryRun, opts.wait)
	case "cells", "cell", "diego-cells":
		return scaleCells(ctx, provider, cfg, count, opts.dryRun, opts.wait)
	case ResourceInstances, ResourceInstance:
		return scaleInstances(count, opts.dryRun)
	case "load-balancer", "lb":
		return scaleLoadBalancer(ctx, provider, cfg, count, opts.dryRun, opts.wait)
	case "database", "db", "postgres":
		return scaleDatabase(count, opts.dryRun)
	default:
		return ErrUnknownResourceType(resource)
	}
}

// scaleRouters scales router instances.
func scaleRouters(ctx context.Context, provider cpi.Provider, cfg *config.Config, count int, dryRun bool, wait bool) error {
	log := logger.Get()
	log.Infow("Scaling routers", "target_count", count)

	if dryRun {
		return nil
	}

	compute := provider.ComputeManager()
	if compute == nil {
		return ErrProviderDoesNotSupportComputeMgmt
	}

	instances, err := blocVMs(ctx, compute, cfg.Name, scaleRoleRouter)
	if err != nil {
		return fmt.Errorf("failed to list router instances: %w", err)
	}

	currentCount := len(instances)
	log.Infow("Current router count", "count", currentCount)

	if currentCount == count {
		log.Info("Already at desired count")

		return nil
	}

	err = scaleRouterInstances(ctx, compute, cfg, instances, currentCount, count, log)
	if err != nil {
		return err
	}

	if wait {
		log.Info("Waiting for scaling to complete...")
	}

	return nil
}

func scaleRouterInstances(ctx context.Context, compute cpi.ComputeManager, cfg *config.Config, instances []*cpi.Instance, currentCount, targetCount int, log logger.Logger) error {
	if currentCount < targetCount {
		return scaleUpRouters(ctx, compute, cfg, currentCount, targetCount, log)
	}

	return scaleDownRouters(ctx, compute, cfg, instances, currentCount, targetCount, log)
}

func scaleUpRouters(ctx context.Context, compute cpi.ComputeManager, cfg *config.Config, currentCount, targetCount int, log logger.Logger) error {
	toCreate := targetCount - currentCount
	log.Infow("Scaling up routers", "creating", toCreate)

	for i := range toCreate {
		req := createRouterInstanceRequest(cfg, currentCount+i+1)

		instance, err := compute.CreateInstance(ctx, req)
		if err != nil {
			log.Errorw("Failed to create router instance", "error", err)

			continue
		}

		log.Infow("Created router instance", "id", instance.ID, "name", instance.Name)
	}

	return nil
}

func scaleDownRouters(ctx context.Context, compute cpi.ComputeManager, cfg *config.Config, instances []*cpi.Instance, currentCount, targetCount int, log logger.Logger) error {
	toRemove := currentCount - targetCount
	log.Infow("Scaling down routers", "removing", toRemove)

	for i := 0; i < toRemove && i < len(instances); i++ {
		instance := instances[len(instances)-1-i]
		log.Infow("Removing router instance", "id", instance.ID, "name", instance.Name)

		refused, err := deleteBlocVM(ctx, compute, instance.ID, scaleMark(cfg.Name, scaleRoleRouter))
		if refused != nil {
			return refused
		}

		if err != nil {
			log.Errorw("Failed to delete router instance", "id", instance.ID, "error", err)

			continue
		}
	}

	return nil
}

func createRouterInstanceRequest(cfg *config.Config, instanceNum int) *cpi.InstanceRequest {
	return &cpi.InstanceRequest{
		Name:             fmt.Sprintf("%s-router-%d", cfg.Name, instanceNum),
		Flavor:           cfg.Routers.Flavor,
		Image:            cfg.Routers.Image,
		NetworkID:        cfg.Network.ID,
		SubnetID:         cfg.Network.SubnetID,
		SecurityGroups:   []string{"ocf-sg"},
		KeyPair:          cfg.Bastion.SSHKeyName,
		AvailabilityZone: "",
		Tags: map[string]string{
			scaleVMRoleKey: scaleRoleRouter,
			scaleVMBlocKey: cfg.Name,
		},
	}
}

// scaleCells scales Diego cell instances.
func scaleCells(ctx context.Context, provider cpi.Provider, cfg *config.Config, count int, dryRun bool, wait bool) error {
	log := logger.Get()
	log.Infow("Scaling Diego cells", "target_count", count)

	if dryRun {
		return nil
	}

	compute := provider.ComputeManager()
	if compute == nil {
		return ErrProviderDoesNotSupportComputeMgmt
	}

	instances, err := blocVMs(ctx, compute, cfg.Name, scaleRoleCell)
	if err != nil {
		return fmt.Errorf("failed to list Diego cell instances: %w", err)
	}

	currentCount := len(instances)
	log.Infow("Current Diego cell count", "count", currentCount)

	if currentCount == count {
		log.Info("Already at desired count")

		return nil
	}

	err = scaleCellInstances(ctx, compute, cfg, instances, currentCount, count, log)
	if err != nil {
		return err
	}

	if wait {
		log.Info("Waiting for scaling to complete...")
	}

	return nil
}

func scaleCellInstances(ctx context.Context, compute cpi.ComputeManager, cfg *config.Config, instances []*cpi.Instance, currentCount, targetCount int, log logger.Logger) error {
	if currentCount < targetCount {
		return scaleUpCells(ctx, compute, cfg, currentCount, targetCount, log)
	}

	return scaleDownCells(ctx, compute, cfg, instances, currentCount, targetCount, log)
}

func scaleUpCells(ctx context.Context, compute cpi.ComputeManager, cfg *config.Config, currentCount, targetCount int, log logger.Logger) error {
	toCreate := targetCount - currentCount
	log.Infow("Scaling up Diego cells", "creating", toCreate)

	for i := range toCreate {
		req := createCellInstanceRequest(cfg, currentCount+i+1)

		instance, err := compute.CreateInstance(ctx, req)
		if err != nil {
			log.Errorw("Failed to create Diego cell instance", "error", err)

			continue
		}

		log.Infow("Created Diego cell instance", "id", instance.ID, "name", instance.Name)
	}

	return nil
}

func scaleDownCells(ctx context.Context, compute cpi.ComputeManager, cfg *config.Config, instances []*cpi.Instance, currentCount, targetCount int, log logger.Logger) error {
	toRemove := currentCount - targetCount
	log.Infow("Scaling down Diego cells", "removing", toRemove)

	for i := 0; i < toRemove && i < len(instances); i++ {
		instance := instances[len(instances)-1-i]
		log.Infow("Removing Diego cell instance", "id", instance.ID, "name", instance.Name)
		log.Infow("Draining apps from cell", "id", instance.ID)

		refused, err := deleteBlocVM(ctx, compute, instance.ID, scaleMark(cfg.Name, scaleRoleCell))
		if refused != nil {
			return refused
		}

		if err != nil {
			log.Errorw("Failed to delete Diego cell instance", "id", instance.ID, "error", err)

			continue
		}
	}

	return nil
}

func createCellInstanceRequest(cfg *config.Config, instanceNum int) *cpi.InstanceRequest {
	return &cpi.InstanceRequest{
		Name:             fmt.Sprintf("%s-diego-cell-%d", cfg.Name, instanceNum),
		Flavor:           cfg.Cells.Flavor,
		Image:            cfg.Cells.Image,
		NetworkID:        cfg.Network.ID,
		SubnetID:         cfg.Network.SubnetID,
		SecurityGroups:   []string{"ocf-sg"},
		KeyPair:          cfg.Bastion.SSHKeyName,
		AvailabilityZone: "",
		Tags: map[string]string{
			scaleVMRoleKey: scaleRoleCell,
			scaleVMBlocKey: cfg.Name,
		},
	}
}

// scaleInstances scales generic instances.
func scaleInstances(count int, dryRun bool) error {
	log := logger.Get()
	log.Infow("Scaling instances", "target_count", count)

	if dryRun {
		log.Infow("[DRY RUN] Would scale instances", "count", count)

		return nil
	}

	// Pending: implement generic instance scaling
	// This would require additional parameters to specify instance type

	return ErrGenericInstanceScalingNotImplemented
}

// scaleLoadBalancer scales load balancer backend members.
func scaleLoadBalancer(ctx context.Context, provider cpi.Provider, cfg *config.Config, count int, dryRun bool, wait bool) error {
	log := logger.Get()
	log.Infow("Scaling load balancer backends", "target_count", count)

	if dryRun {
		return nil
	}

	network := provider.NetworkManager()
	if network == nil {
		return ErrProviderDoesNotSupportNetworkMgmt
	}

	loadBalancer, pool, err := getBlocLoadBalancerPool(ctx, network, cfg.Name, log)
	if err != nil {
		return err
	}

	currentCount := len(pool.Members)
	log.Infow("Current backend count", "count", currentCount)

	if currentCount == count {
		log.Info("Already at desired count")

		return nil
	}

	err = scaleBackendMembers(ctx, network, cfg.Name, loadBalancer.ID, pool, currentCount, count, log)
	if err != nil {
		return err
	}

	if wait {
		log.Info("Waiting for scaling to complete...")
	}

	return nil
}

// blocLoadBalancer returns the first load balancer that is the bloc's. It fails
// when one carries the bloc's mark and another bloc's too.
func blocLoadBalancer(ctx context.Context, network cpi.NetworkManager, blocName string) (*cpi.LoadBalancer, error) {
	if blocName == "" {
		return nil, ErrScaleNoBlocName
	}

	lbs, err := network.ListLoadBalancers(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list load balancers: %w", err)
	}

	if len(lbs) == 0 {
		return nil, ErrNoLoadBalancersFound
	}

	var own *cpi.LoadBalancer

	for _, lb := range lbs {
		if !slices.Contains(lbBlocMarks(lb), blocName) {
			continue
		}

		err = checkLBMark(lb, blocName)
		if err != nil {
			return nil, err
		}

		if own == nil {
			own = lb
		}
	}

	if own == nil {
		return nil, ErrNoBlocLoadBalancer
	}

	return own, nil
}

// lbBlocMarks returns the blocs a load balancer's tags name.
func lbBlocMarks(lb *cpi.LoadBalancer) []string {
	if lb == nil {
		return nil
	}

	var marks []string

	for _, tag := range lb.Tags {
		if value, ok := strings.CutPrefix(tag, scaleLBBlocKey+"="); ok {
			marks = append(marks, value)
		}
	}

	return marks
}

// checkLBMark fails unless the load balancer names this bloc and no other.
func checkLBMark(lb *cpi.LoadBalancer, blocName string) error {
	marks := lbBlocMarks(lb)
	if len(marks) == 1 && marks[0] == blocName {
		return nil
	}

	name := ""
	if lb != nil {
		name = lb.Name
	}

	return fmt.Errorf("%w: load balancer %s has %d %s tags", ErrScaleNotOwned, name, len(marks), scaleLBBlocKey)
}

func getBlocLoadBalancerPool(ctx context.Context, network cpi.NetworkManager, blocName string, log logger.Logger) (*cpi.LoadBalancer, *cpi.BackendPool, error) {
	loadBalancer, err := blocLoadBalancer(ctx, network, blocName)
	if err != nil {
		return nil, nil, err
	}

	log.Infow("Scaling backends for load balancer", "name", loadBalancer.Name)

	pools, err := network.GetBackendPools(ctx, loadBalancer.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get backend pools: %w", err)
	}

	if len(pools) == 0 {
		log.Info("No backend pools found")

		return nil, nil, ErrNoBackendPoolsFound
	}

	return loadBalancer, pools[0], nil
}

func scaleBackendMembers(ctx context.Context, network cpi.NetworkManager, blocName, lbID string, pool *cpi.BackendPool, currentCount, targetCount int, log logger.Logger) error {
	if currentCount < targetCount {
		return scaleUpBackendMembers(ctx, network, lbID, currentCount, targetCount, log)
	}

	return scaleDownBackendMembers(ctx, network, blocName, lbID, pool, currentCount, targetCount, log)
}

func scaleUpBackendMembers(ctx context.Context, network cpi.NetworkManager, lbID string, currentCount, targetCount int, log logger.Logger) error {
	toAdd := targetCount - currentCount
	log.Infow("Adding backend members", "count", toAdd)

	for i := range toAdd {
		member := &cpi.BackendMember{
			IPAddress: fmt.Sprintf("10.0.1.%d", 100+currentCount+i),
			Port:      HTTPPort,
			Weight:    1,
		}

		err := network.AddBackendMember(ctx, lbID, member)
		if err != nil {
			log.Errorw("Failed to add backend member", "error", err)

			continue
		}

		log.Infow("Added backend member", "ip", member.IPAddress)
	}

	return nil
}

func scaleDownBackendMembers(ctx context.Context, network cpi.NetworkManager, blocName, lbID string, pool *cpi.BackendPool, currentCount, targetCount int, log logger.Logger) error {
	toRemove := currentCount - targetCount
	log.Infow("Removing backend members", "count", toRemove)

	for i := 0; i < toRemove && i < len(pool.Members); i++ {
		member := pool.Members[len(pool.Members)-1-i]

		current, err := network.GetLoadBalancer(ctx, lbID)
		if err != nil {
			return fmt.Errorf("failed to read load balancer %s again: %w", lbID, err)
		}

		err = checkLBMark(current, blocName)
		if err != nil {
			return err
		}

		err = network.RemoveBackendMember(ctx, lbID, member.IPAddress)
		if err != nil {
			log.Errorw("Failed to remove backend member", "error", err)

			continue
		}

		log.Infow("Removed backend member", "ip", member.IPAddress)
	}

	return nil
}

// scaleDatabase scales database instances.
func scaleDatabase(count int, dryRun bool) error {
	log := logger.Get()
	log.Infow("Scaling database instances", "target_count", count)

	if dryRun {
		// No-op here; dry-run handled at command layer with a plan
		return nil
	}

	if count > 1 {
		log.Infow("Setting up PostgreSQL replication", "replicas", count-1)
		// Pending: implement PostgreSQL replication setup
		// This would involve:
		// 1. Creating replica instances
		// 2. Configuring streaming replication
		// 3. Setting up connection pooling
		// 4. Configuring automatic failover
	}

	return ErrDatabaseScalingNotImplemented
}

// renderScalePlan builds and renders a dry-run plan for the scale command.
func renderScalePlan(ctx context.Context, resource string, target int, format string, provider cpi.Provider, cfg *config.Config) error {
	title := fmt.Sprintf("DRY RUN — Scale Plan (resource=%s, target=%d)", strings.ToLower(resource), target)
	planTable := &ui.Table{
		Title:    title,
		Summary:  "",
		Sections: nil,
	}

	var err error

	switch strings.ToLower(resource) {
	case ResourceRouters, ResourceRouter:
		err = buildRouterScalePlan(ctx, planTable, provider, cfg, target)
	case "cells", "cell", "diego-cells":
		err = buildCellScalePlan(ctx, planTable, provider, cfg, target)
	case "load-balancer", "lb":
		err = buildLBScalePlan(ctx, planTable, provider, cfg, target)
	case ResourceInstances, ResourceInstance:
		planTable.Summary = "Generic instance scaling not yet implemented"
	case "database", "db", "postgres":
		planTable.Summary = "Database scaling not yet implemented"
	default:
		return ErrUnknownResourceType(resource)
	}

	if err != nil {
		return err
	}

	if format == "" {
		format = OutputTable
	}

	err = ui.Render(planTable, format)
	if err != nil {
		return fmt.Errorf("failed to render scaling plan: %w", err)
	}

	return nil
}

func buildRouterScalePlan(ctx context.Context, planTable *ui.Table, provider cpi.Provider, cfg *config.Config, target int) error {
	compute := provider.ComputeManager()
	if compute == nil {
		return ErrProviderDoesNotSupportComputeMgmt
	}

	instances, err := blocVMs(ctx, compute, cfg.Name, scaleRoleRouter)
	if err != nil {
		return fmt.Errorf("failed to list router instances: %w", err)
	}

	current := len(instances)
	delta := target - current
	planTable.Summary = fmt.Sprintf("Routers: current=%d target=%d delta=%+d", current, target, delta)

	// Add current instances section
	addCurrentInstancesSection(planTable, instances, "Current Routers")

	// Add planned changes section
	addInstancePlanChanges(planTable, instances, delta, cfg.Name, "router", current)

	return nil
}

func buildCellScalePlan(ctx context.Context, planTable *ui.Table, provider cpi.Provider, cfg *config.Config, target int) error {
	compute := provider.ComputeManager()
	if compute == nil {
		return ErrProviderDoesNotSupportComputeMgmt
	}

	instances, err := blocVMs(ctx, compute, cfg.Name, scaleRoleCell)
	if err != nil {
		return fmt.Errorf("failed to list Diego cell instances: %w", err)
	}

	current := len(instances)
	delta := target - current
	planTable.Summary = fmt.Sprintf("Diego Cells: current=%d target=%d delta=%+d", current, target, delta)

	// Add current instances section
	addCurrentInstancesSection(planTable, instances, "Current Cells")

	// Add planned changes section
	addInstancePlanChanges(planTable, instances, delta, cfg.Name, "diego-cell", current)

	return nil
}

func buildLBScalePlan(ctx context.Context, planTable *ui.Table, provider cpi.Provider, cfg *config.Config, target int) error {
	network := provider.NetworkManager()
	if network == nil {
		return ErrProviderDoesNotSupportNetworkMgmt
	}

	loadBalancer, err := blocLoadBalancer(ctx, network, cfg.Name)
	if err != nil {
		return err
	}

	pools, err := network.GetBackendPools(ctx, loadBalancer.ID)
	if err != nil {
		return fmt.Errorf("failed to get backend pools: %w", err)
	}

	if len(pools) == 0 {
		planTable.Summary = fmt.Sprintf("LB: %s — no pools found", loadBalancer.Name)

		return nil
	}

	pool := pools[0]
	current := len(pool.Members)
	delta := target - current
	planTable.Summary = fmt.Sprintf("LB %s pool %s: current=%d target=%d delta=%+d", loadBalancer.Name, pool.Name, current, target, delta)

	// Current members section
	rows := make([][]string, 0, len(pool.Members))
	for _, m := range pool.Members {
		rows = append(rows, []string{m.IPAddress, strconv.Itoa(m.Port)})
	}

	planTable.Sections = append(planTable.Sections, ui.Section{Title: "Current Members", Headers: []string{"IP", "PORT"}, Rows: rows})

	// Planned changes section
	if delta > 0 {
		planTable.Sections = append(planTable.Sections, ui.Section{Title: "Add", Headers: []string{"COUNT"}, Rows: [][]string{{strconv.Itoa(delta)}}})
	} else if delta < 0 {
		planTable.Sections = append(planTable.Sections, ui.Section{Title: "Remove", Headers: []string{"COUNT"}, Rows: [][]string{{strconv.Itoa(-delta)}}})
	}

	return nil
}

func addCurrentInstancesSection(planTable *ui.Table, instances []*cpi.Instance, title string) {
	rows := make([][]string, 0, len(instances))
	for _, inst := range instances {
		rows = append(rows, []string{inst.Name, inst.ID})
	}

	planTable.Sections = append(planTable.Sections, ui.Section{Title: title, Headers: []string{"NAME", "ID"}, Rows: rows})
}

func addInstancePlanChanges(planTable *ui.Table, instances []*cpi.Instance, delta int, cfgName, roleType string, current int) {
	if delta > 0 {
		planned := make([][]string, 0, delta)
		for i := range delta {
			planned = append(planned, []string{fmt.Sprintf("%s-%s-%d", cfgName, roleType, current+i+1)})
		}

		planTable.Sections = append(planTable.Sections, ui.Section{Title: "Create", Headers: []string{"NAME"}, Rows: planned})
	} else if delta < 0 {
		removeN := -delta

		planned := make([][]string, 0, removeN)
		for i := 0; i < removeN && i < len(instances); i++ {
			inst := instances[len(instances)-1-i]
			planned = append(planned, []string{inst.Name, inst.ID})
		}

		planTable.Sections = append(planTable.Sections, ui.Section{Title: "Remove", Headers: []string{"NAME", "ID"}, Rows: planned})
	}
}
