package pve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	pveapierrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
)

// Proxmox provider errors.
var (
	// Authentication errors.
	ErrAuthenticationFailed = errors.New("pve: authentication failed")
	ErrAPITokenRequired     = errors.New("pve: API token (token_id and token_secret) or username/password required")
	ErrHostRequired         = errors.New("pve: host URL is required")
	ErrInvalidCredentials   = errors.New("pve: invalid credentials provided")
	ErrTicketExpired        = errors.New("pve: authentication ticket expired")

	// Resource errors.
	ErrVMNotFound            = errors.New("pve: virtual machine not found")
	ErrNodeNotFound          = errors.New("pve: node not found")
	ErrGuestNotProved        = errors.New("pve: nothing proves that the VM found is the one expected")
	ErrVMsOnTwoNodes         = errors.New("pve: a disk moves only between two VMs of one node")
	ErrStorageNotFound       = errors.New("pve: storage pool not found")
	ErrVolumeNotFound        = errors.New("pve: volume not found")
	ErrSnapshotNotFound      = errors.New("pve: snapshot not found")
	ErrNetworkNotFound       = errors.New("pve: network/bridge not found")
	ErrTemplateNotFound      = errors.New("pve: template not found")
	ErrFirewallGroupNotFound = errors.New("pve: firewall group not found")

	// Cluster errors.
	ErrNoAvailableNode     = errors.New("pve: no node with sufficient resources available")
	ErrClusterNotAvailable = errors.New("pve: cluster information not available")
	ErrNodeOffline         = errors.New("pve: target node is offline")

	// Feature limitation errors.
	ErrLXCNotSupported           = errors.New("pve: LXC containers not supported; use QEMU VMs only")
	ErrLoadBalancersNotSupported = errors.New("pve: load balancers not natively supported")
	ErrBucketsNotSupported       = errors.New("pve: object storage buckets not natively supported; use external MinIO/Ceph")
	ErrFloatingIPsNotSupported   = errors.New("pve: floating IPs require external IP management")
	ErrRoutersNotSupported       = errors.New("pve: routers not supported; use external network configuration")

	// Network errors.
	ErrSDNNotConfigured   = errors.New("pve: SDN not configured on cluster")
	ErrBridgeNotFound     = errors.New("pve: bridge not found")
	ErrBridgeInUse        = errors.New("pve: bridge is in use by VMs")
	ErrInvalidNetworkMode = errors.New("pve: invalid network mode; use 'bridge' or 'sdn'")

	// Storage errors.
	ErrStoragePoolNotConfigured = errors.New("pve: default storage pool not configured")
	ErrVolumeAttached           = errors.New("pve: volume is attached to a VM")
	ErrInvalidVolumeFormat      = errors.New("pve: invalid volume format")
	ErrInvalidVolumeIDFormat    = errors.New("pve: invalid volume ID format")
	ErrStorageTypeUnknown       = errors.New("pve: storage type not reported by GET /storage/{storage}")
	ErrInvalidSnapshotIDFormat  = errors.New("pve: invalid snapshot ID format")
	ErrVolumeResizeUnsupported  = errors.New("pve: volume resize not supported for unattached volumes")
	ErrVolumeNotFoundOnVM       = errors.New("pve: volume not found on VM")
	ErrUnexpectedTaskResponse   = errors.New("pve: unrecognized task response shape")
	ErrArchiveStorageUnset      = errors.New("pve: an archive needs a backup-capable storage")
	ErrInvalidDiskSlotValue     = errors.New("pve: disk slot value cannot be rewritten safely")
	ErrConfigDigestMissing      = errors.New("pve: refusing a config write without the digest it was read under")
	ErrDiskNodeMissing          = errors.New("pve: refusing a disk write without the node its config was read on")

	// ErrListFilterNotApplied means a VM listing was asked for with a filter it
	// would have had to ignore.
	ErrListFilterNotApplied = errors.New("pve: this listing cannot apply a filter")

	// ErrNodeNotListed means a complete VM listing is missing a node.
	ErrNodeNotListed = errors.New("pve: could not list the VMs of a cluster node")

	// ErrDetachDeletesVolume means that a detach would delete the disk, or
	// that nothing shows it wouldn't.
	ErrDetachDeletesVolume = errors.New("pve: refusing a detach that would delete the disk")

	// Parse errors.
	ErrInvalidVMID            = errors.New("pve: invalid VMID")
	ErrInvalidTemplateVMID    = errors.New("pve: invalid template VMID")
	ErrUnexpectedResponseType = errors.New("pve: unexpected response type")

	// Configuration errors.
	ErrConfigIsRequired  = errors.New("pve: config is required")
	ErrInvalidFlavorSpec = errors.New("pve: invalid flavor specification")
	// ErrMixedAuthConfig is returned when a caller sets fields from both auth modes
	// simultaneously (e.g. AuthToken + Password without TokenSecret, or TokenSecret
	// without AuthToken). Only one complete mode is allowed: either AuthToken +
	// TokenSecret for API token auth, or Username + Password for user/password auth.
	ErrMixedAuthConfig = errors.New("pve: mixed auth configuration: set either (auth_token + token_secret) for API token auth or (username + password) for user/password auth, not both")

	// Task errors.
	ErrTaskFailed  = errors.New("pve: task failed")
	ErrTaskTimeout = errors.New("pve: task timed out")

	// Operation errors.
	ErrVMAlreadyRunning              = errors.New("pve: VM is already running")
	ErrVMAlreadyStopped              = errors.New("pve: VM is already stopped")
	ErrCreateKeyPairNotSupported     = errors.New("pve: CreateKeyPair not supported; use ImportKeyPair with a public key")
	ErrEnableBackendNotImplemented   = errors.New("pve: EnableBackend not implemented")
	ErrDisableBackendNotImplemented  = errors.New("pve: DisableBackend not implemented")
	ErrGetHealthStatusNotImplemented = errors.New("pve: GetHealthStatus not implemented")
	ErrSubnetsNotSupported           = errors.New("pve: subnets are not supported; use bridge networks")
)

// Dynamic error constructors.

// ErrInvalidConfigType returns an error for invalid config type.
func ErrInvalidConfigType(config interface{}) error {
	return fmt.Errorf("pve: invalid config type: %T", config) //nolint:err113 // dynamic error with context
}

// vmIDNotFoundError names the VM id that does not exist. It matches
// ErrVMNotFound through errors.Is so callers can tell a missing VM from other
// failures without reading the message.
type vmIDNotFoundError struct {
	vmid int
}

func (e *vmIDNotFoundError) Error() string {
	return fmt.Sprintf("pve: VM with ID %d not found", e.vmid)
}

func (e *vmIDNotFoundError) Is(target error) bool { return target == ErrVMNotFound }

// ErrVMIDNotFound returns an error when a VM ID is not found.
func ErrVMIDNotFound(vmid int) error {
	return &vmIDNotFoundError{vmid: vmid}
}

// vmConfigMissingMessage matches the whole message PVE sends with HTTP 500
// when a request names a VM that has no config file on the request's node.
//
//nolint:gochecknoglobals // compiled once, read-only
var vmConfigMissingMessage = regexp.MustCompile(`^Configuration file 'nodes/[^/']+/qemu-server/([0-9]+)\.conf' does not exist$`)

// isVMConfigMissing reports whether err is PVE's answer to a read of VM vmid
// on a node that holds no config for it. PVE answers that with HTTP 500, not
// 404, so only the status together with that exact message, naming the same
// VM id, counts. Any other server error says nothing about whether the VM
// exists.
func isVMConfigMissing(err error, vmid int) bool {
	var apiErr *pveapierrors.APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPCode != http.StatusInternalServerError {
		return false
	}

	match := vmConfigMissingMessage.FindStringSubmatch(strings.TrimSpace(apiErr.Message))

	return match != nil && match[1] == strconv.Itoa(vmid)
}

// isVMAbsentOnNode reports whether err is a node's answer that it holds no VM
// vmid: the missing-config 500 PVE sends, or a plain 404.
func isVMAbsentOnNode(err error, vmid int) bool {
	return isVMConfigMissing(err, vmid) || errors.Is(err, pveapierrors.ErrNotFound)
}

// describeReadError names the class of a failed provider read in words that
// are safe to log: the HTTP status the API answered with, or a fixed class.
// An error's own text can carry the provider's response body, which can
// carry anything, so it is never part of the description.
func describeReadError(err error) string {
	if status := apiHTTPStatus(err); status != 0 {
		return fmt.Sprintf("HTTP %d", status)
	}

	var netErr net.Error

	switch {
	case errors.Is(err, context.DeadlineExceeded), pveapierrors.IsTimeoutError(err),
		errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case pveapierrors.IsConnectionError(err), pveapierrors.IsSSLError(err), errors.As(err, &netErr):
		return "connection error"
	default:
		return "unclassified error"
	}
}

// apiHTTPStatus returns the HTTP status a PVE API error carries, or 0 when
// err is not one.
func apiHTTPStatus(err error) int {
	var (
		apiErr   *pveapierrors.APIError
		permErr  *pveapierrors.PermissionError
		paramErr *pveapierrors.ParameterError
		authErr  *pveapierrors.AuthenticationError
	)

	switch {
	case errors.As(err, &permErr):
		return permErr.HTTPCode
	case errors.As(err, &paramErr):
		return paramErr.HTTPCode
	case errors.As(err, &authErr):
		return authErr.HTTPCode
	case errors.As(err, &apiErr):
		return apiErr.HTTPCode
	default:
		return 0
	}
}

// ErrVMNameNotFound returns an error when a VM by name is not found.
func ErrVMNameNotFound(name string) error {
	return fmt.Errorf("pve: VM with name %q not found", name) //nolint:err113 // dynamic error with context
}

// ErrNodeNotAvailable returns an error when a specific node is not available.
func ErrNodeNotAvailable(node string) error {
	return fmt.Errorf("pve: node %q is not available", node) //nolint:err113 // dynamic error with context
}

// ErrStoragePoolNotFound returns an error when a storage pool is not found.
func ErrStoragePoolNotFound(storage string) error {
	return fmt.Errorf("pve: storage pool %q not found", storage) //nolint:err113 // dynamic error with context
}

// ErrBridgeNotAvailable returns an error when a bridge is not available.
func ErrBridgeNotAvailable(bridge string) error {
	return fmt.Errorf("pve: bridge %q is not available", bridge) //nolint:err113 // dynamic error with context
}

// ErrFlavorNotFound returns an error when a flavor preset is not found.
func ErrFlavorNotFound(flavor string) error {
	return fmt.Errorf("pve: flavor %q not found", flavor) //nolint:err113 // dynamic error with context
}

// ErrFlavorSizingNotApplied returns an error when a VM's memory/cores did not
// reach the requested flavor sizing after the verify-and-retry attempts.
func ErrFlavorSizingNotApplied(vmid, gotMem, gotCores, wantMem, wantCores int) error {
	return fmt.Errorf( //nolint:err113 // dynamic error with context
		"pve: vmid %d sizing not applied: got memory=%d cores=%d, want memory=%d cores=%d",
		vmid, gotMem, gotCores, wantMem, wantCores)
}

// ErrTemplateVMIDNotFound returns an error when a template VM ID is not found.
func ErrTemplateVMIDNotFound(vmid int) error {
	return fmt.Errorf("pve: template with VMID %d not found", vmid) //nolint:err113 // dynamic error with context
}

// ErrTaskFailedWithStatus returns an error with task failure details.
func ErrTaskFailedWithStatus(upid, status string) error {
	return fmt.Errorf("pve: task %s failed with status: %s", upid, status) //nolint:err113 // dynamic error with context
}

// ErrInsufficientResources returns an error when resources are insufficient.
func ErrInsufficientResources(node string, cpuReq int, memReqMB int) error {
	return fmt.Errorf("pve: node %q has insufficient resources (need CPU: %d, RAM: %dMB)", node, cpuReq, memReqMB) //nolint:err113 // dynamic error with context
}

// ErrSecurityGroupNotFound returns an error when a firewall group is not found.
func ErrSecurityGroupNotFound(name string) error {
	return fmt.Errorf("pve: firewall group %q not found", name) //nolint:err113 // dynamic error with context
}

// ErrCloudInitAttachFailed returns an error when cloud-init attachment fails.
func ErrCloudInitAttachFailed(vmid int, reason string) error {
	return fmt.Errorf("pve: failed to attach cloud-init to VM %d: %s", vmid, reason) //nolint:err113 // dynamic error with context
}
