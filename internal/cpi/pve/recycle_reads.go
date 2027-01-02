package pve

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// ListEveryInstanceAndOffline lists VMs like ListEveryInstance, and returns
// the names of the offline nodes too. A caller that acts on a VM being absent
// has to know about each node whose VMs nobody could see.
func (m *ComputeManager) ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error) {
	var offline []string

	instances, err := m.listInstances(ctx, filters, func(node, why string) error {
		if why == nodeOffline && node != m.client.config.Node {
			offline = append(offline, node)

			return nil
		}

		return fmt.Errorf("%w: node %s (%s)", ErrNodeNotListed, node, why)
	})
	if err != nil {
		return nil, nil, err
	}

	return instances, offline, nil
}

// VolumeInSlot returns the volume in one disk slot of an instance. It is false
// without an error only when the config was read and the slot is empty.
//
// A reassigned disk has no serial until its options are put back, so right
// after a handover that broke off, the slot is all that tells it.
func (m *StorageManager) VolumeInSlot(ctx context.Context, instanceID, slot string) (string, bool, error) {
	vmid, err := strconv.Atoi(instanceID)
	if err != nil {
		return "", false, fmt.Errorf("%w: %s", ErrInvalidVMID, instanceID)
	}

	node, err := m.vms().findVMNode(ctx, vmid)
	if err != nil {
		return "", false, err
	}

	config, err := m.client.getQemuService().Config(ctx, node, vmid)
	if err != nil {
		return "", false, fmt.Errorf("failed to get VM config: %w", err)
	}

	value, _ := config[slot].(string)
	volume, _, _ := strings.Cut(value, ",")

	return volume, volume != "", nil
}

// InstanceLock returns what Proxmox VE has an instance locked for, such as a
// backup or a migration. It is empty without an error only when the status was
// read and names no lock.
func (m *ComputeManager) InstanceLock(ctx context.Context, instanceID string) (string, error) {
	vmid, err := parseVMID(instanceID)
	if err != nil {
		return "", err
	}

	node, err := m.findVMNode(ctx, vmid)
	if err != nil {
		return "", err
	}

	status, err := m.client.getQemuService().Status(ctx, node, vmid)
	if err != nil {
		return "", fmt.Errorf("failed to get VM status: %w", err)
	}

	lock, isText := status["lock"].(string)
	if status["lock"] != nil && !isText || getStringFromMap(status, "status") == "" {
		return "", fmt.Errorf("%w: the status of VM %d", ErrUnexpectedResponseType, vmid)
	}

	return lock, nil
}
