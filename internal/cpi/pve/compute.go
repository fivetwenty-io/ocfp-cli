package pve

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/tasks"
)

const (
	// nodeStatusOnline is the status value for an online Proxmox node.
	nodeStatusOnline = "online"

	// Task wait timeouts in seconds.
	taskTimeoutClone   = 300 // 5 minutes for clone operations
	taskTimeoutDefault = 120 // 2 minutes for standard operations
	taskTimeoutDestroy = 600 // 10 minutes, because a destroy also frees the guest's disks

	// Flavor preset resource values.
	flavorSmallRAM    = 1024
	flavorSmallDisk   = 10
	flavorMedCPU      = 2
	flavorMedRAM      = 2048
	flavorMedDisk     = 20
	flavorLargeCPU    = 4
	flavorLargeRAM    = 4096
	flavorLargeDisk   = 40
	flavorXLCPU       = 8
	flavorXLRAM       = 8192
	flavorXLDisk      = 80
	flavorBastionCPU  = 2
	flavorBastionRAM  = 8192
	flavorBastionDisk = 50
	// flavorBosh* constants are sized for a BOSH Director that runs UAA,
	// CredHub, Postgres, NATS, and a blobstore under CF deploy load.
	// 16 GiB RAM avoids OOM during package-upload bursts; 128 GiB disk
	// gives compiler packages headroom; 8 vCPU keeps the compiler API
	// responsive. Values sourced from lab manifests/bosh/vars.yml.
	flavorBoshCPU  = 8      // unit: count
	flavorBoshRAM  = 16384  // unit: MiB
	flavorBoshDisk = 131072 // unit: MiB
	// flavorArtifactsCPU is the artifacts VM default vCPU count. RustFS is
	// memory-bound, not CPU-bound, and a single-node artifacts host serves
	// low-concurrency BOSH release/stemcell traffic; 2 vCPUs is sufficient.
	// Operators with heavier concurrency can override via config.Artifacts.CPU.
	flavorArtifactsCPU = 2
	// flavorArtifactsRAM is the artifacts VM default memory. 4 GiB is enough
	// for a RustFS instance with a single ZFS pool; operators that need more
	// (heavy concurrency, large object workloads) can override via
	// config.Artifacts.MemoryMiB.
	flavorArtifactsRAM  = 4096 // unit: MiB
	flavorArtifactsDisk = 50

	// vmStopDelay is the time to wait after stopping a VM before deleting it.
	vmStopDelay = 2 * time.Second

	// flavorSizingMaxAttempts bounds the verify-and-retry loop in
	// applyFlavorSizing. A freshly cloned VM can briefly ignore or revert a
	// config write while the clone finalizes, so the first PUT may not stick.
	flavorSizingMaxAttempts = 5
	// flavorSizingRetryDelay is the settle wait between sizing PUT attempts.
	flavorSizingRetryDelay = 2 * time.Second

	// defaultPVECloudInitDNS is the nameserver string PVE applies to a VM's
	// cloud-init when the request omits DNSServers. Without an explicit value,
	// PVE falls back to the host's /etc/resolv.conf — which a host-side
	// tailscaled running with accept-dns=true overwrites with MagicDNS
	// (100.100.100.100). New VMs then inherit that unreachable resolver and
	// can't bootstrap their own tailnet join. Public resolvers keep first boot
	// unconditional regardless of the host's tailscale state.
	defaultPVECloudInitDNS = "1.1.1.1 8.8.8.8"
)

// ComputeManager handles Proxmox compute operations.
type ComputeManager struct {
	client *Client

	// snippetStorages caches the per-node lookup of snippet-capable storage
	// pools so we don't re-walk /nodes/{node}/storage for every VM created
	// in a session. See resolveSnippetStorage.
	snippetStorages *snippetStorageCache

	// seedTemplateVMFunc, when set, replaces seedTemplateVM in
	// runSeedTemplateVM. Test-only seam: seedTemplateVM drives real
	// termproxy network I/O, and tests need to substitute a fake for it
	// without touching the network. It receives the spec so tests can see
	// which seed steps the template asks for. Nil in production.
	seedTemplateVMFunc func(ctx context.Context, node string, vmid int, password string, spec TemplateSpec) error
}

// Flavor presets for Proxmox (no native flavor concept).
//
//nolint:gochecknoglobals // package-level lookup table for flavor presets
var flavorPresets = map[string]*cpi.Flavor{
	"small": {
		ID:          "small",
		Name:        "Small",
		VCPUs:       1,
		RAM:         flavorSmallRAM,
		Disk:        flavorSmallDisk,
		Description: "Small instance: 1 vCPU, 1GB RAM, 10GB disk",
	},
	"medium": {
		ID:          "medium",
		Name:        "Medium",
		VCPUs:       flavorMedCPU,
		RAM:         flavorMedRAM,
		Disk:        flavorMedDisk,
		Description: "Medium instance: 2 vCPUs, 2GB RAM, 20GB disk",
	},
	"large": {
		ID:          "large",
		Name:        "Large",
		VCPUs:       flavorLargeCPU,
		RAM:         flavorLargeRAM,
		Disk:        flavorLargeDisk,
		Description: "Large instance: 4 vCPUs, 4GB RAM, 40GB disk",
	},
	"xlarge": {
		ID:          "xlarge",
		Name:        "Extra Large",
		VCPUs:       flavorXLCPU,
		RAM:         flavorXLRAM,
		Disk:        flavorXLDisk,
		Description: "Extra large instance: 8 vCPUs, 8GB RAM, 80GB disk",
	},
	"bastion": {
		ID:          "bastion",
		Name:        "Bastion",
		VCPUs:       flavorBastionCPU,
		RAM:         flavorBastionRAM,
		Disk:        flavorBastionDisk,
		Description: "Bastion host: 2 vCPUs, 8GB RAM, 50GB disk",
	},
	"bosh": {
		ID:          "bosh",
		Name:        "BOSH Director",
		VCPUs:       flavorBoshCPU,
		RAM:         flavorBoshRAM,
		Disk:        flavorBoshDisk,
		Description: "BOSH Director: 8 vCPUs, 16GB RAM, 128GB disk",
	},
	"artifacts": {
		ID:          "artifacts",
		Name:        "Artifacts (RustFS)",
		VCPUs:       flavorArtifactsCPU,
		RAM:         flavorArtifactsRAM,
		Disk:        flavorArtifactsDisk,
		Description: "Artifacts (RustFS) host: 2 vCPUs, 4GB RAM, 50GB disk",
	},
}

// FlavorNames is the name of every flavor preset, in order. A VM can be made
// of no other flavor.
func FlavorNames() []string {
	return slices.Sorted(maps.Keys(flavorPresets))
}

// CreateInstance creates a new QEMU VM.
func (m *ComputeManager) CreateInstance(ctx context.Context, req *cpi.InstanceRequest) (*cpi.Instance, error) {
	logger.WithOperation("CreateInstance").Infof("Creating VM: %s", req.Name)

	// Get flavor specs
	preset, ok := flavorPresets[req.Flavor]
	if !ok {
		return nil, ErrFlavorNotFound(req.Flavor)
	}

	flavor := effectiveFlavor(preset, req)

	// Select optimal node for the VM
	node, err := m.client.selectOptimalNode(ctx, flavor.VCPUs, flavor.RAM)
	if err != nil {
		return nil, fmt.Errorf("failed to select node: %w", err)
	}

	// A VM that takes back a disk goes where the disk is.
	if req.Node != "" {
		node = req.Node
	}

	// Get next available VMID
	vmid, err := m.getNextVMID(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get next VMID: %w", err)
	}

	// Determine disk size
	diskSize := flavor.Disk
	if req.BootVolumeSize > 0 {
		diskSize = req.BootVolumeSize
	}

	storage := m.client.config.DefaultStorage

	// Create the VM either from template or blank
	if req.Image != "" {
		err = m.createFromTemplate(ctx, node, vmid, diskSize, storage, flavor, req)
	} else {
		err = m.createBlankVM(ctx, node, vmid, diskSize, storage, flavor, req)
	}

	if err != nil {
		return nil, err
	}

	return m.finalizeAndStartVM(ctx, node, vmid, req)
}

// vmDiskKeyPattern matches the config keys that hold a disk volid. The bus
// slots (scsi0, virtio1, ide2, sata0) carry attached disks; the unusedN slots
// carry disks the guest still owns after being detached from a bus.
var vmDiskKeyPattern = regexp.MustCompile(`^(scsi|virtio|ide|sata|unused)\d+$`)

// parseVMVolumeIDs returns the volids of every disk a VM config references,
// attached or merely owned. PVE writes a disk as "<volid>,size=64G", so the
// volid is whatever precedes the first comma. The cloud-init drive on ide2 and
// the detached disks in unusedN slots both count: a guest owns them, and a
// caller deleting that guest's storage has to know about them.
func parseVMVolumeIDs(config map[string]interface{}) []string {
	volIDs := make([]string, 0, len(config))

	for key, value := range config {
		if !vmDiskKeyPattern.MatchString(key) {
			continue
		}

		raw, ok := value.(string)
		if !ok {
			continue
		}

		volID, _, _ := strings.Cut(raw, ",")

		volID = strings.TrimSpace(volID)
		if volID == "" || strings.EqualFold(volID, "none") {
			continue
		}

		volIDs = append(volIDs, volID)
	}

	sort.Strings(volIDs)

	return volIDs
}

// GetInstance retrieves a VM by ID.
func (m *ComputeManager) GetInstance(ctx context.Context, id string) (*cpi.Instance, error) {
	vmid, err := strconv.Atoi(id)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidVMID, id)
	}

	node, err := m.findVMNode(ctx, vmid)
	if err != nil {
		return nil, err
	}

	qemuSvc := m.client.getQemuService()

	// Get VM status
	status, err := qemuSvc.Status(ctx, node, vmid)
	if err != nil {
		if isVMConfigMissing(err, vmid) {
			return nil, ErrVMIDNotFound(vmid)
		}

		return nil, fmt.Errorf("failed to get VM status: %w", err)
	}

	// Get VM config
	config, err := qemuSvc.Config(ctx, node, vmid)
	if err != nil {
		if isVMConfigMissing(err, vmid) {
			return nil, ErrVMIDNotFound(vmid)
		}

		return nil, fmt.Errorf("failed to get VM config: %w", err)
	}

	instance := m.vmToInstance(vmid, node, status, config)

	// Prefer the guest agent's runtime view of the NIC over whatever
	// ipconfig0 promised at create time. PVE templates with predictable
	// interface naming (ens18) silently ignore PVE's network-data v1
	// which targets eth0, so the guest falls back to DHCP and ends up on
	// a different address than the static IP recorded in ipconfig0.
	// Trusting ipconfig0 in that case ships a stale answer to callers
	// like `ocfp ssh bastion`.
	if instance.State == cpi.ResourceStateActive {
		if ipAddr := m.queryAgentPrimaryIP(ctx, node, vmid); ipAddr != "" {
			if ipAddr != instance.PrivateIP {
				logger.Debugf("PVE: vmid=%d guest-agent reports IP %s (overriding ipconfig0 value %q)", vmid, ipAddr, instance.PrivateIP)
			}

			instance.PrivateIP = ipAddr
		}
	}

	return instance, nil
}

// queryAgentPrimaryIP asks the QEMU guest agent for the VM's primary IPv4
// address. Returns an empty string when the agent is unreachable (not
// installed, disabled in the VM config, or still booting), in which case
// callers should fall back to other discovery paths.
func (m *ComputeManager) queryAgentPrimaryIP(ctx context.Context, node string, vmid int) string {
	path := buildPVEPathf(node, "qemu/%d/agent/network-get-interfaces", vmid)

	resp, err := m.client.pveClient.GetCtx(ctx, path, nil)
	if err != nil {
		// The error's text can carry the provider's response, so only its
		// class is logged.
		logger.Debugf("PVE: guest agent read for VM %d on node %s failed (%s)", vmid, node, describeReadError(err))

		return ""
	}

	return extractAgentPrimaryIPv4(resp)
}

// extractAgentPrimaryIPv4 walks the QGA network-get-interfaces response and
// returns the first non-loopback, non-link-local IPv4 address. The response
// shape from PVE is:
//
//	{"result": [
//	  {"name": "lo",    "ip-addresses": [{"ip-address": "127.0.0.1", "ip-address-type": "ipv4"}, ...]},
//	  {"name": "ens18", "ip-addresses": [{"ip-address": "10.4.4.3",  "ip-address-type": "ipv4"}, ...]}
//	]}
//
// Some PVE versions return the array at the top level rather than under
// "result"; both shapes are handled.
func extractAgentPrimaryIPv4(resp interface{}) string {
	ifaces := agentInterfaceList(resp)
	for _, raw := range ifaces {
		iface, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}

		if name, _ := iface["name"].(string); strings.EqualFold(name, "lo") {
			continue
		}

		if ipAddr := pickIPv4FromInterface(iface); ipAddr != "" {
			return ipAddr
		}
	}

	return ""
}

func agentInterfaceList(resp interface{}) []interface{} {
	switch typedResp := resp.(type) {
	case map[string]interface{}:
		if result, ok := typedResp["result"].([]interface{}); ok {
			return result
		}
	case []interface{}:
		return typedResp
	}

	return nil
}

func pickIPv4FromInterface(iface map[string]interface{}) string {
	ipAddrs, ok := iface["ip-addresses"].([]interface{})
	if !ok {
		return ""
	}

	for _, raw := range ipAddrs {
		addr, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}

		ipType, _ := addr["ip-address-type"].(string)
		ipAddr, _ := addr["ip-address"].(string)

		if !strings.EqualFold(ipType, "ipv4") || ipAddr == "" {
			continue
		}

		if strings.HasPrefix(ipAddr, "127.") || strings.HasPrefix(ipAddr, "169.254.") {
			continue
		}

		return ipAddr
	}

	return ""
}

// ListInstances lists VMs with optional filters, which are "name" and
// "label.<key>", and fails on any other. It leaves out the VMs of a
// node that is offline or doesn't answer, and only logs the failed read. A
// caller that acts on a VM being absent needs ListEveryInstance.
func (m *ComputeManager) ListInstances(ctx context.Context, filters map[string]string) ([]*cpi.Instance, error) {
	return m.listInstances(ctx, filters, func(node, why string) error {
		if why != nodeOffline {
			logger.Warnf("PVE: listing VMs on node %s failed (%s)", node, why)
		}

		return nil
	})
}

// ListEveryInstance lists VMs like ListInstances, and fails when it can't read
// a node, so a VM missing from its result is not in the cluster. An offline
// node can't be read at all. That fails the listing when it is the configured
// node, and is a warning otherwise, because a shared cluster can have a node
// down that has nothing to do with the bloc.
func (m *ComputeManager) ListEveryInstance(ctx context.Context, filters map[string]string) ([]*cpi.Instance, error) {
	return m.listInstances(ctx, filters, func(node, why string) error {
		if why == nodeOffline && node != m.client.config.Node {
			logger.Warnf("PVE: node %s is offline, so any VMs of the bloc on it weren't seen", node)

			return nil
		}

		return fmt.Errorf("%w: node %s (%s)", ErrNodeNotListed, node, why)
	})
}

// nodeOffline is the reason listInstances gives for a node that isn't online.
const nodeOffline = "offline"

// listInstances lists VMs across the cluster. It calls unread for each node
// whose VMs it can't list, with the reason, and stops when unread returns an
// error. The reason never holds the provider's own text, which can carry its
// response.
//
//nolint:funlen // VM listing across nodes with type assertions is inherently detailed
func (m *ComputeManager) listInstances(ctx context.Context, filters map[string]string, unread func(node, why string) error) ([]*cpi.Instance, error) {
	err := CheckListFilters(filters)
	if err != nil {
		return nil, err
	}

	// Refresh nodes
	err = m.client.refreshNodes(ctx)
	if err != nil {
		return nil, err
	}

	var instances []*cpi.Instance

	m.client.nodesMutex.RLock()
	nodes := make([]NodeInfo, len(m.client.nodes))
	copy(nodes, m.client.nodes)
	m.client.nodesMutex.RUnlock()

	for _, nodeInfo := range nodes {
		if nodeInfo.Status != nodeStatusOnline {
			if err = unread(nodeInfo.Name, nodeOffline); err != nil {
				return nil, err
			}

			continue
		}

		// Get VMs on this node
		path := buildPVEPath(nodeInfo.Name, "qemu")

		resp, err := m.client.pveClient.GetCtx(ctx, path, nil)
		if err != nil {
			if err = unread(nodeInfo.Name, describeReadError(err)); err != nil {
				return nil, err
			}

			continue
		}

		// Proxmox can answer null for a node without VMs.
		if resp == nil {
			continue
		}

		vms, ok := resp.([]interface{})
		if !ok {
			if err = unread(nodeInfo.Name, "an answer that is not a list"); err != nil {
				return nil, err
			}

			continue
		}

		for _, vmData := range vms {
			vm, ok := vmData.(map[string]interface{}) //nolint:varnamelen // vm is clear in context
			if !ok {
				continue
			}

			// Skip templates
			if template, ok := vm["template"].(float64); ok && template == 1 {
				continue
			}

			vmid := getIntFromMap(vm, "vmid")
			name := getStringFromMap(vm, "name")
			status := getStringFromMap(vm, "status")
			vmTags := parsePVETags(getStringFromMap(vm, "tags"))

			// Apply name filter
			if nameFilter, ok := filters["name"]; ok && name != nameFilter {
				continue
			}

			// Apply label filters against the PVE tag set written by
			// setVMTags. A VM with no tags can't satisfy any label filter
			// — this is what makes label-based bastion discovery skip
			// unrelated VMs on the cluster.
			if !matchesLabelFilters(vmTags, filters) {
				continue
			}

			instance := &cpi.Instance{
				ID:               strconv.Itoa(vmid),
				Name:             name,
				State:            m.mapVMState(status),
				AvailabilityZone: nodeInfo.Name,
				Tags:             pveTagMap(vmTags),
			}

			instances = append(instances, instance)
		}
	}

	return instances, nil
}

// StartInstance starts a VM.
func (m *ComputeManager) StartInstance(ctx context.Context, id string) error {
	vmid, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidVMID, id)
	}

	node, err := m.findVMNodeToChange(ctx, vmid)
	if err != nil {
		return err
	}

	qemuSvc := m.client.getQemuService()

	upid, err := qemuSvc.Start(ctx, node, vmid)
	if err != nil {
		return fmt.Errorf("failed to start VM: %w", err)
	}

	return m.client.waitForTask(ctx, node, upid, taskTimeoutDefault)
}

// StopInstance stops a VM.
func (m *ComputeManager) StopInstance(ctx context.Context, id string) error {
	vmid, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidVMID, id)
	}

	node, err := m.findVMNodeToChange(ctx, vmid)
	if err != nil {
		return err
	}

	qemuSvc := m.client.getQemuService()

	upid, err := qemuSvc.Stop(ctx, node, vmid)
	if err != nil {
		return fmt.Errorf("failed to stop VM: %w", err)
	}

	return m.client.waitForTask(ctx, node, upid, taskTimeoutDefault)
}

// RebootInstance reboots a VM.
func (m *ComputeManager) RebootInstance(ctx context.Context, id string) error {
	vmid, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidVMID, id)
	}

	node, err := m.findVMNodeToChange(ctx, vmid)
	if err != nil {
		return err
	}

	qemuSvc := m.client.getQemuService()

	upid, err := qemuSvc.Reset(ctx, node, vmid)
	if err != nil {
		return fmt.Errorf("failed to reboot VM: %w", err)
	}

	return m.client.waitForTask(ctx, node, upid, taskTimeoutDefault)
}

// DeleteInstance deletes a VM.
func (m *ComputeManager) DeleteInstance(ctx context.Context, id string) error { //nolint:varnamelen // id is clear in context
	vmid, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidVMID, id)
	}

	node, err := m.findVMNodeToChange(ctx, vmid)
	if err != nil {
		return err
	}

	// Proxmox refuses to destroy a protected guest, and the bastion and
	// artifacts VMs are created protected on purpose. An operator who asked
	// for the guest to go has already given the answer the flag exists to
	// demand, so drop it rather than report a refusal they cannot act on.
	clearProtection(ctx, m.client, node, vmid)

	// Stop the VM first if running; log but do not abort if stop fails —
	// the delete API handles powered-on VMs on most PVE versions.
	stopErr := m.StopInstance(ctx, id)
	if stopErr != nil {
		logger.WithOperation("DeleteInstance").Debugf("stop before delete vmid=%s: %v", id, stopErr)
	}

	// Wait a bit for VM to stop
	time.Sleep(vmStopDelay)

	// Delete the VM
	path := buildPVEPathf(node, "qemu/%d", vmid)

	answer, err := m.client.pveClient.DeleteCtx(ctx, path, map[string]interface{}{
		"purge": true,
	})
	if err != nil {
		return fmt.Errorf("failed to delete VM: %w", err)
	}

	// Proxmox answers with the ID of a task that does the work, and the guest
	// is still there when that task fails.
	upid, ok := answer.(string)
	if !ok || upid == "" {
		return nil
	}

	status, err := m.client.getTasksService().Wait(ctx, node, upid, &tasks.WaitOptions{
		TimeoutSeconds: taskTimeoutDestroy,
		Backoff:        true,
	})
	if err != nil {
		return fmt.Errorf("failed to delete VM: %w", err)
	}

	// A task that only warned did its work.
	if status.ExitStatus != "OK" && status.ExitStatus != "" && !status.Warned {
		return fmt.Errorf("failed to delete VM: %w", ErrTaskFailedWithStatus(upid, status.ExitStatus))
	}

	return nil
}

// CreateKeyPair creates a new key pair (not supported - use ImportKeyPair).
func (m *ComputeManager) CreateKeyPair(_ctx context.Context, _req *cpi.KeyPairRequest) (*cpi.KeyPair, error) {
	return nil, ErrCreateKeyPairNotSupported
}

// ImportKeyPair imports a public key.
func (m *ComputeManager) ImportKeyPair(_ctx context.Context, name string, _publicKey string) error {
	// Store the key for use in cloud-init
	// In Proxmox, keys are typically stored per-VM via cloud-init
	// We'll store this in a local cache for now
	logger.Infof("Imported key pair: %s (will be used in cloud-init)", name)

	return nil
}

// GetKeyPair retrieves a key pair.
func (m *ComputeManager) GetKeyPair(_ctx context.Context, _name string) (*cpi.KeyPair, error) {
	// Key pairs are not stored centrally in Proxmox
	return nil, ErrVMNotFound
}

// ListKeyPairs lists all key pairs.
func (m *ComputeManager) ListKeyPairs(_ctx context.Context) ([]*cpi.KeyPair, error) {
	// Key pairs are not stored centrally in Proxmox
	return []*cpi.KeyPair{}, nil
}

// DeleteKeyPair deletes a key pair.
func (m *ComputeManager) DeleteKeyPair(_ctx context.Context, _name string) error {
	// Key pairs are not stored centrally in Proxmox
	return nil
}

// CreateVolume creates a new volume.
func (m *ComputeManager) CreateVolume(ctx context.Context, req *cpi.VolumeRequest) (*cpi.Volume, error) {
	// Delegate to storage manager
	return m.client.storage.CreateVolume(ctx, req)
}

// GetVolume retrieves a volume.
func (m *ComputeManager) GetVolume(ctx context.Context, id string) (*cpi.Volume, error) {
	return m.client.storage.GetVolume(ctx, id)
}

// ListVolumes lists volumes.
func (m *ComputeManager) ListVolumes(ctx context.Context, filters map[string]string) ([]*cpi.Volume, error) {
	return m.client.storage.ListVolumes(ctx, filters)
}

// DeleteVolume deletes a volume.
func (m *ComputeManager) DeleteVolume(ctx context.Context, id string) error {
	return m.client.storage.DeleteVolume(ctx, id)
}

// ListImages lists available templates.
func (m *ComputeManager) ListImages(ctx context.Context, _filters map[string]string) ([]*cpi.Image, error) {
	var images []*cpi.Image

	// Refresh nodes
	err := m.client.refreshNodes(ctx)
	if err != nil {
		return nil, err
	}

	m.client.nodesMutex.RLock()
	nodes := make([]NodeInfo, len(m.client.nodes))
	copy(nodes, m.client.nodes)
	m.client.nodesMutex.RUnlock()

	for _, nodeInfo := range nodes {
		if nodeInfo.Status != nodeStatusOnline {
			continue
		}

		// Get VMs on this node (templates are VMs with template flag)
		path := buildPVEPath(nodeInfo.Name, "qemu")

		resp, err := m.client.pveClient.GetCtx(ctx, path, nil)
		if err != nil {
			continue
		}

		vms, ok := resp.([]interface{})
		if !ok {
			continue
		}

		for _, vmData := range vms {
			vm, ok := vmData.(map[string]interface{}) //nolint:varnamelen // vm is clear in context
			if !ok {
				continue
			}

			// Only include templates
			template, ok := vm["template"].(float64) //nolint:varnamelen // ok is clear in context
			if !ok || template != 1 {
				continue
			}

			vmid := getIntFromMap(vm, "vmid")
			name := getStringFromMap(vm, "name")

			image := &cpi.Image{
				ID:          strconv.Itoa(vmid),
				Name:        name,
				Description: "Template on node " + nodeInfo.Name,
				State:       "available",
				Tags:        make(map[string]string),
			}

			images = append(images, image)
		}
	}

	return images, nil
}

// GetImage retrieves an image/template.
func (m *ComputeManager) GetImage(ctx context.Context, id string) (*cpi.Image, error) { //nolint:varnamelen // id is clear in context
	images, err := m.ListImages(ctx, nil)
	if err != nil {
		return nil, err
	}

	for _, img := range images {
		if img.ID == id || img.Name == id {
			return img, nil
		}
	}

	return nil, ErrTemplateNotFound
}

// ListFlavors lists available flavor presets.
func (m *ComputeManager) ListFlavors(_ctx context.Context) ([]*cpi.Flavor, error) {
	flavors := make([]*cpi.Flavor, 0, len(flavorPresets))
	for _, f := range flavorPresets {
		flavors = append(flavors, f)
	}

	return flavors, nil
}

// GetFlavor retrieves a flavor preset.
func (m *ComputeManager) GetFlavor(_ctx context.Context, id string) (*cpi.Flavor, error) {
	if f, ok := flavorPresets[id]; ok {
		return f, nil
	}

	return nil, ErrFlavorNotFound(id)
}

// createFromTemplate creates a VM by cloning a template.
func (m *ComputeManager) createFromTemplate(ctx context.Context, node string, vmid, diskSize int, storage string, flavor *cpi.Flavor, req *cpi.InstanceRequest) error {
	templateVMID, err := strconv.Atoi(req.Image)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidTemplateVMID, req.Image)
	}

	upid, err := m.cloneTemplate(ctx, node, templateVMID, vmid, req.Name, storage)
	if err != nil {
		return fmt.Errorf("failed to clone template: %w", err)
	}

	err = m.client.waitForTask(ctx, node, upid, taskTimeoutClone)
	if err != nil {
		return fmt.Errorf("clone task failed: %w", err)
	}

	// A clone inherits the template's memory/cores, not the flavor's. Apply the
	// flavor sizing explicitly so e.g. the bastion gets its 8GB/2-core spec
	// rather than the template's minimal 2GB. createBlankVM sets these at
	// creation; the template path must set them after clone.
	if err := m.applyFlavorSizing(ctx, node, vmid, flavor); err != nil {
		return fmt.Errorf("failed to apply flavor sizing: %w", err)
	}

	// Resize disk if needed
	if diskSize > 0 {
		_ = m.resizeBootDisk(ctx, node, vmid, diskSize)
	}

	return nil
}

// effectiveFlavor returns the flavor preset with any per-request CPU/RAM
// overrides applied. When no overrides are set the original pointer is
// returned (no allocation). When overrides are present a copy is returned so
// the package-global preset is never mutated.
func effectiveFlavor(preset *cpi.Flavor, req *cpi.InstanceRequest) *cpi.Flavor {
	if preset == nil || req == nil {
		return preset
	}

	if req.VCPUsOverride <= 0 && req.MemoryMiBOverride <= 0 {
		return preset
	}

	out := *preset
	if req.VCPUsOverride > 0 {
		out.VCPUs = req.VCPUsOverride
	}

	if req.MemoryMiBOverride > 0 {
		out.RAM = req.MemoryMiBOverride
	}

	return &out
}

// flavorSizingSatisfied reports whether a VM config map already reflects the
// flavor's memory and cores. A nil flavor means no sizing was requested (always
// satisfied). Numeric fields are read via getIntFromMap, which normalizes the
// int/float64/string encodings PVE may return; a missing or still-default value
// reads as a mismatch so the caller retries.
func flavorSizingSatisfied(config map[string]interface{}, flavor *cpi.Flavor) bool {
	if flavor == nil {
		return true
	}

	return getIntFromMap(config, pveKeyMemory) == flavor.RAM &&
		getIntFromMap(config, pveKeyCores) == flavor.VCPUs
}

// applyFlavorSizing sets the VM's memory and cores to the flavor spec via a
// config PUT. Cloned templates otherwise keep the template's minimal sizing.
//
// The PUT is verified by reading the config back and retried when it has not
// taken: a freshly cloned VM can briefly ignore or revert a config write while
// the clone finalizes, which previously left bastions at the template's 2GB
// default despite a successful-looking PUT. Without the readback the bug was
// silent — the PUT returned 200 but the value did not stick.
func (m *ComputeManager) applyFlavorSizing(ctx context.Context, node string, vmid int, flavor *cpi.Flavor) error {
	if flavor == nil {
		return nil
	}

	configPath := buildPVEPathf(node, "qemu/%d/config", vmid)
	params := map[string]interface{}{
		pveKeyMemory: flavor.RAM,
		pveKeyCores:  flavor.VCPUs,
	}

	qemuSvc := m.client.getQemuService()

	var gotMem, gotCores int

	for attempt := 1; attempt <= flavorSizingMaxAttempts; attempt++ {
		if _, err := m.client.pveClient.PutCtx(ctx, configPath, params); err != nil {
			return fmt.Errorf("failed to set memory/cores: %w", err)
		}

		config, err := qemuSvc.Config(ctx, node, vmid)
		if err != nil {
			return fmt.Errorf("failed to read back VM config: %w", err)
		}

		if flavorSizingSatisfied(config, flavor) {
			return nil
		}

		gotMem, gotCores = getIntFromMap(config, pveKeyMemory), getIntFromMap(config, pveKeyCores)
		logger.Debugf("PVE: vmid=%d sizing not yet applied (got memory=%d cores=%d, want memory=%d cores=%d), attempt %d/%d",
			vmid, gotMem, gotCores, flavor.RAM, flavor.VCPUs, attempt, flavorSizingMaxAttempts)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(flavorSizingRetryDelay):
		}
	}

	return ErrFlavorSizingNotApplied(vmid, gotMem, gotCores, flavor.RAM, flavor.VCPUs)
}

// createBlankVM creates a VM with a blank disk.
func (m *ComputeManager) createBlankVM(ctx context.Context, node string, vmid, diskSize int, storage string, flavor *cpi.Flavor, req *cpi.InstanceRequest) error {
	// Build VM creation parameters
	bridge := m.client.config.DefaultBridge
	if req.NetworkID != "" {
		bridge = req.NetworkID
	}

	params := map[string]interface{}{
		"vmid":       vmid,
		pveKeyName:   req.Name,
		pveKeyMemory: flavor.RAM,
		pveKeyCores:  flavor.VCPUs,
		"sockets":    1,
		"cpu":        "host",
		"ostype":     "l26", // Linux 2.6+ kernel
		"agent":      "1",   // Enable QEMU guest agent
		pveKeyNet0:   fmt.Sprintf("virtio,bridge=%s,firewall=1", bridge),
		pveKeyScsi0:  fmt.Sprintf("%s:%d,format=qcow2", storage, diskSize),
		"scsihw":     "virtio-scsi-pci",
		"boot":       "order=scsi0",
	}

	qemuSvc := m.client.getQemuService()

	upid, err := qemuSvc.Create(ctx, node, params)
	if err != nil {
		return fmt.Errorf("failed to create VM: %w", err)
	}

	err = m.client.waitForTask(ctx, node, upid, taskTimeoutDefault)
	if err != nil {
		return fmt.Errorf("VM creation task failed: %w", err)
	}

	return nil
}

// finalizeAndStartVM applies cloud-init, tags, and starts the VM.
func (m *ComputeManager) finalizeAndStartVM(ctx context.Context, node string, vmid int, req *cpi.InstanceRequest) (*cpi.Instance, error) {
	// Configure cloud-init if user data is provided
	if req.UserData != "" {
		err := m.configureCloudInit(ctx, node, vmid, req)
		if err != nil {
			logger.Warnf("Failed to configure cloud-init: %v", err)
		}
	}

	// Apply tags via description
	if len(req.Tags) > 0 {
		m.setVMTags(ctx, node, vmid, req.Tags)
	}

	// Attach security groups so the per-VM firewall actually allows the
	// traffic the bootstrap configured. Cluster-level groups exist but do
	// nothing until they're referenced by a VM-level rule. Failures here
	// are logged-and-continued because the VM is still useful even with no
	// SGs attached, but the operator will need to fix the firewall manually.
	if len(req.SecurityGroupIDs) > 0 {
		err := m.applyVMSecurityGroups(ctx, node, vmid, req.SecurityGroupIDs)
		if err != nil {
			logger.Warnf("Failed to attach security groups to VM %d: %v", vmid, err)
		}
	}

	// Turn off the pointer device and, for the guests that ask for it, turn
	// on Proxmox's protection flag. Done here, after the disks and before the
	// start, so the flag is on from the moment the guest is first bootable.
	// Failures are logged and the create continues: a guest missing a flag is
	// still a working guest, and the next bootstrap run converges it.
	if err := m.applyGuestOptions(ctx, node, vmid, req); err != nil {
		logger.Warnf("Failed to apply guest options to VM %d: %v", vmid, err)
	}

	// Start the VM, unless the caller asked for it stopped.
	if shouldStartAfterCreate(req) {
		qemuSvc := m.client.getQemuService()

		upid, err := qemuSvc.Start(ctx, node, vmid)
		if err != nil {
			return nil, fmt.Errorf("failed to start VM: %w", err)
		}

		err = m.client.waitForTask(ctx, node, upid, taskTimeoutDefault)
		if err != nil {
			return nil, fmt.Errorf("VM start task failed: %w", err)
		}
	} else {
		logger.Infof("VM %d created stopped as requested", vmid)
	}

	// Get the created instance
	return m.GetInstance(ctx, strconv.Itoa(vmid))
}

// shouldStartAfterCreate reports whether a freshly created VM should be
// powered on. Starting is the default so existing callers are unaffected.
func shouldStartAfterCreate(req *cpi.InstanceRequest) bool {
	if req == nil {
		return true
	}

	return !req.CreateStopped
}

// Helper methods

// getNextVMID gets the next available VMID.
func (m *ComputeManager) getNextVMID(ctx context.Context) (int, error) {
	resp, err := m.client.pveClient.GetCtx(ctx, "/cluster/nextid", nil)
	if err != nil {
		return 0, fmt.Errorf("failed to get next VMID: %w", err)
	}

	switch v := resp.(type) { //nolint:varnamelen // v is clear in context
	case string:
		vmid, convErr := strconv.Atoi(v)
		if convErr != nil {
			return 0, fmt.Errorf("parsing next VMID response: %w", convErr)
		}

		return vmid, nil
	case float64:
		return int(v), nil
	default:
		return 0, fmt.Errorf("%w for nextid: %T", ErrUnexpectedResponseType, resp)
	}
}

// findVMNode finds the node of a VM that is about to be read. A VM that isn't
// on the configured node has to be the one that ctx expects, when it expects
// one. Without that the caller has to judge what it reads.
func (m *ComputeManager) findVMNode(ctx context.Context, vmid int) (string, error) {
	node, elsewhere, err := m.locateVM(ctx, vmid)
	if err != nil {
		return "", err
	}

	if _, ok := cpi.GuestExpectedByID(ctx, strconv.Itoa(vmid)); elsewhere && ok {
		err = m.proveGuest(ctx, node, vmid)
	}

	return node, err
}

// findVMNodeToChange finds the node of a VM that is about to be changed. A VM
// that isn't on the configured node is left alone unless it is the one that
// ctx expects, because its VMID may be another guest's by now.
func (m *ComputeManager) findVMNodeToChange(ctx context.Context, vmid int) (string, error) {
	node, elsewhere, err := m.locateVM(ctx, vmid)
	if err != nil {
		return "", err
	}

	if elsewhere {
		err = m.proveGuest(ctx, node, vmid)
		if err != nil {
			return "", err
		}

		logger.Infof("PVE: VM %d is on node %s and not on the configured node %s", vmid, node, m.client.config.Node)
	}

	return node, nil
}

// proveGuest reports whether the VM on node is the one that ctx expects, by
// its name and by the tags that ocfp gives the VMs it makes for a bloc. The
// error doesn't repeat what the VM says of itself, since it may be somebody
// else's.
func (m *ComputeManager) proveGuest(ctx context.Context, node string, vmid int) error {
	want, ok := cpi.GuestExpectedByID(ctx, strconv.Itoa(vmid))
	if !ok {
		return fmt.Errorf("%w: VM %d is on node %s and not on the configured node %s, and this operation doesn't follow a VM that moved, so it was left alone",
			ErrGuestNotProved, vmid, node, m.client.config.Node)
	}

	config, err := m.client.getQemuService().Config(ctx, node, vmid)
	if err != nil {
		return fmt.Errorf("read the config of VM %d on node %s: %w", vmid, node, err)
	}

	tags := parsePVETags(getStringFromMap(config, "tags"))
	blocs := slices.DeleteFunc(slices.Clone(tags), func(tag string) bool { return !strings.HasPrefix(tag, formatPVETag("bloc", "")) })

	// A disk holder carries no bloc tag, and its own two tags say whose it is.
	if want.Name == HolderName(want.Bloc) && HolderProved(getStringFromMap(config, "name"), tags, want.Bloc) {
		return nil
	}

	if getStringFromMap(config, "name") == want.Name &&
		slices.Equal(blocs, []string{formatPVETag("bloc", want.Bloc)}) &&
		slices.Contains(tags, formatPVETag("managed-by", "ocfp")) {
		return nil
	}

	return fmt.Errorf("%w: VM %d is on node %s and not on the configured node %s, and its name and tags aren't those of %s of bloc %s, so it was left alone",
		ErrGuestNotProved, vmid, node, m.client.config.Node, want.Name, want.Bloc)
}

// locateVM finds which node a VM is on by reading its status. It asks the
// configured node first, and the others only when that one answers that it
// holds no such VM. The second result says that the VM is on another node
// than the configured one.
//
// Only a node's own answer counts as the VM's absence. Any other failure,
// such as a refused permission, can't say whether the VM is there, and
// neither can a node that is offline. So when no node has the VM, that
// failure is returned rather than ErrVMIDNotFound.
func (m *ComputeManager) locateVM(ctx context.Context, vmid int) (string, bool, error) {
	home := m.client.config.Node

	if home != "" {
		found, err := m.nodeHasVM(ctx, home, vmid)
		if found || err != nil {
			return home, false, err
		}
	}

	err := m.client.refreshNodes(ctx)
	if err != nil {
		return "", false, err
	}

	m.client.nodesMutex.RLock()
	nodes := slices.Clone(m.client.nodes)
	m.client.nodesMutex.RUnlock()

	var unread error

	for _, node := range nodes {
		if node.Name == home {
			continue
		}

		var found bool

		if node.Status == nodeStatusOnline {
			found, err = m.nodeHasVM(ctx, node.Name, vmid)
		} else {
			err = fmt.Errorf("VM %d may be on node %s: %w", vmid, node.Name, ErrNodeOffline)
		}

		if found {
			return node.Name, home != "", nil
		}

		if unread == nil {
			unread = err
		}
	}

	if unread != nil {
		return "", false, unread
	}

	return "", false, ErrVMIDNotFound(vmid)
}

// nodeHasVM asks node whether it holds the VM.
func (m *ComputeManager) nodeHasVM(ctx context.Context, node string, vmid int) (bool, error) {
	_, err := m.client.pveClient.GetCtx(ctx, buildPVEPathf(node, "qemu/%d/status/current", vmid), nil)

	switch {
	case err == nil:
		return true, nil
	case isVMAbsentOnNode(err, vmid):
		return false, nil
	default:
		return false, fmt.Errorf("probing node %s for VM %d: %w", node, vmid, err)
	}
}

// cloneTemplate clones a VM template.
func (m *ComputeManager) cloneTemplate(ctx context.Context, node string, templateVMID, newVMID int, name, storage string) (string, error) {
	qemuSvc := m.client.getQemuService()

	params := map[string]interface{}{
		"newid":   newVMID,
		"name":    name,
		"full":    1,
		"storage": storage,
	}

	taskID, cloneErr := qemuSvc.Clone(ctx, node, templateVMID, params)
	if cloneErr != nil {
		return "", fmt.Errorf("cloning template VMID %d to %d: %w", templateVMID, newVMID, cloneErr)
	}

	return taskID, nil
}

// configureCloudInit applies cloud-init configuration to a freshly cloned
// VM. The flow is:
//
//  1. Generate a deterministic MAC and upload user-data + network-data
//     snippets to a snippets-capable storage pool (auto-resolved, or the
//     operator-supplied iso_storage). When successful, the resulting
//     cicustom + MAC are folded into the direct config PUT in step 2.
//  2. PUT the directly-supported fields (net0 with explicit MAC, ipconfig0,
//     nameserver, ciuser, sshkeys, cicustom). These don't require any
//     storage configuration and are what makes the VM reachable after
//     first boot even if snippet upload failed.
//
// Critically, this path does NOT call ciSvc.Attach: the cloned template
// already has an ide2 cloud-init drive on the correct storage, and Attach
// re-points it at the snippet storage which can fail VM start when that
// pool does not advertise the `images` content type.
func (m *ComputeManager) configureCloudInit(ctx context.Context, node string, vmid int, req *cpi.InstanceRequest) error {
	configPath := buildPVEPathf(node, "qemu/%d/config", vmid)

	plan := m.uploadCloudInitSnippets(ctx, node, vmid, req)

	directConfig := buildPVEDirectCloudInitConfig(req, plan)
	if len(directConfig) > 0 {
		_, err := m.client.pveClient.PutCtx(ctx, configPath, directConfig)
		if err != nil {
			return fmt.Errorf("failed to set cloud-init direct config: %w", err)
		}
	}

	if plan.Storage == "" && req.UserData != "" {
		logger.Debugf("Skipping cloud-init user-data snippet upload: no snippets-capable storage available (set provider's iso_storage to a snippets-capable pool to enable)")
	}

	// SMBIOS injection: bastions get tailscale config delivered here. The
	// snippet path above is fundamentally broken on PVE 9.x (snippets-upload
	// API enum excludes them); SMBIOS is how the firstboot script baked into
	// the bastion template reads per-VM config.
	smbiosPayload := BastionSMBIOSPayload(req.Tailscale, req.Cloudflare, req.Ingress, req.DataDisk)
	if !smbiosPayload.IsEmpty() {
		smbiosVal := BuildSMBIOSConfigValue(smbiosPayload)

		_, err := m.client.pveClient.PutCtx(ctx, configPath, map[string]interface{}{
			"smbios1": smbiosVal,
		})
		if err != nil {
			return fmt.Errorf("failed to set smbios1 for tailscale: %w", err)
		}
	}

	return nil
}

// buildPVEDirectCloudInitConfig assembles the cloud-init PUT body that uses
// only PVE config keys (no snippet upload required):
//
//   - net0: NIC + bridge override so cloned templates land on the operator's
//     chosen bridge instead of whatever the template baked in (a template
//     copied from vmbr0 must be re-pointed at vmbr1 to reach the LAN). When
//     plan.MAC is set, the NIC carries the deterministic MAC so the
//     network-data v2 snippet can match on it.
//   - ipconfig0/nameserver: static IP + gateway + DNS resolvers for the NIC.
//   - ciuser: default cloud-init user (image dependent — set when caller
//     supplied an explicit value via InstanceRequest.DefaultUsername).
//   - sshkeys: URL-encoded OpenSSH public key list, the form PVE expects.
//   - cicustom: references the uploaded snippets when plan.Storage is set.
//     With a `network=` entry present, PVE skips its own v1 network-data
//     generation — that's what fixes the eth0 vs ens18 NIC-name drift.
//
// An empty map is returned when there's nothing to configure, in which case
// the caller skips the PUT entirely.
func buildPVEDirectCloudInitConfig(req *cpi.InstanceRequest, plan cloudInitSnippetPlan) map[string]interface{} {
	out := make(map[string]interface{})

	// Match createBlankVM: use the host CPU model so cloned VMs expose the
	// host's full instruction set (SSSE3/SSE4.2/AVX). The PVE default kvm64
	// ("Common KVM processor") lacks SSSE3, which Linuxbrew's x86_64 bottles
	// require — without this, brew is unrunnable on cloned bastions.
	out["cpu"] = "host"

	if req.NetworkID != "" {
		// Match the format createBlankVM writes so the two paths produce
		// equivalent VMs. firewall=1 keeps the PVE-side rules wired in.
		out["net0"] = buildPVENet0(req.NetworkID, plan.MAC)
	}

	if ipconfig := buildPVEIPConfig(req); ipconfig != "" {
		out["ipconfig0"] = ipconfig
	}

	if len(req.DNSServers) > 0 {
		out["nameserver"] = strings.Join(req.DNSServers, " ")
	} else {
		out["nameserver"] = defaultPVECloudInitDNS
	}

	if req.DefaultUsername != "" {
		out["ciuser"] = req.DefaultUsername
	}

	if pub := strings.TrimSpace(req.PublicKey); pub != "" {
		out["sshkeys"] = pveEncodeSSHKeys(pub)
	}

	if cicustom := buildPVECICustom(plan); cicustom != "" {
		out["cicustom"] = cicustom
	}

	return out
}

// buildPVENet0 renders the net0 string, prefixing the deterministic MAC when
// one was generated. Format: "virtio=<mac>,bridge=<bridge>,firewall=1".
func buildPVENet0(bridge, mac string) string {
	if mac == "" {
		return fmt.Sprintf("virtio,bridge=%s,firewall=1", bridge)
	}

	return fmt.Sprintf("virtio=%s,bridge=%s,firewall=1", mac, bridge)
}

// buildPVECICustom renders the cicustom value, including the network entry
// only when the network-data snippet was uploaded successfully. PVE accepts
// the entries in any order; we emit user= first to match its documentation.
func buildPVECICustom(plan cloudInitSnippetPlan) string {
	if plan.Storage == "" || plan.UserFilename == "" {
		return ""
	}

	out := fmt.Sprintf("user=%s:snippets/%s", plan.Storage, plan.UserFilename)
	if plan.HasNetwork && plan.NetworkFilename != "" {
		out += fmt.Sprintf(",network=%s:snippets/%s", plan.Storage, plan.NetworkFilename)
	}

	return out
}

// pveEncodeSSHKeys encodes one or more OpenSSH public keys (one per line,
// trailing newline preserved) into the percent-encoded form Proxmox accepts
// for the cloud-init sshkeys parameter.
//
// Proxmox is strict here: it rejects the form-urlencoded `+` for space and
// only accepts standard percent-encoded `%20`. url.QueryEscape produces the
// `+` form, so we post-process it. We also do not strip the trailing newline
// — multi-key payloads rely on the per-line terminator.
func pveEncodeSSHKeys(keys string) string {
	return strings.ReplaceAll(url.QueryEscape(keys+"\n"), "+", "%20")
}

// buildPVEIPConfig converts the static-IP request into PVE's ipconfig0
// string. DHCP is implied when no static address is requested. When the
// caller supplies an address without a /N prefix, StaticPrivateIPPrefix
// drives the mask; /24 is the last-resort fallback.
//
// Why the prefix matters: cloud-init configures the guest with the IP/mask
// pair we hand it. If the mask excludes the gateway (e.g. ip=10.64.80.3/24
// with gw=10.64.64.1), the guest has no on-link route to the gateway and
// drops all egress on the floor. PVE SDN simple zones present one L3 subnet
// per vnet — that vnet CIDR is what the bastion must see as "local.".
func buildPVEIPConfig(req *cpi.InstanceRequest) string {
	if req.StaticPrivateIP == "" {
		return "ip=dhcp"
	}

	addr := req.StaticPrivateIP
	if !strings.Contains(addr, "/") {
		prefix := req.StaticPrivateIPPrefix
		if prefix <= 0 || prefix > 32 {
			prefix = 24
		}

		addr = fmt.Sprintf("%s/%d", addr, prefix)
	}

	cfg := "ip=" + addr
	if req.GatewayIP != "" {
		cfg += ",gw=" + req.GatewayIP
	}

	return cfg
}

// applyVMSecurityGroups binds cluster-level firewall groups to a VM's
// per-VM firewall and enables the firewall so the rules take effect.
//
// PVE's firewall model: cluster-level groups (created by SecurityManager)
// hold rule sets but match no traffic on their own. A VM picks up a group
// only when its own /nodes/{node}/qemu/{vmid}/firewall/rules list contains
// a rule of type=group referencing it. Without that binding, firewall=1 on
// the NIC drops everything by default (cluster firewall enable: 1 implies
// per-VM input DROP when no ACCEPT applies).
//
// Idempotency: PVE rejects duplicate group references; existing matches are
// logged and skipped.
func (m *ComputeManager) applyVMSecurityGroups(ctx context.Context, node string, vmid int, sgIDs []string) error {
	rulesPath := buildPVEPathf(node, "qemu/%d/firewall/rules", vmid)
	optionsPath := buildPVEPathf(node, "qemu/%d/firewall/options", vmid)

	// Enable the per-VM firewall explicitly. Without this PUT, PVE may
	// leave the firewall in "off" state even when the NIC carries
	// firewall=1, depending on cluster defaults.
	_, err := m.client.pveClient.PutCtx(ctx, optionsPath, map[string]interface{}{
		pveKeyEnable: 1,
	})
	if err != nil {
		logger.Warnf("Failed to enable VM %d firewall options: %v", vmid, err)
	}

	for _, sgID := range sgIDs {
		pveGroup := sanitizePVEGroupName(sgID)

		params := map[string]interface{}{
			pveKeyType:   "group",
			"action":     pveGroup,
			pveKeyEnable: 1,
		}

		if _, postErr := m.client.pveClient.PostCtx(ctx, rulesPath, params); postErr != nil {
			if strings.Contains(postErr.Error(), "already exists") || strings.Contains(postErr.Error(), "duplicate") {
				logger.Debugf("Security group %s already bound to VM %d", pveGroup, vmid)

				continue
			}

			return fmt.Errorf("attach security group %s to VM %d: %w", pveGroup, vmid, postErr)
		}

		logger.Infof("Attached security group %s to VM %d", pveGroup, vmid)
	}

	return nil
}

// resizeBootDisk resizes the boot disk.
//
//nolint:unparam // returns nil by design; errors are silently ignored for best-effort resize
func (m *ComputeManager) resizeBootDisk(ctx context.Context, node string, vmid, sizeGB int) error {
	qemuSvc := m.client.getQemuService()

	// Try common disk IDs
	for _, diskID := range []string{"scsi0", "virtio0", "ide0"} {
		_, err := qemuSvc.ResizeDisk(ctx, node, vmid, diskID, sizeGB)
		if err == nil {
			return nil
		}
	}

	return nil // Silently fail if disk not found
}

// setVMTags writes the OCFP tag set to PVE in both representations PVE
// supports:
//
//   - The native VM tags field as a semicolon-separated list of identifiers
//     (each "<key>-<value>" lowercased and ASCII-sanitized so it matches PVE's
//     allowed tag charset). This is what's filterable in the UI and what
//     ListInstances reads back to evaluate label-based queries.
//   - The description field as readable "key=value" lines, preserving the
//     original casing/values for operators inspecting the VM.
//
// Both writes happen in one PUT so the VM is fully labeled before the start
// task completes.
func (m *ComputeManager) setVMTags(ctx context.Context, node string, vmid int, tags map[string]string) {
	if len(tags) == 0 {
		return
	}

	// Stable ordering for reproducible PVE tag strings and descriptions.
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	tagList := make([]string, 0, len(keys))
	descParts := make([]string, 0, len(keys))

	for _, k := range keys {
		v := tags[k]
		descParts = append(descParts, fmt.Sprintf("%s=%s", k, v))

		if tag := formatPVETag(k, v); tag != "" {
			tagList = append(tagList, tag)
		}
	}

	description := "OCFP tags: " + strings.Join(descParts, ", ")
	pveTagStr := strings.Join(tagList, ";")

	path := buildPVEPathf(node, "qemu/%d/config", vmid)

	params := map[string]interface{}{
		"description": description,
	}

	if pveTagStr != "" {
		params["tags"] = pveTagStr
	}

	if _, err := m.client.pveClient.PutCtx(ctx, path, params); err != nil {
		logger.WithOperation("setVMTags").Warnf("failed to set VM tags vmid=%d: %v", vmid, err)
	}
}

// formatPVETag renders a "<key>=<value>" pair as a single PVE-compatible tag
// identifier of the form "<key>--<value>". PVE accepts a restricted character
// set per tag (lowercase ASCII alphanumerics plus a handful of separators),
// so any other byte is collapsed to "_". A doubled "--" delimits key from
// value so single "-" can appear freely inside either side. Empty results
// are filtered out by the caller.
func formatPVETag(key, value string) string {
	k := strings.ToLower(strings.TrimSpace(key))
	v := strings.ToLower(strings.TrimSpace(value))

	if k == "" && v == "" {
		return ""
	}

	combined := k + "--" + v

	var builder strings.Builder

	builder.Grow(len(combined))

	for _, runeValue := range combined {
		switch {
		case runeValue >= 'a' && runeValue <= 'z',
			runeValue >= '0' && runeValue <= '9',
			runeValue == '-', runeValue == '_', runeValue == '.':
			builder.WriteRune(runeValue)
		default:
			builder.WriteRune('_')
		}
	}

	return builder.String()
}

// FormatTag renders a key=value pair as the PVE tag identifier setVMTags
// writes for it, the form ListInstances reports in an instance's Tags.
func FormatTag(key, value string) string {
	return formatPVETag(key, value)
}

// MatchesLabelFilters reports whether a VM's PVE tags satisfy the filters the
// way ListInstances applies them: each "label.<key>" filter must be present
// as a tag, and "name" is left to the caller. No VM satisfies a filter that
// CheckListFilters refuses.
func MatchesLabelFilters(vmTags []string, filters map[string]string) bool {
	return matchesLabelFilters(vmTags, filters)
}

// CheckListFilters fails on a filter that ListInstances can't apply. It
// applies "name" to the VM's name and each "label.<key>" to its tags, and
// nothing else. Skipping any other filter would return the VMs the caller
// meant to leave out, up to every VM on the cluster.
func CheckListFilters(filters map[string]string) error {
	for key, value := range filters {
		if key == "name" {
			continue
		}

		tagKey, isLabel := strings.CutPrefix(key, "label.")
		if !isLabel || formatPVETag(tagKey, value) == "" {
			return fmt.Errorf("%w: %q", ErrListFilterNotApplied, key)
		}
	}

	return nil
}

// parsePVETags splits PVE's semicolon-separated tag string back into the set
// of canonical tag identifiers. Empty input returns nil.
func parsePVETags(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	parts := strings.Split(raw, ";")
	out := make([]string, 0, len(parts))

	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}

	return out
}

// matchesLabelFilters reports whether the given PVE-side tag set satisfies
// every "label.<key>=<value>" entry in filters. The caller applies "name",
// which is matched against the VM's name. Any other filter matches nothing.
//
// The convention mirrors setVMTags: a filter "label.bloc=520-pve-wayne"
// matches when the tag "bloc--520-pve-wayne" (post-sanitization) is
// present. A VM with no tags can never satisfy a label filter — that's the
// desirable behavior because it keeps untagged VMs from being returned as
// false-positive bastions.
func matchesLabelFilters(vmTags []string, filters map[string]string) bool {
	if CheckListFilters(filters) != nil {
		return false
	}

	for key, value := range filters {
		tagKey, isLabel := strings.CutPrefix(key, "label.")
		if !isLabel {
			continue
		}

		want := formatPVETag(tagKey, value)

		found := false

		for _, tag := range vmTags {
			if tag == want {
				found = true

				break
			}
		}

		if !found {
			return false
		}
	}

	return true
}

// pveTagMap turns a VM's PVE tags into an instance's Tags: each tag
// identifier becomes a key with an empty value, the form FormatTag renders.
func pveTagMap(vmTags []string) map[string]string {
	tagMap := make(map[string]string, len(vmTags))
	for _, tag := range vmTags {
		tagMap[tag] = ""
	}

	return tagMap
}

// vmToInstance converts Proxmox VM data to CPI Instance. The VM's tags come
// from its config, the same tags ListInstances reports, so a caller can check
// who owns a VM it read by id.
func (m *ComputeManager) vmToInstance(vmid int, node string, status, config map[string]interface{}) *cpi.Instance {
	instance := &cpi.Instance{
		ID:               strconv.Itoa(vmid),
		Name:             getStringFromMap(config, "name"),
		State:            m.mapVMState(getStringFromMap(status, "status")),
		AvailabilityZone: node,
		Tags:             pveTagMap(parsePVETags(getStringFromMap(config, "tags"))),
		Template:         getIntFromMap(config, "template") == 1,
	}

	// Parse flavor from config
	cores := getIntFromMap(config, "cores")
	memory := getIntFromMap(config, "memory")
	instance.Flavor = m.matchFlavor(cores, memory)

	// Get network info
	if net0 := getStringFromMap(config, "net0"); net0 != "" {
		// Extract bridge name
		parts := strings.Split(net0, ",")
		for _, part := range parts {
			if strings.HasPrefix(part, "bridge=") {
				instance.NetworkID = strings.TrimPrefix(part, "bridge=")

				break
			}
		}
	}

	instance.Volumes = parseVMVolumeIDs(config)

	// Get IP addresses from QEMU guest agent
	if qga, ok := status["qmpstatus"].(string); ok && qga == "running" {
		m.populateNetworkInfo(instance, status)
	}

	// QGA may not have reported yet (fresh VM, missing/disabled agent). Fall
	// back to the static IP declared in cloud-init config so callers like
	// `ocfp ssh bastion` can still resolve the host immediately after
	// bootstrap.
	if instance.PrivateIP == "" {
		if ip := extractIPConfigAddress(getStringFromMap(config, "ipconfig0")); ip != "" {
			instance.PrivateIP = ip
		}
	}

	return instance
}

// extractIPConfigAddress pulls just the IPv4 address out of a Proxmox
// cloud-init ipconfigN string. The expected shape is
//
//	"ip=192.168.1.67/24,gw=192.168.1.1[,ip6=...]"
//
// or "ip=dhcp". An empty string is returned for dhcp / unparseable input.
func extractIPConfigAddress(ipconfig string) string {
	if ipconfig == "" {
		return ""
	}

	for _, part := range strings.Split(ipconfig, ",") {
		part = strings.TrimSpace(part)
		if !strings.HasPrefix(part, "ip=") {
			continue
		}

		val := strings.TrimPrefix(part, "ip=")
		if strings.EqualFold(val, "dhcp") {
			return ""
		}

		// Strip the CIDR suffix if present.
		if slash := strings.IndexByte(val, '/'); slash >= 0 {
			val = val[:slash]
		}

		return val
	}

	return ""
}

// mapVMState maps Proxmox VM status to CPI ResourceState.
func (m *ComputeManager) mapVMState(status string) cpi.ResourceState {
	switch strings.ToLower(status) {
	case "running":
		return cpi.ResourceStateActive
	case "stopped":
		return cpi.ResourceStateStopped
	case "paused":
		return cpi.ResourceStateStopped
	default:
		return cpi.ResourceStateUnknown
	}
}

// matchFlavor finds the best matching flavor for given specs.
func (m *ComputeManager) matchFlavor(cores, memoryMB int) string {
	for id, f := range flavorPresets {
		if f.VCPUs == cores && f.RAM == memoryMB {
			return id
		}
	}

	return fmt.Sprintf("custom-%dc-%dm", cores, memoryMB)
}

// populateNetworkInfo populates IP addresses from VM status.
func (m *ComputeManager) populateNetworkInfo(instance *cpi.Instance, status map[string]interface{}) {
	netInfo, ok := status["network"].(map[string]interface{})
	if !ok {
		return
	}

	for _, iface := range netInfo {
		m.extractIPFromInterface(instance, iface)
	}
}

// extractIPFromInterface extracts IPv4 addresses from a network interface.
func (m *ComputeManager) extractIPFromInterface(instance *cpi.Instance, iface interface{}) {
	ifaceData, ok := iface.(map[string]interface{}) //nolint:varnamelen
	if !ok {
		return
	}

	ipAddresses, ok := ifaceData["ip-addresses"].([]interface{})
	if !ok {
		return
	}

	for _, ip := range ipAddresses {
		ipData, ok := ip.(map[string]interface{})
		if !ok {
			continue
		}

		ipAddr := getStringFromMap(ipData, "ip-address")
		ipType := getStringFromMap(ipData, "ip-address-type")

		if ipType == "ipv4" && !strings.HasPrefix(ipAddr, "127.") && instance.PrivateIP == "" {
			instance.PrivateIP = ipAddr
		}
	}
}
