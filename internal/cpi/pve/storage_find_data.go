package pve

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

var errStorageNotSearched = errors.New("pve: couldn't read every storage that can hold a data disk")

// vmDiskPattern matches the config keys that hold a VM's own disks.
var vmDiskPattern = regexp.MustCompile(`^(scsi|virtio|sata|ide|efidisk|tpmstate)\d+$`)

var _ cpi.DataVolumeFinder = (*StorageManager)(nil)

// FindDataVolumes looks in the VM's config and on every storage of every node.
// Proxmox VE keeps no tags on a volume and a handover renames it, so a volume
// that belongs to the VM counts unless the config uses it as another disk.
// The error never holds the provider's own text, which can carry its response.
func (m *StorageManager) FindDataVolumes(ctx context.Context, instanceID, slot, serial string) ([]string, error) {
	vmid, err := strconv.Atoi(instanceID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidVMID, instanceID)
	}

	node, err := m.vms().findVMNode(ctx, vmid)
	if err != nil {
		return nil, err
	}

	config, err := m.client.getQemuService().Config(ctx, node, vmid)
	if err != nil {
		return nil, fmt.Errorf("%w: the config of VM %d (%s)", errStorageNotSearched, vmid, describeReadError(err))
	}

	found, others := dataVolumesInConfig(config, slot, serial)

	owned, err := m.volumesOwnedBy(ctx, vmid)
	for _, volume := range owned {
		if !others[volume] {
			found = append(found, volume)
		}
	}

	slices.Sort(found)

	return slices.Compact(found), err
}

// dataVolumesInConfig splits the volumes that a VM's config names into those
// that can be its data disk and those that it uses as something else. A volume
// that was detached but still belongs to the VM is in an unusedN entry.
func dataVolumesInConfig(config map[string]interface{}, slot, serial string) ([]string, map[string]bool) {
	var found []string

	others := make(map[string]bool)

	for key, raw := range config {
		value, _ := raw.(string)
		volume := parseDiskSlotValue(value).VolumeID
		isDisk := vmDiskPattern.MatchString(key)

		switch {
		case volume == "":
		case key == slot, strings.HasPrefix(key, "unused"), isDisk && diskCarriesSerial(value, serial):
			found = append(found, volume)
		case isDisk:
			others[volume] = true
		}
	}

	return found, others
}

// volumesOwnedBy lists the volumes of a VM on every storage that can hold a
// disk. It returns what it found together with an error when it couldn't read
// one of them.
//
// Proxmox reports a storage that is disabled in the same way as one that the
// node doesn't have, and it can't list either. A storage that no node has is
// only named in the log.
func (m *StorageManager) volumesOwnedBy(ctx context.Context, vmid int) ([]string, error) {
	err := m.client.refreshNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: the nodes of the cluster (%s)", errStorageNotSearched, describeReadError(err))
	}

	m.client.nodesMutex.RLock()
	nodes := slices.Clone(m.client.nodes)
	m.client.nodesMutex.RUnlock()

	var owned, unread []string

	enabled := make(map[string]bool) // by storage
	read := make(map[string]bool)    // by place, which is one for a shared storage
	failed := make(map[string]string)

	for _, node := range nodes {
		if node.Status != nodeStatusOnline {
			unread = append(unread, fmt.Sprintf("node %s (%s)", node.Name, nodeOffline))

			continue
		}

		storages, err := m.diskStorages(ctx, node.Name)
		if err != nil {
			unread = append(unread, fmt.Sprintf("the storages of node %s (%s)", node.Name, describeReadError(err)))

			continue
		}

		for _, storage := range storages {
			enabled[storage.name] = enabled[storage.name] || storage.enabled

			place := storage.name
			if !storage.shared {
				place = node.Name + "/" + storage.name
			}

			if !storage.enabled || read[place] {
				continue
			}

			volumes, why := m.ownedOn(ctx, node.Name, storage, vmid)
			if why != "" {
				failed[place] = fmt.Sprintf("storage %s on node %s (%s)", storage.name, node.Name, why)

				continue
			}

			read[place] = true

			delete(failed, place)

			owned = append(owned, volumes...)
		}
	}

	for name, on := range enabled {
		if !on {
			logger.Warnf("PVE: storage %s is disabled, so nobody can see whether it has a disk of VM %d", name, vmid)
		}
	}

	unread = append(unread, slices.Sorted(maps.Values(failed))...)
	if len(unread) > 0 {
		return owned, fmt.Errorf("%w: %s", errStorageNotSearched, strings.Join(unread, ", "))
	}

	return owned, nil
}

// diskStorage is a storage that can hold VM disks, as one node reports it.
type diskStorage struct {
	name                    string
	shared, enabled, active bool
}

func (m *StorageManager) diskStorages(ctx context.Context, node string) ([]diskStorage, error) {
	resp, err := m.client.pveClient.GetCtx(ctx, buildPVEPath(node, "storage"), nil)
	if err != nil {
		return nil, err
	}

	list, ok := resp.([]interface{})
	if !ok {
		return nil, ErrUnexpectedResponseType
	}

	storages := make([]diskStorage, 0, len(list))

	for _, entry := range list {
		data, ok := entry.(map[string]interface{})
		if !ok {
			return nil, ErrUnexpectedResponseType
		}

		if !slices.Contains(strings.Split(getStringFromMap(data, "content"), ","), "images") {
			continue
		}

		// Only a storage that says it is disabled is skipped.
		_, told := data["enabled"]

		storages = append(storages, diskStorage{
			name:    getStringFromMap(data, "storage"),
			shared:  getIntFromMap(data, "shared") == 1,
			enabled: !told || getIntFromMap(data, "enabled") == 1,
			active:  getIntFromMap(data, "active") == 1,
		})
	}

	return storages, nil
}

// ownedOn lists the volumes of a VM on one storage, or says why it can't. It
// leaves out the cloud-init drive and the memory of a snapshot, which Proxmox
// VE makes itself and which hold no data disk.
func (m *StorageManager) ownedOn(ctx context.Context, node string, storage diskStorage, vmid int) ([]string, string) {
	if !storage.active {
		return nil, "not active"
	}

	volumes, err := m.ListVolumes(ctx, map[string]string{"node": node, "storage": storage.name})
	if err != nil {
		return nil, describeReadError(err)
	}

	var owned []string

	for _, volume := range volumes {
		owner, _ := volumeOwner(volume.ID)
		if owner != vmid && volume.AttachedTo != strconv.Itoa(vmid) {
			continue
		}

		if name := fmt.Sprintf("vm-%d-", vmid); strings.Contains(volume.ID, name+"cloudinit") || strings.Contains(volume.ID, name+"state-") {
			continue
		}

		owned = append(owned, volume.ID)
	}

	return owned, ""
}
