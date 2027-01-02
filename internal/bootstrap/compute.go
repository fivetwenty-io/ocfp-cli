package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	cryptossh "golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/ownedvm"
	pveclient "github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/keyfile"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// bastionTailscaleDefaultTag is the ACL tag bastions advertise when the
// operator hasn't customized tailscale.tags. Kept here so ACL templates in
// docs can refer to the same value the resolver emits.
const bastionTailscaleDefaultTag = "tag:ocfp-bastion"

// sleepFn is the sleep implementation used by this package. Tests override it
// to eliminate the STACKIT eventual-consistency wait without changing prod behavior.
var sleepFn = time.Sleep

// Compute-specific constants.
const (
	maxDebugImagesDisplay = 5
	sshKeyDirMode         = 0700
)

// bastionSubnetInfo holds subnet information for bastion instance.
type bastionSubnetInfo struct {
	ID               string
	Name             string
	CIDR             string
	AvailabilityZone string
}

// ==============================================================================
// Error Helper Functions
// ==============================================================================

// errImageNotFoundWithName wraps the static error with the image name.
func errImageNotFoundWithName(name string) error {
	return fmt.Errorf("%w: %s", errImageNotFound, name)
}

// errNoSuitableFlavorWithDisk wraps the static error with disk requirement.
func errNoSuitableFlavorWithDisk(diskGB int) error {
	return fmt.Errorf("%w (diskless or with at least %d GB disk space)", errNoSuitableFlavor, diskGB)
}

// errNoFlavorWithDiskSize wraps the static error with disk requirement.
func errNoFlavorWithDiskSize(diskGB int) error {
	return fmt.Errorf("%w: at least %d GB required", errNoFlavorWithDisk, diskGB)
}

// ==============================================================================
// Bastion Creation
// ==============================================================================

// CreateBastion creates the bastion host.
func (m *Manager) CreateBastion(ctx context.Context) error {
	bastionName := m.options.BlocName + "-bastion"

	// Check if bastion already exists
	exists, err := m.bastionAlreadyExists(ctx, bastionName)
	if err != nil {
		return fmt.Errorf("discover bastion: %w", err)
	}

	if exists {
		_, _ = fmt.Fprintf(os.Stdout, "    • Bastion %s already exists, skipping\n", bastionName)
		logger.Infof("Bastion %s already exists, skipping creation", bastionName)

		return nil
	}

	// Resolve networking
	_, _ = fmt.Fprintf(os.Stdout, "    • Creating bastion instance %s...\n", bastionName)

	networkID, subnetInfo, err := m.resolveBastionNetworking()
	if err != nil {
		return fmt.Errorf("failed to resolve bastion networking: %w", err)
	}

	// Get security group
	sgID, err := m.getBastionSecurityGroup()
	if err != nil {
		return fmt.Errorf("failed to get bastion security group: %w", err)
	}

	if m.config.Bastion.Data.Enabled {
		name := m.bastionDataVolumeName()
		disk := recordedVolume{name: name}

		if record, _ := m.stateManager.GetResource(state.ResourceTypeVolume, name); record != nil {
			disk.id = record.ID
		}

		// A disk on a holder decides where the VM goes, so it is looked
		// for first.
		m.newVMDisk, err = m.checkHeldDisk(ctx, disk, config.BastionDataDiskSerial)
		if err != nil {
			return err
		}

		if m.newVMDisk == nil {
			if err = m.checkRecordedVolume(ctx, disk, subnetInfo.AvailabilityZone); err != nil {
				return err
			}
		}
	}

	// Create bastion instance
	instance, err := m.createBastionInstance(ctx, bastionName, networkID, subnetInfo.ID, subnetInfo.AvailabilityZone, sgID)
	if err != nil {
		return m.recordBastionCreationFailure(instance, bastionName, err)
	}

	// The new VM holds the bastion's addresses with new host keys from
	// this moment, so the old entries go now rather than after steps
	// that can still fail. A rerun adopts the VM and clears nothing.
	m.forgetBastionHostKeys(instance, bastionName)

	// Save to state
	err = m.saveBastionToState(instance, bastionName)
	if err != nil {
		return fmt.Errorf("failed to save bastion to state: %w", err)
	}

	// Attach public IP for STACKIT
	if strings.EqualFold(m.options.Provider, "stackit") {
		err = m.attachBastionPublicIP(ctx, instance.ID, bastionName)
		if err != nil {
			logger.Warnf("Failed to attach public IP to bastion: %v", err)
			// Don't fail the entire bootstrap if public IP attachment fails
		} else {
			// The reserved IP may have been found by its labels rather
			// than in state, so it is known only now.
			m.forgetBastionHostKeys(instance, bastionName)

			// Wait for network configuration to stabilize and propagate
			// STACKIT needs time for:
			// - NIC/public IP association to complete
			// - Network routing tables to update
			// - Instance network stack to recognize the new IP
			logger.Info("Waiting 30 seconds for network configuration to propagate...")

			_, _ = fmt.Fprintf(os.Stdout, "    • Waiting for network configuration to stabilize...\n")

			sleepFn(30 * time.Second) //nolint:mnd
			logger.Info("Network wait period completed")
		}
	}

	logger.Infof("Bastion created successfully: id=%s name=%s", instance.ID, bastionName)

	return nil
}

func (m *Manager) bastionAlreadyExists(ctx context.Context, bastionName string) (bool, error) {
	existing, _ := m.stateManager.GetResource(state.ResourceTypeInstance, bastionName)
	if existing != nil {
		if pending, _ := existing.Properties["creation_pending"].(bool); pending {
			return false, fmt.Errorf("bastion %s was created but provider initialization failed; inspect recorded instance %s and reconcile creation_pending before retry", bastionName, existing.ID)
		}

		return true, nil
	}

	match, err := m.findUnrecordedVM(ctx, bastionName)
	if err != nil || match == nil {
		return false, err
	}

	if err := m.importBastionToState(match, bastionName); err != nil {
		return false, err
	}

	return true, nil
}

// findUnrecordedVM looks for a VM of the bloc that the state has no record
// of. It returns nil only when every node was read and none has it.
//
// Bootstrap tags its VMs with the bloc's ownership tags, but a tagging
// failure is logged and not fatal, so a VM it created can lack them. It looks
// for the tagged VM first, then for a VM of the same name that carries none
// of the ownership tags, so a failed tagging never leads to a second VM. A VM
// tagged for another bloc is never returned.
func (m *Manager) findUnrecordedVM(ctx context.Context, vmName string) (*cpi.Instance, error) {
	cluster := &everyNode{compute: m.provider.ComputeManager()}
	owner := m.ownershipTags()

	match, err := ownedvm.Find(ctx, cluster, vmName, owner)
	if err == nil && match == nil {
		match, err = ownedvm.FindUntagged(ctx, cluster, vmName, owner)
	}

	switch {
	case err != nil:
		return nil, vmLookupError(err, vmName)
	case match == nil:
		return nil, cluster.sawEveryNode(vmName)
	}

	return match, nil
}

// ownershipTags are the tags bootstrap puts on every VM it creates for the
// bloc.
func (m *Manager) ownershipTags() map[string]string {
	return map[string]string{"bloc": m.options.BlocName, "managed-by": "ocfp"}
}

func vmLookupError(err error, vmName string) error {
	if errors.Is(err, ownedvm.ErrAmbiguous) {
		return fmt.Errorf("multiple instances named %s; refusing to select one", vmName)
	}

	return fmt.Errorf("%w. Bootstrap stops before it makes a VM named %s: %w", errVMUnknown, vmName, err)
}

// everyNode lists VMs for a decision to make one that isn't found, and keeps
// the names of the nodes that were offline in any of its listings.
type everyNode struct {
	compute cpi.ComputeManager
	offline []string
}

func (e *everyNode) ListInstances(ctx context.Context, filters map[string]string) ([]*cpi.Instance, error) {
	instances, offline, err := listEveryInstance(ctx, e.compute, filters)

	for _, node := range offline {
		if !slices.Contains(e.offline, node) {
			e.offline = append(e.offline, node)
		}
	}

	return instances, err
}

// sawEveryNode fails when a VM that wasn't found can be on an offline node.
func (e *everyNode) sawEveryNode(vmName string) error {
	if len(e.offline) == 0 {
		return nil
	}

	return fmt.Errorf("%w. Bootstrap stops before it makes a VM named %s, because one can be on a node that is offline (%s). "+
		"Run bootstrap again when every node is online", errVMUnknown, vmName, strings.Join(e.offline, ", "))
}

// listEveryInstance lists VMs for a decision about one that may be absent,
// with the nodes that are offline. A provider's plain listing can leave out
// the part that didn't answer, so a provider that can say so is asked for a
// complete one.
func listEveryInstance(ctx context.Context, compute cpi.ComputeManager, filters map[string]string) ([]*cpi.Instance, []string, error) {
	lister, ok := compute.(interface {
		ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error)
	})
	if ok {
		return lister.ListEveryInstanceAndOffline(ctx, filters)
	}

	instances, err := compute.ListInstances(ctx, filters)

	return instances, nil, err
}

func (m *Manager) importBastionToState(instance *cpi.Instance, bastionName string) error {
	// Import the bastion instance to state to prevent future duplicate creation
	logger.Infof("Importing orphaned bastion to state: %s (ID: %s)", bastionName, instance.ID)

	err := m.stateManager.AddResource(&state.Resource{
		ID:       instance.ID,
		Type:     state.ResourceTypeInstance,
		Name:     bastionName,
		Provider: m.options.Provider,
		State:    string(cpi.ResourceStateActive),
		Properties: map[string]interface{}{
			"adopted":         true,
			"flavor":          instance.Flavor,
			"image":           instance.Image,
			"private_ip":      instance.PrivateIP,
			"public_ip":       instance.PublicIP,
			"keypair":         instance.KeyPair,
			"subnet_id":       instance.SubnetID,
			"security_groups": instance.SecurityGroups,
		},
		Tags:      m.baseTags(),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	})
	if err != nil {
		return fmt.Errorf("failed to add bastion to state: %w", err)
	}

	// Add dependencies
	subnetName := m.getDefaultSubnetName()
	m.addBastionDependencies(bastionName, subnetName)

	// Save outputs
	m.saveBastionOutputs(instance)

	// Save state immediately
	err = m.stateManager.Save()
	if err != nil {
		return fmt.Errorf("failed to save state after importing bastion: %w", err)
	}

	logger.Infof("Successfully imported orphaned bastion to state: %s", bastionName)

	return nil
}

func (m *Manager) resolveBastionNetworking() (string, *bastionSubnetInfo, error) {
	// Get network ID from outputs
	networkOutput, err := m.stateManager.GetOutput("network_id")
	if err != nil {
		return "", nil, fmt.Errorf("failed to get network ID: %w", err)
	}

	networkID, ok := networkOutput.(string)
	if !ok || networkID == "" {
		return "", nil, ErrInvalidNetworkID(networkOutput)
	}

	// Try to find bastion subnet
	subnetInfo, err := m.findBastionSubnet()
	if err != nil {
		logger.Warnf("Failed to find bastion subnet: %v", err)

		// Try fallback subnet
		subnetInfo, err = m.findFallbackSubnet()
		if err != nil {
			return "", nil, fmt.Errorf("failed to find any suitable subnet for bastion: %w", err)
		}

		logger.Infof("Using fallback subnet for bastion: %s", subnetInfo.Name)
	}

	return networkID, subnetInfo, nil
}

func (m *Manager) findBastionSubnet() (*bastionSubnetInfo, error) {
	// PVE blocs carve a dedicated infra subnet that owns the bastion,
	// director, and shared service reservations. Prefer that subnet when
	// running on PVE; fall through to the legacy ocfp-0 lookup if the
	// infra subnet is absent (mixed-mode upgrades, partial state, etc.).
	if m.useVirtualSubnetsForPVE() {
		infraName := m.options.BlocName + pveInfraSubnetSuffix
		if info, ok := m.lookupSubnetByName(infraName); ok {
			return info, nil
		}
	}

	bastionSubnet := m.options.BlocName + "-ocfp-0"
	if info, ok := m.lookupSubnetByName(bastionSubnet); ok {
		return info, nil
	}

	// Operator-named subnets don't follow the "-ocfp-0" shape; the subnet
	// recorded at workload index 0 is the same subnet under any name.
	if info, ok := m.lookupSubnetByWorkloadIndex(0); ok {
		return info, nil
	}

	return nil, ErrBastionSubnetNotFound(bastionSubnet)
}

// lookupSubnetByWorkloadIndex resolves the workload subnet recorded at idx
// from state — creation persists role and workload_index properties — and
// returns it as a bastionSubnetInfo. ok is false when no subnet record
// carries that index (records predating the properties never match).
func (m *Manager) lookupSubnetByWorkloadIndex(idx int) (*bastionSubnetInfo, bool) {
	resources, err := m.stateManager.GetResourcesByType("subnet")
	if err != nil {
		return nil, false
	}

	for _, resource := range resources {
		role, _ := resource.Properties["role"].(string)
		if role != subnetRoleOCFP {
			continue
		}

		if i, ok := intFromProperty(resource.Properties["workload_index"]); !ok || i != idx {
			continue
		}

		return m.lookupSubnetByName(resource.Name)
	}

	return nil, false
}

// lookupSubnetByName resolves a subnet from state by name, returning a
// populated bastionSubnetInfo when present. The availability zone falls
// back to the first configured/default AZ when the stored value is empty,
// which mirrors the original findBastionSubnet behavior.
func (m *Manager) lookupSubnetByName(name string) (*bastionSubnetInfo, bool) {
	subnet, _ := m.stateManager.GetResource("subnet", name)
	if subnet == nil {
		return nil, false
	}

	cidr, ok := subnet.Properties["cidr"].(string)
	if !ok {
		return nil, false
	}

	availabilityZone, _ := subnet.Properties["availability_zone"].(string)
	if availabilityZone == "" {
		availabilityZone = m.getFirstAvailabilityZone()
	}

	return &bastionSubnetInfo{
		ID:               subnet.ID,
		CIDR:             cidr,
		Name:             name,
		AvailabilityZone: availabilityZone,
	}, true
}

func (m *Manager) findFallbackSubnet() (*bastionSubnetInfo, error) {
	// Get all subnets from state
	resources, err := m.stateManager.GetResourcesByType("subnet")
	if err != nil {
		return nil, fmt.Errorf("failed to get subnets from state: %w", err)
	}

	// Find first subnet belonging to this bloc
	for _, resource := range resources {
		if strings.HasPrefix(resource.Name, m.options.BlocName+"-") {
			m.saveFallbackAsManagementSubnet(resource.ID)

			cidr, ok := resource.Properties["cidr"].(string)
			if !ok {
				return nil, ErrInvalidCIDRTypeForResource(resource.Name)
			}

			// Extract availability zone from subnet properties, fallback to default if not set
			availabilityZone, _ := resource.Properties["availability_zone"].(string)
			if availabilityZone == "" {
				availabilityZone = m.getFirstAvailabilityZone()
			}

			return &bastionSubnetInfo{
				ID:               resource.ID,
				CIDR:             cidr,
				Name:             resource.Name,
				AvailabilityZone: availabilityZone,
			}, nil
		}
	}

	return nil, ErrNoSuitableSubnetFoundForBastion
}

func (m *Manager) saveFallbackAsManagementSubnet(subnetID string) {
	_ = m.stateManager.SetOutput("mgmt_subnet_id", subnetID)
}

// getAvailabilityZone returns the availability zone for a given index from config or region-based default.
// When config AZs are defined (e.g., AWS: us-east-1a, us-east-1b), returns the sorted AZ at the given index.
// Falls back to STACKIT-style numeric suffix (e.g., eu01-1) when config AZs are absent or index is out of range.
func (m *Manager) getAvailabilityZone(index int) string {
	if len(m.config.AZs) > 0 {
		azNames := make([]string, 0, len(m.config.AZs))
		for azName := range m.config.AZs {
			azNames = append(azNames, azName)
		}

		sort.Strings(azNames)

		if index < len(azNames) {
			return azNames[index]
		}
	}

	// Fallback: provider-aware AZ formatting
	region := m.options.Region
	if region == "" {
		region = "eu01"
	}

	return config.FormatAvailabilityZone(m.options.Provider, region, index)
}

// getFirstAvailabilityZone returns the first availability zone from config or region-based default.
// This mimics the Perl _get_first_availability_zone() function.
func (m *Manager) getFirstAvailabilityZone() string {
	return m.getAvailabilityZone(0)
}

func (m *Manager) getBastionSecurityGroup() (string, error) {
	sgName := m.options.BlocName + "-bastion"

	if sg, _ := m.stateManager.GetResource("security_group", sgName); sg != nil {
		return sg.ID, nil
	}

	//nolint:noinlineerr // Idiomatic error checking pattern for optional fallback
	if val, err := m.stateManager.GetOutput("sg_bastion_id"); err == nil {
		if id, ok := val.(string); ok && id != "" {
			return id, nil
		}
	}

	return "", ErrBastionSecurityGroupNotFound(sgName)
}

// getArtifactsSecurityGroup resolves the dedicated artifacts security group
// (<bloc>-artifacts) created by CreateSecurityGroups. It falls back to the
// bastion security group for backward compatibility with blocs bootstrapped
// before the artifacts group existed, so re-running artifacts on an older
// state file still attaches the VM to a reachable group.
func (m *Manager) getArtifactsSecurityGroup() (string, error) {
	sgName := m.options.BlocName + "-artifacts"

	if sg, _ := m.stateManager.GetResource("security_group", sgName); sg != nil {
		return sg.ID, nil
	}

	//nolint:noinlineerr // Idiomatic error checking pattern for optional fallback
	if val, err := m.stateManager.GetOutput("sg_artifacts_id"); err == nil {
		if id, ok := val.(string); ok && id != "" {
			return id, nil
		}
	}

	// Fall back to the bastion SG for pre-artifacts-SG state files.
	return m.getBastionSecurityGroup()
}

// ==============================================================================
// Bastion Instance Creation
// ==============================================================================

func (m *Manager) createBastionInstance(ctx context.Context, bastionName, networkID, subnetID, availabilityZone, sgID string) (*cpi.Instance, error) {
	computeMgr := m.provider.ComputeManager()
	userData := generateBastionUserData(m.config)

	logger.Infof("Creating bastion instance: name=%s flavor=%s image=%s", bastionName, m.config.Bastion.Flavor, m.config.Bastion.Image)

	// Calculate bastion static IP (matches Perl implementation behavior)
	// Get subnet CIDR to calculate IP offset
	bastionIP := ""

	subnetInfo, err := m.getBastionSubnetInfo()
	if err == nil && subnetInfo.CIDR != "" {
		// Offset comes from the bloc's resolved strategy (bastionIPSlot is
		// the fallback, matching Perl cidrhost() behavior).
		offset := m.slotForNamedIP(subnetInfo.Name, subnetInfo.CIDR, "bastion_ip", bastionIPSlot)

		calculatedIP, err := CalculateIPFromCIDR(subnetInfo.CIDR, offset)
		if err != nil {
			logger.Warnf("Failed to calculate bastion static IP from CIDR %s offset %d: %v", subnetInfo.CIDR, offset, err)
			logger.Warnf("Falling back to DHCP for IP assignment")
		} else {
			bastionIP = cloudBastionIP(m.options.Provider, subnetInfo.CIDR, calculatedIP)
			logger.Infof("Calculated bastion static IP: %s (CIDR: %s, offset: %d)", bastionIP, subnetInfo.CIDR, offset)
		}
	} else {
		logger.Warnf("Could not determine subnet CIDR for bastion, using DHCP for IP assignment")
	}

	// Resolve image and flavor
	imageID, err := m.resolveImageID(ctx, m.config.Bastion.Image)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve image ID for %s: %w", m.config.Bastion.Image, err)
	}

	flavorID, err := m.resolveFlavorID(ctx, m.config.Bastion.Flavor)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve flavor ID for %s: %w", m.config.Bastion.Flavor, err)
	}

	// Check boot volume requirements
	useBootVolume, bootVolumeSize := m.checkBootVolumeRequirements(ctx, computeMgr, flavorID)

	// Adjust subnet for STACKIT virtual networks
	subnetID = m.adjustSubnetForProvider(subnetID)

	// Create instance request with static IP
	req := m.buildInstanceRequest(bastionName, flavorID, imageID, networkID, subnetID, availabilityZone, sgID, userData, useBootVolume, bootVolumeSize)
	req.StaticPrivateIP = bastionIP // Set static IP (empty string means use DHCP)
	req.StaticPrivateIPRequired = true
	req.StaticPrivateIPPrefix = m.bastionStaticIPPrefix()
	// Build the full tailscale spec from defaults + the now-known IP+prefix.
	// PVE provider translates this into SMBIOS for the firstboot script.
	req.OnLinkRoutes = m.bastionOnLinkRoutes()
	req.Tailscale = m.bastionTailscaleSpec(bastionName, req.StaticPrivateIP, req.StaticPrivateIPPrefix)
	req.Cloudflare = m.bastionCloudflareSpec()
	req.Ingress = m.bastionIngressSpec()

	// Tag instance with role for discovery by findBastionIP
	if req.Tags == nil {
		req.Tags = make(map[string]string)
	}

	req.Tags["role"] = "bastion"

	if err := m.prepareCloudBastion(req); err != nil {
		return nil, err
	}

	// The VM stays off until it has its disk again.
	if m.newVMDisk != nil {
		req.Node, req.CreateStopped = m.newVMDisk.node, true
	}

	instance, err := computeMgr.CreateInstance(ctx, req)
	if err != nil {
		return instance, fmt.Errorf("failed to create bastion instance %s: %w", bastionName, err)
	}

	return instance, nil
}

// createBastionInstanceStopped builds a bastion under an arbitrary name and
// leaves it powered off.
//
// It exists for the recycle operation, which builds the replacement while the
// machine it replaces is only stopped. Both guests exist at once, so starting
// the replacement immediately would put a second VM on the same static address
// and boot it against a data disk it does not own yet.
//
// It deliberately goes through the same request builder a fresh bootstrap
// uses, so the replacement matches what a new bloc would get rather than
// drifting from it.
func (m *Manager) createBastionInstanceStopped(
	ctx context.Context,
	name, networkID string,
	subnetInfo *bastionSubnetInfo,
	sgID string,
) (*cpi.Instance, error) {
	computeMgr := m.provider.ComputeManager()

	imageID, err := m.resolveImageID(ctx, m.config.Bastion.Image)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve image ID for %s: %w", m.config.Bastion.Image, err)
	}

	flavorID, err := m.resolveFlavorID(ctx, m.config.Bastion.Flavor)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve flavor ID for %s: %w", m.config.Bastion.Flavor, err)
	}

	useBootVolume, bootVolumeSize := m.checkBootVolumeRequirements(ctx, computeMgr, flavorID)

	bastionIP := ""

	if subnetInfo != nil && subnetInfo.CIDR != "" {
		offset := m.slotForNamedIP(subnetInfo.Name, subnetInfo.CIDR, "bastion_ip", bastionIPSlot)

		calculated, ipErr := CalculateIPFromCIDR(subnetInfo.CIDR, offset)
		if ipErr != nil {
			logger.Warnf("Failed to calculate bastion static IP from %s offset %d: %v", subnetInfo.CIDR, offset, ipErr)
		} else {
			bastionIP = cloudBastionIP(m.options.Provider, subnetInfo.CIDR, calculated)
		}
	}

	subnetID, availabilityZone := "", ""
	if subnetInfo != nil {
		subnetID = m.adjustSubnetForProvider(subnetInfo.ID)
		availabilityZone = subnetInfo.AvailabilityZone
	}

	req := m.buildInstanceRequest(
		name, flavorID, imageID, networkID, subnetID,
		availabilityZone, sgID, generateBastionUserData(m.config), useBootVolume, bootVolumeSize)

	req.StaticPrivateIP = bastionIP
	req.StaticPrivateIPPrefix = m.bastionStaticIPPrefix()
	req.OnLinkRoutes = m.bastionOnLinkRoutes()

	// The replacement adopts the FINAL hostname and tailscale identity, not
	// the transient one it is built under. The transient name exists only so
	// name-based discovery and teardown are not confused while both guests are
	// live; it must not leak into the guest's own identity.
	finalName := m.options.BlocName + "-bastion"
	req.Hostname = finalName
	req.Tailscale = m.bastionTailscaleSpec(finalName, req.StaticPrivateIP, req.StaticPrivateIPPrefix)
	req.Cloudflare = m.bastionCloudflareSpec()
	req.Ingress = m.bastionIngressSpec()
	req.CreateStopped = true

	if req.Tags == nil {
		req.Tags = make(map[string]string)
	}

	req.Tags["role"] = "bastion"

	if err := m.prepareCloudBastion(req); err != nil {
		return nil, err
	}

	instance, err := computeMgr.CreateInstance(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to create replacement bastion %s: %w", name, err)
	}

	return instance, nil
}

//nolint:unparam // Boot volume size may vary in future implementations
func (m *Manager) checkBootVolumeRequirements(ctx context.Context, computeMgr cpi.ComputeManager, flavorID string) (bool, int) {
	const defaultBootVolumeSize = 50

	useBootVolume := false

	if !strings.EqualFold(m.options.Provider, "stackit") {
		return useBootVolume, defaultBootVolumeSize
	}

	flavors, err := computeMgr.ListFlavors(ctx)
	if err != nil {
		return useBootVolume, defaultBootVolumeSize
	}

	for _, flavor := range flavors {
		if flavor.ID == flavorID && flavor.Disk <= 1 {
			useBootVolume = true

			logger.Infof("Detected diskless flavor %s (disk=%dGB), will use boot volume", flavorID, flavor.Disk)

			break
		}
	}

	return useBootVolume, defaultBootVolumeSize
}

func (m *Manager) adjustSubnetForProvider(subnetID string) string {
	// Providers using logical/virtual subnets pass a state-only ID
	// ("virtual:<name>"). The compute API has nothing to attach to, so
	// clear the field and let the provider's CreateInstance fall back to
	// its default network (e.g. the PVE bridge configured at provider init).
	if !strings.HasPrefix(subnetID, "virtual:") {
		return subnetID
	}

	switch strings.ToLower(m.options.Provider) {
	case "stackit", "pve":
		return ""
	}

	return subnetID
}

// getBastionSubnetInfo retrieves the subnet info for bastion IP calculation.
func (m *Manager) getBastionSubnetInfo() (*bastionSubnetInfo, error) {
	// Try to get from current execution context first
	_, subnetInfo, err := m.resolveBastionNetworking()
	if err == nil {
		return subnetInfo, nil
	}

	// Fall back to finding subnet from state
	subnet, err := m.findBastionSubnet()
	if err != nil {
		return nil, err
	}

	return subnet, nil
}

func (m *Manager) buildInstanceRequest(bastionName, flavorID, imageID, networkID, subnetID, availabilityZone, sgID, userData string, useBootVolume bool, bootVolumeSize int) *cpi.InstanceRequest {
	gatewayIP := m.bastionGatewayIP()

	return &cpi.InstanceRequest{
		Name:             bastionName,
		Flavor:           flavorID,
		Image:            imageID,
		KeyPairName:      m.options.BlocName + "-keypair",
		NetworkID:        networkID,
		SubnetID:         subnetID,
		AvailabilityZone: availabilityZone,
		SecurityGroupIDs: []string{sgID},
		UserData:         userData,
		Tags:             m.baseTags(),
		UseBootVolume:    useBootVolume,
		BootVolumeSize:   bootVolumeSize,
		PublicKey:        m.bastionPublicKey(),
		DefaultUsername:  m.bastionDefaultUsername(),
		GatewayIP:        gatewayIP,
		DNSServers:       m.resolveBastionDNSServers(gatewayIP),
		Hostname:         bastionName,
		DomainSuffix:     m.bastionDomainSuffix(),
		TailscaleAuthKey: m.resolveBastionTailscaleAuthKey(),
		DataDisk:         m.bastionDataDiskSpec(),
		Protected:        true,
		StartOnBoot:      true,
	}
}

// resolveBastionDNSServers returns the DNS resolver list to push into the
// bastion's cloud-init. Explicit operator config (Network.DNSServers) always
// wins unchanged. When unset — the common case for PVE, which has no
// applyPVEDefaults populating it the way applyStackitDefaults/applyAWSDefaults
// do — fall back to the subnet's own gateway IP as the primary resolver, with
// a public resolver as secondary. This mirrors the same "config -> gateway ->
// public" chain already established for the Genesis/BOSH network config in
// internal/vault/pve_provider.go (pveFirstDNS/pveFirstNonEmpty), and avoids
// the pure-public default: a host-side tailscaled running with
// accept-dns=true rewrites /etc/resolv.conf with MagicDNS
// (100.100.100.100), and PVE only falls back to that host resolv.conf when
// the cloud-init request carries no nameserver at all — the gateway is
// reachable regardless of the host's tailscale state, so preferring it keeps
// first boot resolvable even when the public resolver is filtered by a
// restrictive egress policy.
func (m *Manager) resolveBastionDNSServers(gatewayIP string) []string {
	if len(m.config.Network.DNSServers) > 0 {
		return m.config.Network.DNSServers
	}

	servers := make([]string, 0, 2)

	if gw := strings.TrimSpace(gatewayIP); gw != "" {
		servers = append(servers, gw)
	}

	servers = append(servers, "1.1.1.1")

	return servers
}

// resolveBastionTailscaleAuthKey returns the tailscale auth key from the
// merged bloc/global tailscale config. Either a literal AuthKey or a
// vault-path indirection ("path:key") is accepted; bloc>global precedence is
// already applied by mergeTailscaleDefaults at load time. There is no
// fallback to a legacy hard-coded vault path — operators who relied on the
// old behavior must migrate the value into tailscale.auth_key_vault_path.
//
// Errors are soft: vault unreachable, path missing, or value empty all yield
// "" and a warn-log, so bootstrap completes and the bastion boots without
// tailscale (the operator may join it manually).
func (m *Manager) resolveBastionTailscaleAuthKey() string {
	if m.config == nil || m.config.Tailscale == nil {
		return ""
	}

	ts := m.config.Tailscale

	if key := strings.TrimSpace(ts.AuthKey); key != "" {
		return key
	}

	rawPath := strings.TrimSpace(ts.AuthKeyVaultPath)
	if rawPath == "" {
		return ""
	}

	path, key, ok := splitVaultPathKey(rawPath)
	if !ok {
		logger.Warnf("Tailscale auth key skipped: invalid auth_key_vault_path %q (expected \"path:key\")", rawPath)

		return ""
	}

	safe := m.tailscaleSafe()
	if safe == nil {
		return ""
	}

	val, err := safe.GetString(path, key)
	if err != nil {
		logger.Warnf("Tailscale auth key skipped: %s:%s not readable: %v", path, key, err)

		return ""
	}

	return strings.TrimSpace(val)
}

// tailscaleSafe returns the vault Safe the auth-key resolver should consult.
// Prefers the manager-attached safe (test injection or the artifacts pipeline)
// and falls back to a fresh env-based client. Returns nil with a warn-log when
// no client is available.
func (m *Manager) tailscaleSafe() vault.SafeInterface {
	if m.safe != nil {
		return m.safe
	}

	// Bind to this bloc's own vault target rather than the `safe` global
	// current target, which a concurrently bootstrapping bloc can repoint.
	client, err := vault.NewClientForBloc(m.config.Name)
	if err != nil {
		logger.Warnf("Tailscale auth key skipped: cannot reach vault: %v", err)

		return nil
	}

	return vault.NewSafe(client)
}

// splitVaultPathKey parses the operator-facing "path:key" form into its two
// components. The last colon separates the key, allowing path values that
// contain colons themselves (rare in practice but valid in vault).
func splitVaultPathKey(s string) (path, key string, ok bool) {
	idx := strings.LastIndex(s, ":")
	if idx <= 0 || idx == len(s)-1 {
		return "", "", false
	}

	return s[:idx], s[idx+1:], true
}

// bastionTailscaleSpec returns the full tailscale spec for the bastion,
// resolved from the merged tailscale config plus sensible OCFP defaults
// for fields the operator left unset. Returns nil when Tailscale is not
// explicitly enabled (enabled: true required) or when no auth key is
// configured, so the PVE provider skips SMBIOS injection entirely.
func (m *Manager) bastionTailscaleSpec(hostname, staticIP string, prefix int) *cpi.TailscaleSpec {
	var tsCfg *config.TailscaleConfig
	if m.config != nil {
		tsCfg = m.config.Tailscale
	}

	if !config.TailscaleEnabled(tsCfg) {
		return nil
	}

	authKey := m.resolveBastionTailscaleAuthKey()
	if authKey == "" {
		return nil
	}

	cfg := tailscaleConfigOrEmpty(m.config)
	spec := &cpi.TailscaleSpec{
		AuthKey:         authKey,
		Hostname:        firstNonEmpty(cfg.Hostname, hostname),
		Tags:            tagsOrDefault(cfg.Tags),
		AcceptDNS:       boolOrDefault(cfg.AcceptDNS, false),
		AcceptRoutes:    boolOrDefault(cfg.AcceptRoutes, false),
		SSH:             boolOrDefault(cfg.SSH, true),
		ExitNode:        cfg.ExitNode,
		AdvertiseRoutes: firstNonEmpty(cfg.AdvertiseRoutes, deriveBastionAdvertiseRoutes(staticIP, prefix)),
	}

	return spec
}

func tailscaleConfigOrEmpty(c *config.Config) *config.TailscaleConfig {
	if c == nil || c.Tailscale == nil {
		return &config.TailscaleConfig{}
	}

	return c.Tailscale
}

func tagsOrDefault(tags []string) []string {
	if len(tags) == 0 {
		return []string{bastionTailscaleDefaultTag}
	}

	out := make([]string, len(tags))
	copy(out, tags)

	return out
}

func boolOrDefault(p *bool, def bool) bool {
	if p == nil {
		return def
	}

	return *p
}

// resolveBastionCloudflareAPIToken returns the CF API token from the merged
// cloudflare config (literal or "path:key" vault indirection). An empty result
// means unavailable, so bootstrap can warn-and-skip.
func (m *Manager) resolveBastionCloudflareAPIToken() string {
	if m.config == nil || m.config.Cloudflare == nil {
		return ""
	}

	cf := m.config.Cloudflare

	return vault.ResolveSecretRef(m.tailscaleSafe(), cf.APIToken, cf.APITokenVaultPath)
}

// bastionCloudflareSpec returns the bastion cloudflared spec, or nil when the
// feature is disabled or no connector token has been provisioned yet.
func (m *Manager) bastionCloudflareSpec() *cpi.CloudflareSpec {
	if m.config == nil || !config.CloudflareEnabled(m.config.Cloudflare) {
		return nil
	}

	if strings.TrimSpace(m.cloudflareTunnelToken) == "" {
		return nil
	}

	return &cpi.CloudflareSpec{TunnelToken: m.cloudflareTunnelToken}
}

// bastionIngressSpec returns the tailscale-ingress forwarding spec for the
// bastion, or nil when the resolved ingress provider is not tailscale or no
// origin host can be derived from cloudflare.origin.
func (m *Manager) bastionIngressSpec() *cpi.IngressSpec {
	if m.config == nil || config.ResolveIngressProvider(m.config) != config.IngressProviderTailscale {
		return nil
	}

	if m.config.Cloudflare == nil {
		return nil
	}

	host := originHost(m.config.Cloudflare.Origin)
	if host == "" {
		return nil
	}

	return &cpi.IngressSpec{OriginIP: host, Ports: []int{80, 443}}
}

// originHost extracts the bare host from an origin given as a URL
// (https://ip:port), host:port, or bare host.
func originHost(origin string) string {
	s := strings.TrimSpace(origin)
	if s == "" {
		return ""
	}

	if !strings.Contains(s, "://") {
		s = "https://" + s
	}

	u, err := url.Parse(s)
	if err != nil {
		return ""
	}

	return u.Hostname()
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}

	return b
}

// deriveBastionAdvertiseRoutes computes the bastion's parent vnet CIDR from
// its static IP + prefix so tailscale can advertise the subnet to the tailnet.
// Returns "" when either input is missing — the firstboot script skips
// --advertise-routes in that case.
func deriveBastionAdvertiseRoutes(staticIP string, prefix int) string {
	addr := strings.TrimSpace(staticIP)
	if addr == "" {
		return ""
	}

	if idx := strings.Index(addr, "/"); idx != -1 {
		addr = addr[:idx]
	}

	if prefix <= 0 || prefix > 32 {
		return ""
	}

	ip := net.ParseIP(addr).To4()
	if ip == nil {
		return ""
	}

	mask := net.CIDRMask(prefix, 32)
	network := ip.Mask(mask)

	return fmt.Sprintf("%s/%d", network.String(), prefix)
}

// bastionDomainSuffix returns the domain suffix that should be appended to the
// bastion hostname to form its FQDN. Sourced from FQDNs.Base when set; empty
// otherwise (the VM then receives an unqualified hostname only).
func (m *Manager) bastionDomainSuffix() string {
	if m.config == nil || m.config.FQDNs == nil {
		return ""
	}

	return strings.TrimSpace(m.config.FQDNs.Base)
}

// bastionPublicKey returns the OpenSSH single-line public key the bastion VM
// should accept for the default user. Providers without a server-side
// keypair primitive (PVE, STACKIT) need the public half passed explicitly
// because nothing else knows the locally-generated value.
//
// Order of preference:
//
//  1. keypair_public_key output written by createKeyPair (canonical source).
//  2. <bloc>/ssh/id_ed25519.pub read from local disk (fallback if state was
//     wiped but the operator kept the keys).
func (m *Manager) bastionPublicKey() string {
	if val, err := m.stateManager.GetOutput("keypair_public_key"); err == nil {
		if pub, ok := val.(string); ok && strings.TrimSpace(pub) != "" {
			return strings.TrimSpace(pub)
		}
	}

	keyDir := config.OcfpSSHKeyDir(m.options.BlocName)
	pubPath := filepath.Join(keyDir, "id_ed25519.pub")

	data, err := os.ReadFile(pubPath) // #nosec G304 -- path components are from trusted config
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(data))
}

// bastionDefaultUsername returns the cloud-init default user the operator
// expects on the bastion. Configurable via the bloc's bastion.user field so
// each provider's image default ("ubuntu", "debian", "ec2-user", ...) can
// be honored without hardcoding.
func (m *Manager) bastionDefaultUsername() string {
	if m.config.Bastion.SSHUser != "" {
		return m.config.Bastion.SSHUser
	}

	return ""
}

// bastionOnLinkRoutes returns the destinations the bastion must reach on-link,
// from bastion.onLinkRoutes in the bloc config. Empty for every bloc that does
// not declare any, which is the expected case.
//
// This exists because a hand-added netplan file does not survive a
// reprovision, and losing it breaks `bosh create-env` silently at the
// stemcell-upload phase. Carrying the route through provisioning means the
// bastion comes back the same way it went down. It does not make the
// underlying asymmetry correct, and the config field's comment says so.
func (m *Manager) bastionOnLinkRoutes() []string {
	if m.config == nil {
		return nil
	}

	routes := m.config.Bastion.OnLinkRoutes
	if len(routes) == 0 {
		return nil
	}

	out := make([]string, 0, len(routes))

	for _, route := range routes {
		if route = strings.TrimSpace(route); route != "" {
			out = append(out, route)
		}
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

// bastionStaticIPPrefix returns the subnet prefix length the bastion VM
// should advertise as "local" — the parent vnet/network CIDR's prefix, not
// the per-AZ subnet ocfp carves out for accounting. PVE SDN simple zones
// present a single L3 subnet per vnet (e.g. 10.64.64.0/18); the gateway lives
// in that parent network. Pairing the bastion IP with a narrower mask (e.g.
// /20 from an AZ subnet, or the legacy /24 default) puts the gateway off-link
// and breaks egress. Zero means "let the provider default decide.".
func (m *Manager) bastionStaticIPPrefix() int {
	if m.config == nil {
		return 0
	}

	for _, cidr := range []string{m.config.Network.CIDR, m.config.Network.NetworkCIDR} {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}

		if _, ipnet, err := net.ParseCIDR(cidr); err == nil && ipnet != nil {
			ones, _ := ipnet.Mask.Size()
			if ones > 0 && ones <= 32 {
				return ones
			}
		}
	}

	return 0
}

// bastionGatewayIP returns the explicit default-gateway IP for the bastion's
// subnet when one was recorded by CreateSubnets — required for PVE static
// addressing (cloud-init ipconfig0 needs the gw= component to set a default
// route on the bastion's NIC).
func (m *Manager) bastionGatewayIP() string {
	subnetInfo, err := m.getBastionSubnetInfo()
	if err != nil || subnetInfo == nil {
		return ""
	}

	if gw, err := m.stateManager.GetOutput(fmt.Sprintf("subnet_%s_gateway", subnetInfo.Name)); err == nil {
		if s, ok := gw.(string); ok && s != "" {
			return s
		}
	}

	if subnetInfo.CIDR != "" {
		return CIDRGatewayIP(subnetInfo.CIDR)
	}

	return ""
}

func (m *Manager) attachBastionPublicIP(ctx context.Context, instanceID, bastionName string) error {
	netMgr := m.provider.NetworkManager()
	if netMgr == nil {
		return errNetworkManagerNotAvailable
	}

	// Try to find bastion public IP - first in state, then in cloud provider
	bastionIPName := bastionName

	bastionIP, err := m.stateManager.GetResource("public_ip", bastionIPName)
	if err != nil || bastionIP == nil {
		// Not in state - query cloud provider for public IP with job=bastion and index=0
		logger.Debugf("Bastion public IP not in state, checking cloud provider")

		publicIPs, err := netMgr.ListPublicIPs(ctx)
		if err != nil {
			return fmt.Errorf("failed to list public IPs: %w", err)
		}

		foundIP := m.matchPublicIP(publicIPs, bastionName, "bastion", 0)
		if foundIP == nil {
			return errBastionPublicIPNotFound
		}

		// Use the found public IP
		bastionIP = &state.Resource{
			ID: foundIP.ID,
			Properties: map[string]interface{}{
				"ip_address": foundIP.Address,
			},
		}
	} else {
		logger.Infof("Found bastion public IP in state: id=%s", bastionIP.ID)
	}

	publicIPID := bastionIP.ID
	logger.Infof("Attaching public IP %s to bastion instance %s", publicIPID, instanceID)

	err = netMgr.AssociateFloatingIP(ctx, publicIPID, instanceID)
	if err != nil {
		return fmt.Errorf("failed to associate public IP: %w", err)
	}

	logger.Infof("Successfully attached public IP to bastion")

	// Update the bastion state with the public IP address
	if ipAddr, ok := bastionIP.Properties["ip_address"].(string); ok {
		_ = m.stateManager.SetOutput("bastion_public_ip", ipAddr)
		logger.Infof("Bastion public IP: %s", ipAddr)
	}

	return nil
}

// ==============================================================================
// Image Resolution
// ==============================================================================

func (m *Manager) resolveImageID(ctx context.Context, imageNameOrID string) (string, error) {
	if strings.TrimSpace(imageNameOrID) == "" {
		return "", nil
	}

	// Check if already an ID
	if id, isID := m.checkIfImageID(imageNameOrID); isID {
		return id, nil
	}

	// Look up image by name
	return m.lookupImageByName(ctx, imageNameOrID)
}

func (m *Manager) checkIfImageID(imageNameOrID string) (string, bool) {
	// If it's already an AMI ID (starts with ami-), return as-is
	if strings.HasPrefix(imageNameOrID, "ami-") {
		return imageNameOrID, true
	}

	// If it's already a UUID (36 characters), return as-is
	if len(imageNameOrID) == 36 && !strings.Contains(imageNameOrID, " ") {
		return imageNameOrID, true
	}

	return "", false
}

func (m *Manager) lookupImageByName(ctx context.Context, imageNameOrID string) (string, error) {
	computeMgr := m.provider.ComputeManager()
	filters := m.buildImageFilters(imageNameOrID)

	images, err := computeMgr.ListImages(ctx, filters)
	if err != nil {
		return "", fmt.Errorf("failed to list images: %w", err)
	}

	// Try pattern match first (for AMI wildcards)
	if id, found := m.tryPatternMatch(filters, images, imageNameOrID); found {
		return id, nil
	}

	// Try exact and partial matches
	if id, found := m.tryNameMatches(images, imageNameOrID); found {
		return id, nil
	}

	// Auto-provision: if the missing name is a known PVE catalog template,
	// build it on the cluster and return the new VMID. Operators get a
	// recoverable lab instead of "image not found."
	if id, ok := m.tryAutoProvisionPVETemplate(ctx, imageNameOrID); ok {
		return id, nil
	}

	// Log debug info and return error
	m.logImageSearchResults(images, imageNameOrID)

	return "", errImageNotFoundWithName(imageNameOrID)
}

// tryAutoProvisionPVETemplate dispatches to the PVE provider's template
// provisioner when (a) the bloc targets PVE and (b) the missing name is in
// the OCFP-shipped template catalog. Returns the VMID as a decimal string
// (the form resolveImageID's caller expects).
func (m *Manager) tryAutoProvisionPVETemplate(ctx context.Context, name string) (string, bool) {
	if !shouldAutoProvisionTemplate(m.options.Provider, name) {
		return "", false
	}

	pveCompute, ok := m.provider.ComputeManager().(*pveclient.ComputeManager)
	if !ok {
		return "", false
	}

	logger.Infof("pve: template %q absent, auto-provisioning", name)

	vmid, err := pveCompute.ProvisionTemplate(ctx, name)
	if err != nil {
		logger.Errorf("pve: template auto-provision failed for %q: %v", name, err)

		return "", false
	}

	return strconv.Itoa(vmid), true
}

// shouldAutoProvisionTemplate decides whether the auto-provision path applies
// for the given provider + image name. Pure function for testability.
func shouldAutoProvisionTemplate(provider, name string) bool {
	if !strings.EqualFold(provider, "pve") {
		return false
	}

	_, known := pveclient.LookupCatalogSpec(name)

	return known
}

func (m *Manager) tryPatternMatch(filters map[string]string, images []*cpi.Image, imageNameOrID string) (string, bool) {
	nameFilter, hasNameFilter := filters["name"]
	if hasNameFilter && strings.Contains(nameFilter, "*") && len(images) > 0 {
		logger.Infof("Resolved image '%s' to '%s' (ID: %s)", imageNameOrID, images[0].Name, images[0].ID)

		return images[0].ID, true
	}

	return "", false
}

func (m *Manager) tryNameMatches(images []*cpi.Image, imageNameOrID string) (string, bool) {
	// Try exact match first
	for _, img := range images {
		if strings.EqualFold(img.Name, imageNameOrID) {
			logger.Infof("Resolved image '%s' to ID: %s", imageNameOrID, img.ID)

			return img.ID, true
		}
	}

	// Try partial match (case-insensitive)
	imageNameLower := strings.ToLower(imageNameOrID)
	for _, img := range images {
		if strings.Contains(strings.ToLower(img.Name), imageNameLower) {
			logger.Infof("Resolved image '%s' to '%s' (ID: %s)", imageNameOrID, img.Name, img.ID)

			return img.ID, true
		}
	}

	return "", false
}

func (m *Manager) logImageSearchResults(images []*cpi.Image, imageNameOrID string) {
	if len(images) == 0 {
		return
	}

	logger.Infof("No match for '%s'. First few images found:", imageNameOrID)

	for i, img := range images {
		if i >= maxDebugImagesDisplay {
			break
		}

		logger.Infof("  - %s (ID: %s)", img.Name, img.ID)
	}
}

func (m *Manager) buildImageFilters(imageNameOrID string) map[string]string {
	filters := make(map[string]string)

	// AWS-specific filters for Ubuntu images
	if strings.EqualFold(m.options.Provider, "aws") {
		imageNameLower := strings.ToLower(imageNameOrID)

		// Check if looking for Ubuntu
		if strings.Contains(imageNameLower, "ubuntu") {
			// Canonical's AWS account ID for Ubuntu AMIs
			filters["owner"] = "099720109477"
			filters["architecture"] = "x86_64"
			filters["root-device-type"] = "ebs"
			filters["virtualization-type"] = "hvm"

			// Build name pattern based on version (Ubuntu 24.04+ uses gp3, older use gp2)
			switch {
			case strings.Contains(imageNameLower, "24.04"):
				filters["name"] = "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-*"
			case strings.Contains(imageNameLower, "20.04"):
				filters["name"] = "ubuntu/images/hvm-ssd/ubuntu-focal-20.04-amd64-server-*"
			}
		}
	}

	return filters
}

// ==============================================================================
// Flavor Resolution
// ==============================================================================

// logStackitFlavors logs available flavors for STACKIT debugging.
func (m *Manager) logStackitFlavors(flavors []*cpi.Flavor, flavorNameOrID string) {
	if !strings.EqualFold(m.options.Provider, "stackit") {
		return
	}

	logger.Infof("STACKIT: Looking for flavor '%s', provider=%s", flavorNameOrID, m.options.Provider)
	logger.Infof("Available flavors count: %d", len(flavors))

	for _, flavor := range flavors {
		logger.Infof("  - Flavor: ID='%s', Name='%s', Disk=%dGB, VCPUs=%d, RAM=%dMB",
			flavor.ID, flavor.Name, flavor.Disk, flavor.VCPUs, flavor.RAM)
	}
}

// findMatchingFlavor looks for a flavor matching the given name or ID.
func (m *Manager) findMatchingFlavor(flavors []*cpi.Flavor, flavorNameOrID string, minDiskGB int) (string, bool) {
	for _, flavor := range flavors {
		if strings.EqualFold(m.options.Provider, "stackit") {
			logger.Debugf("Comparing flavor: requested='%s' vs ID='%s' or Name='%s'",
				flavorNameOrID, flavor.ID, flavor.Name)
		}

		if flavor.ID == flavorNameOrID || strings.EqualFold(flavor.Name, flavorNameOrID) {
			logger.Infof("Found matching flavor: ID='%s', Name='%s', Disk=%dGB", flavor.ID, flavor.Name, flavor.Disk)

			// For STACKIT, AWS, and GCP, boot disks are separate from machine size.
			// STACKIT API reports disk=1 for diskless flavors, AWS reports disk=0
			isDiskless := (strings.EqualFold(m.options.Provider, "stackit") && flavor.Disk <= 1) ||
				((strings.EqualFold(m.options.Provider, "aws") || strings.EqualFold(m.options.Provider, "gcp")) && flavor.Disk == 0)
			if isDiskless {
				logger.Infof("Using diskless flavor '%s' (will use boot volume/EBS)", flavor.ID)

				return flavor.ID, true
			}

			// For other providers or flavors with disk, check minimum size
			if flavor.Disk >= minDiskGB {
				logger.Infof("Using flavor '%s' with %d GB disk", flavor.ID, flavor.Disk)

				return flavor.ID, true
			}

			logger.Warnf("Specified flavor '%s' has insufficient disk (%d GB < %d GB required)",
				flavorNameOrID, flavor.Disk, minDiskGB)

			return "", false
		}
	}

	return "", false
}

// selectSmallestSuitableFlavor selects the smallest flavor meeting requirements.
func (m *Manager) selectSmallestSuitableFlavor(flavors []*cpi.Flavor, minDiskGB int) *cpi.Flavor {
	var selectedFlavor *cpi.Flavor

	isStackit := strings.EqualFold(m.options.Provider, "stackit")
	isSeparateBoot := strings.EqualFold(m.options.Provider, "aws") || strings.EqualFold(m.options.Provider, "gcp")

	for _, flavor := range flavors {
		suitable := false
		// STACKIT, AWS, and GCP support flavors with separate boot volumes.
		// STACKIT API reports disk=1 for diskless flavors, AWS reports disk=0
		isDiskless := (isStackit && flavor.Disk <= 1) || (isSeparateBoot && flavor.Disk == 0)
		if isDiskless {
			suitable = true
		} else if flavor.Disk >= minDiskGB {
			suitable = true
		}

		if suitable {
			if selectedFlavor == nil || flavor.VCPUs < selectedFlavor.VCPUs ||
				(flavor.VCPUs == selectedFlavor.VCPUs && flavor.RAM < selectedFlavor.RAM) {
				selectedFlavor = flavor
			}
		}
	}

	return selectedFlavor
}

func (m *Manager) resolveFlavorID(ctx context.Context, flavorNameOrID string) (string, error) {
	if strings.TrimSpace(flavorNameOrID) == "" {
		return "", nil
	}

	const minDiskGB = 3 // Minimum disk size in GB for Ubuntu images

	computeMgr := m.provider.ComputeManager()

	// For clouds with separate boot disks, try GetFlavor first.
	if id, found := m.tryGetFlavorDirect(ctx, computeMgr, flavorNameOrID, minDiskGB); found {
		return id, nil
	}

	// Fall back to listing and searching
	return m.searchFlavorInList(ctx, computeMgr, flavorNameOrID, minDiskGB)
}

func (m *Manager) tryGetFlavorDirect(ctx context.Context, computeMgr cpi.ComputeManager, flavorNameOrID string, minDiskGB int) (string, bool) {
	if !strings.EqualFold(m.options.Provider, "aws") && !strings.EqualFold(m.options.Provider, "stackit") && !strings.EqualFold(m.options.Provider, "gcp") {
		return "", false
	}

	flavor, err := computeMgr.GetFlavor(ctx, flavorNameOrID)
	if err != nil || flavor == nil {
		return "", false
	}

	// Check if suitable
	isDiskless := (strings.EqualFold(m.options.Provider, "stackit") && flavor.Disk <= 1) ||
		((strings.EqualFold(m.options.Provider, "aws") || strings.EqualFold(m.options.Provider, "gcp")) && flavor.Disk == 0)

	if isDiskless || flavor.Disk >= minDiskGB {
		logger.Infof("Using requested flavor: %s", flavorNameOrID)

		return flavorNameOrID, true
	}

	logger.Warnf("Flavor '%s' has insufficient disk (%d GB < %d GB required)", flavorNameOrID, flavor.Disk, minDiskGB)

	return "", false
}

func (m *Manager) searchFlavorInList(ctx context.Context, computeMgr cpi.ComputeManager, flavorNameOrID string, minDiskGB int) (string, error) {
	flavors, err := computeMgr.ListFlavors(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to list flavors: %w", err)
	}

	m.logStackitFlavors(flavors, flavorNameOrID)
	logger.Infof("Resolving flavor '%s' (total flavors: %d)", flavorNameOrID, len(flavors))

	// Check if the specified flavor exists
	if flavorID, found := m.findMatchingFlavor(flavors, flavorNameOrID, minDiskGB); found {
		logger.Infof("Using requested flavor: %s", flavorID)

		return flavorID, nil
	}

	logger.Warnf("Requested flavor '%s' not found or unsuitable, selecting smallest suitable flavor", flavorNameOrID)

	return m.selectFallbackFlavor(flavors, minDiskGB)
}

func (m *Manager) selectFallbackFlavor(flavors []*cpi.Flavor, minDiskGB int) (string, error) {
	selectedFlavor := m.selectSmallestSuitableFlavor(flavors, minDiskGB)
	if selectedFlavor == nil {
		if strings.EqualFold(m.options.Provider, "stackit") {
			return "", errNoSuitableFlavorWithDisk(minDiskGB)
		}

		return "", errNoFlavorWithDiskSize(minDiskGB)
	}

	m.logSelectedFlavor(selectedFlavor)

	return selectedFlavor.ID, nil
}

func (m *Manager) logSelectedFlavor(flavor *cpi.Flavor) {
	if flavor.Disk == 0 {
		logger.Infof("Selected STACKIT diskless flavor '%s' (vCPUs: %d, RAM: %d MB) - will use boot volume",
			flavor.ID, flavor.VCPUs, flavor.RAM)
	} else {
		logger.Infof("Selected flavor '%s' (vCPUs: %d, RAM: %d MB, Disk: %d GB) to meet disk requirements",
			flavor.ID, flavor.VCPUs, flavor.RAM, flavor.Disk)
	}
}

// ==============================================================================
// Key Pair Management
// ==============================================================================

func (m *Manager) createKeyPair(ctx context.Context) error {
	keypairName := m.options.BlocName + "-keypair"

	// This comes first, since what follows makes a new key pair, and deletes
	// the registered one, when it finds no private key on disk.
	err := m.restoreRecordedPrivateKey(ctx, keypairName)
	if err != nil {
		return err
	}

	// Check if keypair already exists in state
	existingKeypair, _ := m.stateManager.GetResource(state.ResourceTypeKeyPair, keypairName)
	if existingKeypair != nil {
		shouldSkip, err := m.verifyExistingKeypair(ctx, keypairName)
		if err != nil {
			return err
		}

		if shouldSkip {
			return nil
		}
	}

	return m.createNewKeyPair(ctx, keypairName)
}

// hasLocalPrivateKey reports whether the bloc's private key is on disk. A
// provider that makes key pairs itself can have an older bloc's RSA key
// registered, so there an id_rsa counts too. It returns an error when it
// can't tell, since a key that is there must never be taken for a missing one.
func (m *Manager) hasLocalPrivateKey() (bool, error) {
	names := []string{"id_ed25519"}
	if !m.providerUsesLocalKeypairs() {
		names = append(names, "id_rsa")
	}

	for _, name := range names {
		file := filepath.Join(config.OcfpSSHKeyDir(m.options.BlocName), name)

		_, err := os.Stat(file) // #nosec -- path components are from trusted config
		if err == nil {
			return true, nil
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("cannot tell whether the private key %s exists: %w", file, err)
		}
	}

	return false, nil
}

// restoreRecordedPrivateKey writes the bloc's recorded private key back to
// disk when its file is gone, so that no new key pair takes the place of the
// only copy left. It changes nothing when the recorded key can't be read, or
// when it isn't the one that the provider or the bootstrap state names.
func (m *Manager) restoreRecordedPrivateKey(ctx context.Context, keypairName string) error {
	recorded := strings.TrimSpace(m.config.Keys[keypairName])
	if recorded == "" {
		return nil
	}

	onDisk, err := m.hasLocalPrivateKey()
	if err != nil || onDisk {
		return err
	}

	keyFile := filepath.Join(config.OcfpSSHKeyDir(m.options.BlocName), "id_ed25519")

	refuse := func(why string) error {
		return fmt.Errorf("%w: %s. Put the key that opens the bastion in %s, or take %s out of %s if nothing uses it any more, and run this again",
			errRecordedKeyUnusable, why, keyFile, keypairName, config.StateFilePath())
	}

	publicKey, err := derivePublicKey([]byte(recorded))
	if err != nil {
		// The parser's own words are left out, since they are about a key.
		return refuse("ocfp can't read it")
	}

	registered, err := m.provider.ComputeManager().GetKeyPair(ctx, keypairName)

	switch {
	case err == nil && registered != nil:
		if !isPrivateHalfOf([]byte(recorded), registered.PublicKey) {
			return refuse("it isn't shown to be the one registered at " + m.providerDisplayName())
		}
	case !m.providerUsesLocalKeypairs():
		return refuse(fmt.Sprintf("%s didn't return the key pair %s to check it against (%v)", m.providerDisplayName(), keypairName, err))
	}

	listed, _ := m.stateManager.GetOutput("keypair_public_key")
	if public, _ := listed.(string); strings.TrimSpace(public) != "" && !isPrivateHalfOf([]byte(recorded), public) {
		return refuse("it isn't the one that the bloc's bootstrap state names")
	}

	_, _ = fmt.Fprintf(os.Stdout, "    • SSH private key for %s missing from disk, restoring the recorded one\n", keypairName)
	logger.Infof("Restoring the recorded private key of %s to %s", keypairName, keyFile)

	err = m.savePrivateKey(recorded, string(publicKey))
	if err != nil {
		return fmt.Errorf("failed to restore the recorded private key: %w", err)
	}

	return nil
}

// verifyExistingKeypair verifies if an existing keypair is valid in state, cloud, and locally.
// Returns (shouldSkip=true, nil) if keypair is fully valid and creation should be skipped.
// Returns (shouldSkip=false, nil) if keypair needs to be recreated.
// Returns (shouldSkip=false, err) if verification failed with an error.
func (m *Manager) verifyExistingKeypair(ctx context.Context, keypairName string) (bool, error) {
	// Check if local key file exists
	keyDir := config.OcfpSSHKeyDir(m.options.BlocName)
	keyFile := filepath.Join(keyDir, "id_ed25519")

	localKeyExists, err := m.hasLocalPrivateKey()
	if err != nil {
		return false, err
	}

	// Providers without a server-side keypair store (STACKIT, PVE) can never
	// answer GetKeyPair, so "in cloud" is meaningless for them: the local
	// private key is the source of truth. Treating the always-failing cloud
	// lookup as staleness would rotate the key every run and lock bootstrap
	// out of every VM created with the old public half.
	if m.providerUsesLocalKeypairs() {
		if localKeyExists {
			_, _ = fmt.Fprintf(os.Stdout, "    • SSH keypair %s already exists, skipping\n", keypairName)
			logger.Infof("Keypair %s exists in state and local file (provider has no keypair store) - skipping creation", keypairName)

			return true, nil
		}

		_, _ = fmt.Fprintf(os.Stdout, "    • SSH keypair %s in state but private key missing locally, recreating\n", keypairName)
		logger.Warnf("Keypair %s in state but %s missing - removing state entry and recreating", keypairName, keyFile)
		_ = m.stateManager.RemoveResource(state.ResourceTypeKeyPair, keypairName)

		return false, nil
	}

	// Verify keypair exists in cloud provider
	computeMgr := m.provider.ComputeManager()
	cloudKeypair, err := computeMgr.GetKeyPair(ctx, keypairName)

	if err == nil && cloudKeypair != nil {
		// Keypair exists in both state and cloud
		if localKeyExists {
			// Perfect: state, cloud, and local file all exist
			_, _ = fmt.Fprintf(os.Stdout, "    • SSH keypair %s already exists, skipping\n", keypairName)
			logger.Infof("Keypair %s already exists in state, cloud, and local file - skipping creation", keypairName)

			return true, nil
		}

		// Cloud keypair exists but local file missing - can't recover private key
		return false, m.handleOrphanedCloudKeypair(ctx, keypairName, keyFile, computeMgr)
	}

	// Keypair in state but NOT in cloud - state is stale
	m.handleStaleKeypairState(keypairName)

	return false, nil
}

// handleOrphanedCloudKeypair handles the case where a keypair exists in cloud but not locally.
func (m *Manager) handleOrphanedCloudKeypair(ctx context.Context, keypairName, keyFile string, computeMgr cpi.ComputeManager) error {
	logger.Warnf("Keypair %s exists in cloud but local private key not found at %s", keypairName, keyFile)
	_, _ = fmt.Fprintf(os.Stdout, "    • SSH keypair %s exists in cloud but private key missing locally\n", keypairName)
	_, _ = fmt.Fprintf(os.Stdout, "    • Cannot retrieve private key from cloud - deleting and recreating\n")

	// Delete from cloud and recreate
	deleteErr := computeMgr.DeleteKeyPair(ctx, keypairName)
	if deleteErr != nil {
		return fmt.Errorf("failed to delete orphaned keypair from cloud: %w", deleteErr)
	}

	// Remove from state
	_ = m.stateManager.RemoveResource(state.ResourceTypeKeyPair, keypairName)

	return nil
}

// handleStaleKeypairState handles the case where a keypair exists in state but not in cloud.
func (m *Manager) handleStaleKeypairState(keypairName string) {
	logger.Warnf("Keypair %s in state but not found in cloud - removing stale state entry", keypairName)
	_, _ = fmt.Fprintf(os.Stdout, "    • SSH keypair %s in state but not in cloud, recreating\n", keypairName)

	// Remove from state
	_ = m.stateManager.RemoveResource(state.ResourceTypeKeyPair, keypairName)
}

// createLocalKeyPair handles keypair creation for providers that lack a
// server-side keypair-mint primitive (STACKIT, PVE). The private half is
// generated locally and only the public half is uploaded; for PVE the public
// key is later injected at VM-create time via cloud-init.
// Returns (keypair, shouldSavePrivateKey, error).
// shouldSavePrivateKey is true when keys were newly generated, false when read from existing files.
func (m *Manager) createLocalKeyPair(ctx context.Context, computeMgr cpi.ComputeManager, keypairName string) (*cpi.KeyPair, bool, error) {
	// Generate SSH key pair locally (or read from existing files)
	privateKeyData, publicKeyData, wasReadFromFile, err := m.generateLocalSSHKeyPair()
	if err != nil {
		return nil, false, err
	}

	// This comes before anything changes at the provider, which would replace
	// the key registered there with the one on disk.
	if wasReadFromFile && !m.isRecordedPrivateKey(privateKeyData, keypairName) {
		return nil, false, fmt.Errorf("%w: %s and %s hold different ones, and the provider can't tell which is right. Find the key that opens the bastion, put it in both places, and run this again",
			errPrivateKeysDiffer, filepath.Join(config.OcfpSSHKeyDir(m.options.BlocName), "id_ed25519"), config.StateFilePath())
	}

	publicKeyStr := strings.TrimSpace(string(publicKeyData))

	logger.Debugf("generateLocalSSHKeyPair returned a private key of %d bytes", len(privateKeyData))
	logger.Debugf("generateLocalSSHKeyPair returned publicKeyStr: %s", publicKeyStr)
	logger.Debugf("Keys were read from existing file: %v", wasReadFromFile)

	// Check if keypair already exists at the provider
	existingKey, err := m.checkExistingLocalKeyPair(ctx, computeMgr, keypairName, publicKeyStr, privateKeyData)
	if err == nil && existingKey != nil {
		// Keypair exists and matches - don't save private key (already on disk)
		return existingKey, false, nil
	}

	// Import the public key to the provider
	err = m.importLocalPublicKey(ctx, computeMgr, keypairName, publicKeyStr)
	if err != nil {
		return nil, false, err
	}

	// Create a KeyPair object for consistency
	keypair := &cpi.KeyPair{
		ID:         keypairName, // STACKIT/PVE use name as ID
		Name:       keypairName,
		PublicKey:  publicKeyStr,
		PrivateKey: string(privateKeyData),
	}

	// Return the inverse of wasReadFromFile:
	// - If read from existing file (wasReadFromFile=true), DON'T save again (return false)
	// - If newly generated (wasReadFromFile=false), MUST save (return true)
	shouldSavePrivKey := !wasReadFromFile
	logger.Debugf("shouldSavePrivKey=%v (wasReadFromFile=%v)", shouldSavePrivKey, wasReadFromFile)

	return keypair, shouldSavePrivKey, nil
}

// generateLocalSSHKeyPair generates an Ed25519 SSH key pair and returns the private and public key data.
// Returns (privateKeyData, publicKeyData, wasReadFromExistingFile, error).
// wasReadFromExistingFile is true when keys were read from existing local files, false when newly generated.
func (m *Manager) generateLocalSSHKeyPair() ([]byte, []byte, bool, error) {
	// Check if local keypair already exists
	keyDir := config.OcfpSSHKeyDir(m.options.BlocName)
	existingKeyPath := filepath.Join(keyDir, "id_ed25519")
	existingPubPath := filepath.Join(keyDir, "id_ed25519.pub")

	// If local keypair exists, reuse it. Regenerating here would rotate the
	// key and lock bootstrap out of every VM created with the old public
	// half, so the private key on disk is always authoritative.
	_, keyStatErr := os.Stat(existingKeyPath) // #nosec -- path components are from trusted config
	if keyStatErr != nil && !errors.Is(keyStatErr, fs.ErrNotExist) {
		return nil, nil, false, fmt.Errorf("cannot tell whether the private key %s exists: %w", existingKeyPath, keyStatErr)
	}

	if keyStatErr == nil { //nolint:nestif // SSH key validation requires nested checks
		_, _ = fmt.Fprintf(os.Stdout, "      ↳ Using existing local ed25519 key pair...\n")

		privateKeyData, readErr := os.ReadFile(existingKeyPath) // #nosec G304 -- path is controlled
		if readErr != nil {
			return nil, nil, false, fmt.Errorf("failed to read existing private key: %w", readErr)
		}

		publicKeyData, readErr := os.ReadFile(existingPubPath) // #nosec G304 -- path is controlled
		if readErr != nil {
			// The .pub sidecar is missing (older releases only persisted the
			// private half). Derive it rather than rotating the pair, and
			// write it back so later runs read both files directly.
			publicKeyData, readErr = derivePublicKey(privateKeyData)
			if readErr != nil {
				return nil, nil, false, fmt.Errorf("existing private key %s is unusable (refusing to rotate it): %w", existingKeyPath, readErr)
			}

			writeErr := keyfile.WriteRecovered(existingPubPath, strings.TrimSpace(string(publicKeyData)))
			if writeErr != nil {
				logger.Warnf("Could not persist derived public key to %s: %v", existingPubPath, writeErr)
			}
		}

		// Return true to indicate keys were read from existing files - DON'T save them again!
		return privateKeyData, publicKeyData, true, nil
	}

	// No existing keypair - generate a new one
	// Ed25519 is more secure and efficient than RSA.
	_, _ = fmt.Fprintf(os.Stdout, "      ↳ Generating ed25519 key pair locally...\n")

	privateKeyData, publicKeyData, err := generateTemporaryKeyPair(ssh.NewKeyManager().GenerateKeyPair)
	if err != nil {
		return nil, nil, false, err
	}

	// Return false to indicate keys were newly generated - MUST save them!
	return privateKeyData, publicKeyData, false, nil
}

// generateTemporaryKeyPair has generate write a pair of files and returns what
// they hold. Each run has a private directory of its own, which is gone when
// it returns, so runs at the same moment can't take each other's files.
func generateTemporaryKeyPair(generate func(keyPath, keyType string, keySize int) error) ([]byte, []byte, error) {
	dir, err := os.MkdirTemp("", "ocfp-key-")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to make a directory for the new SSH key: %w", err)
	}

	defer func() {
		removeErr := os.RemoveAll(dir)
		if removeErr != nil {
			logger.Warnf("Could not remove %s, which can hold a private key: %v", dir, removeErr)
		}
	}()

	keyPath := filepath.Join(dir, "id_ed25519")

	err = generate(keyPath, "ed25519", 0)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate SSH keypair: %w", err)
	}

	privateKeyData, err := os.ReadFile(keyPath) // #nosec G304 -- path is generated internally
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read private key: %w", err)
	}

	publicKeyData, err := os.ReadFile(keyPath + ".pub") // #nosec G304 -- path is generated internally
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read public key: %w", err)
	}

	return privateKeyData, publicKeyData, nil
}

// checkExistingLocalKeyPair checks if a keypair already exists at the provider
// and returns it if found. If the remote keypair doesn't match the local public
// key, it deletes the remote keypair and returns nil to force regeneration and
// re-upload, ensuring bootstrap always works with synchronized keys.
func (m *Manager) checkExistingLocalKeyPair(ctx context.Context, computeMgr cpi.ComputeManager, keypairName, publicKeyStr string, privateKeyData []byte) (*cpi.KeyPair, error) {
	providerLabel := m.providerDisplayName()

	existingKey, getErr := computeMgr.GetKeyPair(ctx, keypairName)
	if getErr == nil && existingKey != nil {
		// Verify that the cloud public key matches our local public key
		localPubKey := strings.TrimSpace(publicKeyStr)
		cloudPubKey := strings.TrimSpace(existingKey.PublicKey)

		if localPubKey != cloudPubKey {
			// Keys don't match - delete cloud keypair and force regeneration
			logger.Warnf("Keypair %s exists at %s but public key doesn't match local key", keypairName, providerLabel)

			_, _ = fmt.Fprintf(os.Stdout, "      ↳ Keypair exists at %s but doesn't match local key\n", providerLabel)
			_, _ = fmt.Fprintf(os.Stdout, "      ↳ Deleting remote keypair and re-uploading local public key\n")

			// Delete the mismatched keypair from the provider
			deleteErr := computeMgr.DeleteKeyPair(ctx, keypairName)
			if deleteErr != nil {
				return nil, fmt.Errorf("failed to delete mismatched keypair from %s: %w", providerLabel, deleteErr)
			}

			logger.Infof("Deleted mismatched keypair %s from %s, will re-upload", keypairName, providerLabel)

			// Return nil to trigger re-upload of the local public key
			return nil, nil
		}

		// Keys match - reuse existing keypair
		logger.Infof("Keypair %s already exists at %s and matches local key, skipping import", keypairName, providerLabel)

		_, _ = fmt.Fprintf(os.Stdout, "      ↳ Keypair already exists at %s and matches local key, skipping upload\n", providerLabel)

		// Create a KeyPair object for consistency
		return &cpi.KeyPair{
			ID:         keypairName,
			Name:       keypairName,
			PublicKey:  publicKeyStr,
			PrivateKey: string(privateKeyData),
		}, nil
	}

	if getErr != nil {
		return nil, fmt.Errorf("failed to check existing keypair: %w", getErr)
	}

	return nil, nil
}

// importLocalPublicKey imports a locally-generated public key to the provider,
// handling conflicts gracefully.
func (m *Manager) importLocalPublicKey(ctx context.Context, computeMgr cpi.ComputeManager, keypairName, publicKeyStr string) error {
	providerLabel := m.providerDisplayName()

	_, _ = fmt.Fprintf(os.Stdout, "      ↳ Uploading public key to %s...\n", providerLabel)

	err := computeMgr.ImportKeyPair(ctx, keypairName, publicKeyStr)
	if err != nil {
		// Check if it's a conflict error (already exists)
		if strings.Contains(err.Error(), "409") || strings.Contains(err.Error(), "already exists") {
			logger.Infof("Keypair %s already exists at %s (conflict), continuing", keypairName, providerLabel)

			_, _ = fmt.Fprintf(os.Stdout, "      ↳ Keypair already exists at %s (continuing)\n", providerLabel)

			return nil
		}

		return fmt.Errorf("failed to import keypair to %s: %w", providerLabel, err)
	}

	_, _ = fmt.Fprintf(os.Stdout, "      ↳ Public key imported to %s successfully\n", providerLabel)

	return nil
}

// providerDisplayName returns a human-readable label for the current provider,
// used in operator-facing log/console output. Falls back to "provider" when no
// provider is configured.
func (m *Manager) providerDisplayName() string {
	switch strings.ToLower(m.options.Provider) {
	case "":
		return "provider"
	case "pve":
		return "PVE"
	case "aws":
		return "AWS"
	case "gcp":
		return "GCP"
	case "stackit":
		return "STACKIT"
	default:
		return m.options.Provider
	}
}

// saveKeyPairToState saves the keypair to state and sets outputs.
func (m *Manager) saveKeyPairToState(keypair *cpi.KeyPair, keypairName string) error {
	err := m.stateManager.AddResource(&state.Resource{
		ID:       keypair.ID,
		Type:     state.ResourceTypeKeyPair,
		Name:     keypairName,
		Provider: m.options.Provider,
		State:    string(cpi.ResourceStateActive),
		Properties: map[string]interface{}{
			"public_key":  keypair.PublicKey,
			"fingerprint": keypair.Fingerprint,
		},
		Tags:      m.baseTags(),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	})
	if err != nil {
		return fmt.Errorf("failed to save keypair to state: %w", err)
	}

	// Set outputs
	_ = m.stateManager.SetOutput("keypair_name", keypairName)
	_ = m.stateManager.SetOutput("keypair_id", keypair.ID)
	_ = m.stateManager.SetOutput("keypair_public_key", keypair.PublicKey)
	_ = m.stateManager.SetOutput("keypair_fingerprint", keypair.Fingerprint)

	return nil
}

// handleDuplicateKeyPair handles the case where a keypair already exists in AWS.
// If we have the local keypair, we reuse it. Otherwise, we delete and recreate.
// Returns the keypair and a boolean indicating whether the private key should be saved.
func (m *Manager) handleDuplicateKeyPair(ctx context.Context, computeMgr cpi.ComputeManager, keypairName string) (*cpi.KeyPair, bool, error) {
	keyDir := config.OcfpSSHKeyDir(m.options.BlocName)
	keyFile := filepath.Join(keyDir, "id_ed25519")

	// Check if we have the local keypair (Ed25519 preferred)
	_, edStatErr := os.Stat(keyFile) // #nosec -- path components are from trusted config
	if edStatErr != nil && !errors.Is(edStatErr, fs.ErrNotExist) {
		return nil, false, fmt.Errorf("cannot tell whether the private key %s exists: %w", keyFile, edStatErr)
	}

	if edStatErr == nil {
		// Local keypair exists - fetch from AWS and reuse
		_, _ = fmt.Fprintf(os.Stdout, "    • SSH keypair %s already exists in AWS and local key found, reusing\n", keypairName)
		logger.Infof("Keypair %s already exists in AWS and local key found at %s, reusing", keypairName, keyFile)

		keypair, err := computeMgr.GetKeyPair(ctx, keypairName)
		if err != nil {
			return nil, false, fmt.Errorf("failed to get existing keypair from AWS: %w", err)
		}

		// Return false to skip saving private key (it already exists locally)
		return keypair, false, nil
	}

	// Check for RSA key fallback (pre-existing deployments)
	rsaKeyFile := filepath.Join(keyDir, "id_rsa")

	_, rsaStatErr := os.Stat(rsaKeyFile) // #nosec -- path components are from trusted config
	if rsaStatErr != nil && !errors.Is(rsaStatErr, fs.ErrNotExist) {
		return nil, false, fmt.Errorf("cannot tell whether the private key %s exists: %w", rsaKeyFile, rsaStatErr)
	}

	if rsaStatErr == nil {
		// Local RSA keypair exists - fetch from AWS and reuse
		_, _ = fmt.Fprintf(os.Stdout, "    • SSH keypair %s already exists in AWS and local RSA key found, reusing\n", keypairName)
		logger.Infof("Keypair %s already exists in AWS and local RSA key found at %s, reusing", keypairName, rsaKeyFile)

		keypair, err := computeMgr.GetKeyPair(ctx, keypairName)
		if err != nil {
			return nil, false, fmt.Errorf("failed to get existing keypair from AWS: %w", err)
		}

		// Return false to skip saving private key (it already exists locally)
		return keypair, false, nil
	}

	// Local keypair doesn't exist - delete from AWS and recreate
	_, _ = fmt.Fprintf(os.Stdout, "    • SSH keypair %s exists in AWS but no local key found, deleting and recreating\n", keypairName)
	logger.Infof("Keypair %s exists in AWS but no local key found, deleting and recreating", keypairName)

	err := computeMgr.DeleteKeyPair(ctx, keypairName)
	if err != nil {
		return nil, false, fmt.Errorf("failed to delete existing keypair from AWS: %w", err)
	}

	// Recreate the keypair
	keypair, err := computeMgr.CreateKeyPair(ctx, &cpi.KeyPairRequest{
		Name:    keypairName,
		KeyType: "ed25519",
		Tags:    m.baseTags(),
	})
	if err != nil {
		return nil, false, fmt.Errorf("failed to recreate keypair: %w", err)
	}

	// Return true to save the new private key
	return keypair, true, nil
}

func (m *Manager) createNewKeyPair(ctx context.Context, keypairName string) error {
	_, _ = fmt.Fprintf(os.Stdout, "    • Creating SSH keypair %s (ed25519)...\n", keypairName)
	logger.Infof("Creating keypair: name=%s", keypairName)

	keypair, shouldSavePrivKey, err := m.createKeypairWithProvider(ctx, keypairName)
	if err != nil {
		return err
	}

	switch {
	case shouldSavePrivKey:
		err = m.savePrivateKeyAndConfig(keypair.PrivateKey, keypair.PublicKey, keypairName)
	case !m.providerUsesLocalKeypairs():
		err = m.recordRegisteredPrivateKey(keypair, keypairName)
	}

	if err != nil {
		return err
	}

	err = m.saveKeyPairToState(keypair, keypairName)
	if err != nil {
		return err
	}

	logger.Infof("Keypair created successfully: id=%s", keypair.ID)

	return nil
}

// createKeypairWithProvider creates a keypair using the appropriate provider logic.
func (m *Manager) createKeypairWithProvider(ctx context.Context, keypairName string) (*cpi.KeyPair, bool, error) {
	computeMgr := m.provider.ComputeManager()

	// STACKIT and PVE both lack a server-side keypair primitive — the
	// provider has no CreateKeyPair API; keys are generated locally and the
	// public half is injected at VM-create time (STACKIT via the keypair
	// service, PVE via cloud-init). Route both through the local-gen path.
	if m.providerUsesLocalKeypairs() {
		return m.createLocalKeyPair(ctx, computeMgr, keypairName)
	}

	return m.createStandardKeyPair(ctx, computeMgr, keypairName)
}

// providerUsesLocalKeypairs reports whether the current provider expects
// keypairs to be generated locally and have only the public half imported
// (rather than calling the provider's CreateKeyPair to mint a new pair).
func (m *Manager) providerUsesLocalKeypairs() bool {
	switch strings.ToLower(m.options.Provider) {
	case "stackit", "pve", "gcp":
		return true
	}

	return false
}

// createStandardKeyPair creates a keypair for non-STACKIT providers.
func (m *Manager) createStandardKeyPair(ctx context.Context, computeMgr cpi.ComputeManager, keypairName string) (*cpi.KeyPair, bool, error) {
	keypair, err := computeMgr.CreateKeyPair(ctx, &cpi.KeyPairRequest{
		Name:    keypairName,
		KeyType: "ed25519",
		Tags:    m.baseTags(),
	})
	if err == nil {
		return keypair, true, nil
	}

	if !strings.Contains(err.Error(), "InvalidKeyPair.Duplicate") {
		return nil, false, fmt.Errorf("failed to create keypair: %w", err)
	}

	keypair, shouldSavePrivKey, err := m.handleDuplicateKeyPair(ctx, computeMgr, keypairName)
	if err != nil {
		return nil, false, fmt.Errorf("failed to handle duplicate keypair: %w", err)
	}

	return keypair, shouldSavePrivKey, nil
}

// savePrivateKeyAndConfig saves the key pair to files and the private key to
// state.yml. The order decides what the next run finds when the second of
// the two fails. A key pair that ocfp made itself is recorded first, so that
// a failed record leaves no key on disk and the next run makes a pair again.
// One that the provider made goes to disk first, where the next run finds it
// and proves it by the provider's public half.
func (m *Manager) savePrivateKeyAndConfig(privateKey, publicKey, keypairName string) error {
	if strings.TrimSpace(privateKey) == "" {
		return fmt.Errorf("failed to save private key: %w", errEmptyPrivateKey)
	}

	recordFirst := m.providerUsesLocalKeypairs()
	if recordFirst {
		err := m.recordPrivateKey(privateKey, keypairName)
		if err != nil {
			return err
		}
	}

	err := m.savePrivateKey(privateKey, publicKey)
	if err != nil {
		return fmt.Errorf("failed to save private key: %w", err)
	}

	if recordFirst {
		return nil
	}

	return m.recordPrivateKey(privateKey, keypairName)
}

// recordPrivateKey records the private key in state.yml. A load of the config
// takes the key that state.yml holds over any other, so a key that cannot be
// recorded is an error: the bloc's old key would come back in its place.
func (m *Manager) recordPrivateKey(privateKey, keypairName string) error {
	keys := maps.Clone(m.config.Keys)
	if keys == nil {
		keys = make(map[string]string)
	}

	keys[keypairName] = privateKey

	err := config.SaveBlocKeys(m.options.BlocName, keys)
	if err != nil {
		return fmt.Errorf("failed to record the private key in %s, so ocfp would go on using the bloc's old one: %w", config.StateFilePath(), err)
	}

	m.config.Keys = keys

	logger.Infof("Saved SSH key to state file for portability")

	return nil
}

// isRecordedPrivateKey reports whether privateKey is the one recorded for the
// bloc. It is also true for a bloc with no key recorded.
func (m *Manager) isRecordedPrivateKey(privateKey []byte, keypairName string) bool {
	recorded := strings.TrimSpace(m.config.Keys[keypairName])
	if recorded == "" || recorded == strings.TrimSpace(string(privateKey)) {
		return true
	}

	// The same key can be written in more than one form.
	have, err := derivePublicKey(privateKey)
	if err != nil {
		return false
	}

	want, err := derivePublicKey([]byte(recorded))

	return err == nil && bytes.Equal(have, want)
}

// recordRegisteredPrivateKey brings state.yml up to date with a private key
// that was already on disk. An earlier run can have written the key there and
// then failed to record it, which leaves an older key in state.yml. The key on
// disk can also be the stale one, so it replaces the recorded key only when
// its public half is the one registered at the provider. A bloc with no key
// recorded stays that way.
func (m *Manager) recordRegisteredPrivateKey(registered *cpi.KeyPair, keypairName string) error {
	keyDir := config.OcfpSSHKeyDir(m.options.BlocName)
	keyFile := filepath.Join(keyDir, "id_ed25519")

	data, err := os.ReadFile(keyFile) // #nosec G304 -- path components are from trusted config
	if errors.Is(err, fs.ErrNotExist) {
		keyFile = filepath.Join(keyDir, "id_rsa")
		data, err = os.ReadFile(keyFile) // #nosec G304 -- path components are from trusted config
	}

	if err != nil {
		return fmt.Errorf("failed to read the bloc's private key: %w", err)
	}

	if m.isRecordedPrivateKey(data, keypairName) {
		return nil
	}

	if !isPrivateHalfOf(data, registered.PublicKey) {
		return fmt.Errorf("%w: %s and %s hold different ones, and %s doesn't show that the one on disk is registered there as %s. Find the key that opens the bastion, put it in both places, and run this again",
			errPrivateKeysDiffer, keyFile, config.StateFilePath(), m.providerDisplayName(), keypairName)
	}

	return m.recordPrivateKey(string(data), keypairName)
}

// isPrivateHalfOf reports whether privateKey is the private half of publicKey,
// which is in the authorized_keys form. A key's comment plays no part.
func isPrivateHalfOf(privateKey []byte, publicKey string) bool {
	registered, _, _, _, err := cryptossh.ParseAuthorizedKey([]byte(publicKey)) //nolint:dogsled // only the key and the error are needed
	if err != nil {
		return false
	}

	derived, err := derivePublicKey(privateKey)

	return err == nil && bytes.Equal(derived, cryptossh.MarshalAuthorizedKey(registered))
}

func (m *Manager) savePrivateKey(privateKey, publicKey string) error {
	if strings.TrimSpace(privateKey) == "" {
		return errEmptyPrivateKey
	}

	keyDir := config.OcfpSSHKeyDir(m.options.BlocName)
	keyFile := filepath.Join(keyDir, "id_ed25519")

	logger.Debugf("savePrivateKey called with a private key of %d bytes for %s", len(privateKey), keyFile)

	// Create directory if it doesn't exist
	err := os.MkdirAll(keyDir, sshKeyDirMode) // #nosec -- path components are from trusted config
	if err != nil {
		return fmt.Errorf("failed to create SSH key directory: %w", err)
	}

	// Each half goes in place whole, through a synced temporary file and a
	// rename. ocfp refuses to replace a private key it cannot parse, so a
	// half-written one would leave the bloc stuck, and another run that read
	// it part way through the write would fail.
	err = keyfile.WriteRecovered(keyFile, strings.TrimRight(privateKey, "\n"))
	if err != nil {
		return fmt.Errorf("failed to write private key: %w", err)
	}

	// Write the .pub sidecar too — generateLocalSSHKeyPair keys reuse off the
	// pair on disk, so a missing public half must not force a rotation on the
	// next bootstrap run.
	if pub := strings.TrimSpace(publicKey); pub != "" {
		pubFile := keyFile + ".pub"

		err = keyfile.WriteRecovered(pubFile, pub)
		if err != nil {
			return fmt.Errorf("failed to write public key: %w", err)
		}
	}

	logger.Infof("Private key saved to: %s", keyFile)

	_, _ = fmt.Fprintf(os.Stdout, "      ↳ Private key saved to: %s\n", keyFile)

	return nil
}

// derivePublicKey recovers the authorized_keys form of the public half from
// an unencrypted OpenSSH private key.
func derivePublicKey(privateKeyData []byte) ([]byte, error) {
	signer, err := cryptossh.ParsePrivateKey(privateKeyData)
	if err != nil {
		return nil, fmt.Errorf("parsing private key: %w", err)
	}

	return cryptossh.MarshalAuthorizedKey(signer.PublicKey()), nil
}

// ==============================================================================
// Bastion State Management
// ==============================================================================

func (m *Manager) saveBastionToState(instance *cpi.Instance, bastionName string) error {
	err := m.stateManager.AddResource(&state.Resource{
		ID:       instance.ID,
		Type:     state.ResourceTypeInstance,
		Name:     bastionName,
		Provider: m.options.Provider,
		State:    string(cpi.ResourceStateActive),
		Properties: map[string]interface{}{
			"flavor":          instance.Flavor,
			"image":           instance.Image,
			"private_ip":      instance.PrivateIP,
			"public_ip":       instance.PublicIP,
			"keypair":         instance.KeyPair,
			"subnet_id":       instance.SubnetID,
			"security_groups": instance.SecurityGroups,
		},
		Tags:      m.baseTags(),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	})
	if err != nil {
		return fmt.Errorf("failed to save bastion to state: %w", err)
	}

	// Add dependencies
	subnetName := m.getDefaultSubnetName()
	m.addBastionDependencies(bastionName, subnetName)

	// Save outputs
	m.saveBastionOutputs(instance)

	return nil
}

func (m *Manager) addBastionDependencies(bastionName, subnetName string) {
	_ = m.stateManager.AddDependency("instance."+bastionName, "subnet."+subnetName)
	_ = m.stateManager.AddDependency("instance."+bastionName, "security_group."+m.options.BlocName+"-bastion")
	_ = m.stateManager.AddDependency("instance."+bastionName, "keypair."+m.options.BlocName+"-keypair")
}

func (m *Manager) getDefaultSubnetName() string {
	return m.options.BlocName + "-ocfp-0"
}

func (m *Manager) saveBastionOutputs(instance *cpi.Instance) {
	_ = m.stateManager.SetOutput("bastion_id", instance.ID)
	_ = m.stateManager.SetOutput("bastion_private_ip", instance.PrivateIP)

	if instance.PublicIP != "" {
		_ = m.stateManager.SetOutput("bastion_public_ip", instance.PublicIP)
	}

	// bastion_ssh_host is the address `ocfp ssh bastion` should connect to.
	// Providers like PVE in bridge mode have no public IP — the bastion is
	// reachable on its private LAN/Tailscale address, and that becomes the
	// SSH target. For providers with public IPs (AWS, STACKIT), keep using
	// the public address so external operators can connect.
	sshHost := bastionSSHHost(instance)
	if sshHost != "" {
		_ = m.stateManager.SetOutput("bastion_ssh_host", sshHost)
	}

	_ = m.stateManager.SetOutput("bastion_flavor", instance.Flavor)
	_ = m.stateManager.SetOutput("bastion_image", instance.Image)

	// SSH connection info
	if instance.PublicIP != "" {
		// Determine which key file to use (prefer ed25519, fallback to rsa)
		keyFile := "id_ed25519"

		keyDir := config.OcfpSSHKeyDir(m.options.BlocName)

		//nolint:noinlineerr // Idiomatic file existence check for key type fallback
		if _, err := os.Stat(filepath.Join(keyDir, "id_ed25519")); err != nil { // #nosec -- path components are from trusted config
			// Check for RSA key fallback
			if _, err := os.Stat(filepath.Join(keyDir, "id_rsa")); err == nil { // #nosec -- path components are from trusted config
				keyFile = "id_rsa"
			}
		}

		sshCommand := fmt.Sprintf("ssh -i %s ubuntu@%s", filepath.Join(keyDir, keyFile), instance.PublicIP)
		_ = m.stateManager.SetOutput("bastion_ssh_command", sshCommand)
	}
}

// ==============================================================================
// Utility Functions
// ==============================================================================

// bastionSSHHost picks the right address for `ocfp ssh bastion` to dial.
// Public/floating addresses win when available so external operators can
// connect from anywhere; otherwise the private address is used (PVE bridge
// mode, on-prem deployments reachable via VPN/Tailscale).
func bastionSSHHost(instance *cpi.Instance) string {
	for _, candidate := range []string{instance.PublicIP, instance.FloatingIP, instance.PrivateIP} {
		if candidate != "" {
			return candidate
		}
	}

	return ""
}

func generateBastionUserData(_cfg *config.Config) string {
	return `#!/bin/bash
# Bootstrap bastion instance
apt-get update
apt-get install -y build-essential zlib1g-dev ruby ruby-dev openssl libxslt1-dev libxml2-dev libssl-dev libreadline-dev libyaml-dev libsqlite3-dev sqlite3
`
}

// ==============================================================================
// Display Functions
// ==============================================================================

func (m *Manager) recordBastionCreationFailure(instance *cpi.Instance, bastionName string, err error) error {
	if instance != nil && instance.ID != "" {
		// The VM exists and may already answer on the bastion's
		// addresses with new host keys, and a rerun stops on the
		// recorded failure instead of reaching the clear in
		// CreateBastion.
		m.forgetBastionHostKeys(instance, bastionName)

		if saveErr := m.saveBastionToState(instance, bastionName); saveErr != nil {
			return fmt.Errorf("bastion creation: %w; record recovery: %w", err, saveErr)
		}

		res, getErr := m.stateManager.GetResource(state.ResourceTypeInstance, bastionName)
		if getErr != nil {
			return fmt.Errorf("bastion creation: %w; recovery state: %w", err, getErr)
		}

		res.Properties["creation_pending"] = true
		if saveErr := m.stateManager.UpdateResource(res); saveErr != nil {
			return fmt.Errorf("bastion creation: %w; recovery state: %w", err, saveErr)
		}

		if saveErr := m.stateManager.Save(); saveErr != nil {
			return fmt.Errorf("bastion creation: %w; save recovery: %w", err, saveErr)
		}
	}

	return fmt.Errorf("failed to create bastion instance: %w", err)
}
