package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

var (
	errRecordedVolumeGone      = errors.New("the recorded data disk doesn't exist")
	errRecordedVolumeUnknown   = errors.New("it isn't known whether the recorded data disk can be used")
	errRecordedVolumeElsewhere = errors.New("the recorded data disk isn't where the new VM would be")
	errUnrecordedVolume        = errors.New("the VM can already have a data disk")
	errVolumeSearchIncomplete  = errors.New("it isn't known whether the VM already has a data disk")
)

// recordedVolume is a data disk that the state holds for a VM about to be made.
type recordedVolume struct {
	name string // the state record's name
	id   string
}

// unrecordedVolume is a data disk that a VM can have although the state holds
// none for it.
type unrecordedVolume struct {
	name, role   string // the state record's name and role
	slot, serial string
}

// checkRecordedVolume stops bootstrap before it makes a VM that couldn't take
// the data disk recorded for it. It changes no record.
func (m *Manager) checkRecordedVolume(ctx context.Context, disk recordedVolume, vmZone string) error {
	// A bloc with no recorded disk asks the provider nothing.
	if disk.id == "" {
		return nil
	}

	storage := m.provider.StorageManager()
	if storage == nil {
		return nil
	}

	if locator, ok := storage.(cpi.VolumeLocator); ok {
		return m.checkVolumeNode(ctx, locator, disk)
	}

	volume, err := storage.GetVolume(ctx, disk.id)

	switch {
	case cpi.IsNotFound(err):
		return m.checkMissingVolume(ctx, storage, disk, vmZone)
	case err != nil:
		return fmt.Errorf("%w. Bootstrap stops before it makes a VM. %s: %w",
			errRecordedVolumeUnknown, m.recordedAs(disk), err)
	case volume == nil:
		return fmt.Errorf("%w. Bootstrap stops before it makes a VM. %s, and the provider gave no answer",
			errRecordedVolumeUnknown, m.recordedAs(disk))
	case volume.Zone != "" && vmZone != "" && volume.Zone != vmZone:
		return m.otherZone(disk, volume.Zone, vmZone)
	}

	return nil
}

func (m *Manager) checkVolumeNode(ctx context.Context, locator cpi.VolumeLocator, disk recordedVolume) error {
	// The disk ID starts with its storage, which is what pvesm lists.
	pool, _, _ := strings.Cut(disk.id, ":")

	location, err := locator.LocateVolume(ctx, disk.id)
	if err != nil {
		return fmt.Errorf("%w. Bootstrap stops before it makes a VM. %s. Check with `pvesm list %s` on a node "+
			"as root, then run bootstrap again. The read failed: %w",
			errRecordedVolumeUnknown, m.recordedAs(disk), pool, err)
	}

	switch {
	case location.Usable:
		return nil
	case len(location.Nodes) == 0:
		return fmt.Errorf("%w. %w. Check first with `pvesm list %s` on a node as root, "+
			"because Proxmox leaves out of a list what the account may not see",
			errRecordedVolumeGone, m.removeRecord(disk), pool)
	case location.NewVMNode == "":
		return fmt.Errorf("%w. %s. It is on node %s, and the config names no node for the new VM, "+
			"so bootstrap stops before it makes one. Set the region to one of the nodes that have it",
			errRecordedVolumeElsewhere, m.recordedAs(disk), strings.Join(location.Nodes, ", "))
	}

	return fmt.Errorf("%w. %s. It is on node %s, and the new VM would be made on node %s, "+
		"so bootstrap stops before it makes one",
		errRecordedVolumeElsewhere, m.recordedAs(disk), strings.Join(location.Nodes, ", "), location.NewVMNode)
}

// checkMissingVolume confirms a not-found answer against the listing, since a
// read that looks in one zone doesn't find a disk in another.
func (m *Manager) checkMissingVolume(ctx context.Context, storage cpi.StorageManager, disk recordedVolume, vmZone string) error {
	volumes, err := storage.ListVolumes(ctx, nil)
	if err != nil {
		return fmt.Errorf("%w. Bootstrap stops before it makes a VM. %s: %w",
			errRecordedVolumeUnknown, m.recordedAs(disk), err)
	}

	for _, volume := range volumes {
		if volume == nil || (volume.ID != disk.id && volume.Name != path.Base(disk.id)) {
			continue
		}

		if volume.Zone != "" && vmZone != "" && volume.Zone != vmZone {
			return m.otherZone(disk, volume.Zone, vmZone)
		}

		return fmt.Errorf("%w. %s. The provider lists it and can't show it, so bootstrap stops before it makes a VM",
			errRecordedVolumeUnknown, m.recordedAs(disk))
	}

	return fmt.Errorf("%w. %w", errRecordedVolumeGone, m.removeRecord(disk))
}

func (m *Manager) recordedAs(disk recordedVolume) string {
	return fmt.Sprintf("Volume %s is recorded in %s under the key %q",
		disk.id, m.stateManager.StatePath(m.options.BlocName), state.ResourceTypeVolume+"."+disk.name)
}

func (m *Manager) otherZone(disk recordedVolume, zone, vmZone string) error {
	return fmt.Errorf("%w. %s. It is in zone %s, and the new VM would be in zone %s, "+
		"so bootstrap stops before it makes one",
		errRecordedVolumeElsewhere, m.recordedAs(disk), zone, vmZone)
}

func (m *Manager) removeRecord(disk recordedVolume) error {
	return errors.New(m.recordedAs(disk) + ". Bootstrap stops before it makes a VM or a disk. " + //nolint:err113 // detail of a sentinel
		"To have a new disk made, remove that record and run bootstrap again")
}
