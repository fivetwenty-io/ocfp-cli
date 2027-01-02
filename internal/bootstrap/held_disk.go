package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocmark"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// A teardown on Proxmox leaves a bloc's kept disks on a disk holder. Bootstrap
// takes them back, and never makes an empty disk in place of one it can't
// account for.

var errHeldDisk = errors.New("the disk holder's disk can't be taken back")

// diskTaker is a storage manager that can hand a disk to another VM.
type diskTaker interface {
	VolumeBySerial(ctx context.Context, instanceID, serial string) (string, bool, error)
	ReassignVolume(ctx context.Context, volumeID, sourceInstanceID, targetInstanceID, targetSlot string) error
}

var _ diskTaker = (*pve.StorageManager)(nil)

// holderDisk is a disk that a holder has.
type holderDisk struct {
	holder, node, volume string
}

// takeBack is a data disk that a VM is to have again.
type takeBack struct {
	vmID, vmName, record, serial, slot string
}

func (m *Manager) diskTaker() (diskTaker, bool) {
	if !strings.EqualFold(m.options.Provider, "pve") {
		return nil, false
	}

	taker, ok := m.provider.StorageManager().(diskTaker)

	return taker, ok
}

// namedHolders are the VMIDs that the bloc's own volume records name as
// holders. A bloc's name proves nothing, because two organizations can each
// have a bloc of one name on one cluster.
func (m *Manager) namedHolders() (map[string]bool, error) {
	records, err := m.stateManager.ListResources(state.ResourceTypeVolume)
	if err != nil {
		return nil, fmt.Errorf("%w: couldn't read the bloc's volume records: %w", errHeldDisk, err)
	}

	named := map[string]bool{}

	for _, record := range records {
		if holder, _ := record.Properties["holder_vmid"].(string); holder != "" {
			named[holder] = true
		}
	}

	return named, nil
}

// holderSearch is what the cluster shows of the holders of a bloc's name.
type holderSearch struct {
	// held is the disk on a recorded holder, or nothing.
	held *holderDisk
	// strangers have the holder's name, and no record of the bloc names them.
	strangers []*cpi.Instance
	// offline names the nodes that couldn't be looked at.
	offline []string
}

// findHolderDisk looks for the disk with serial on the holders that the
// bloc's records name. Nothing is read from the disks of any other holder, and
// nothing is changed on it.
func (m *Manager) findHolderDisk(
	ctx context.Context, taker diskTaker, record *state.Resource, serial string,
) (holderSearch, error) {
	var search holderSearch

	named, err := m.namedHolders()
	if err != nil {
		return search, err
	}

	guests, offline, err := listEveryInstance(ctx, m.provider.ComputeManager(), nil)
	if err != nil {
		return search, fmt.Errorf("%w: couldn't read every node, and a kept disk could be on one that wasn't read. "+
			"Run bootstrap again once the node is back or has been removed from the cluster: %w", errHeldDisk, err)
	}

	search.offline = offline
	bloc := m.options.BlocName

	for _, guest := range guests {
		if !blocmark.ClaimsToKeep(guest, bloc) {
			continue
		}

		if !named[guest.ID] {
			search.strangers = append(search.strangers, guest)

			continue
		}

		if !blocmark.HolderOf(guest, bloc) {
			// checkHeldDisk stops for the record's own holder, and says
			// what the record has.
			if record != nil && record.Properties["holder_vmid"] == guest.ID {
				continue
			}

			return search, fmt.Errorf("%w: VM %s (%s) on node %s is recorded as the holder of bloc %s, "+
				"and can't be proved to be it by both tags and its name", errHeldDisk,
				guest.ID, guest.Name, guest.AvailabilityZone, bloc)
		}

		volume, found, err := taker.VolumeBySerial(ctx, guest.ID, serial)
		if err != nil {
			return search, fmt.Errorf("%w: couldn't read whether VM %s holds a disk with the serial %s: %w",
				errHeldDisk, guest.ID, serial, err)
		}

		if !found {
			continue
		}

		ours, err := m.recordsDisk(ctx, record, guest.ID, volume)
		if err != nil {
			return search, err
		}

		if !ours {
			return search, fmt.Errorf("%w: VM %s on node %s holds %s with the serial %s, and the record under %q "+
				"in %s doesn't match it. If the disk is this bloc's, set that record's ID to %s, holder_vmid to %s, "+
				"and node to %s, and then run bootstrap again", errHeldDisk, guest.ID, guest.AvailabilityZone,
				volume, serial, m.recordKey(serial), m.stateManager.StatePath(bloc),
				volume, guest.ID, guest.AvailabilityZone)
		}

		search.held = &holderDisk{holder: guest.ID, node: guest.AvailabilityZone, volume: volume}
	}

	return search, nil
}

// recordsDisk reports whether record says that volume on holder is its disk.
// A teardown that died between the move and the save left the holder right and
// the volume ID old. That is accepted only when the old volume is gone.
func (m *Manager) recordsDisk(ctx context.Context, record *state.Resource, holder, volume string) (bool, error) {
	if record == nil || record.Properties["holder_vmid"] != holder {
		return false, nil
	}

	if record.ID == volume {
		return true, nil
	}

	there, err := m.volumeIsThere(ctx, record.ID)
	if err != nil {
		return false, fmt.Errorf("%w: couldn't read whether disk %s is still there: %w",
			errRecordedVolumeUnknown, record.ID, err)
	}

	return !there, nil
}

// diskRole is what a record calls the disk with serial.
func diskRole(serial string) string {
	if serial == config.ArtifactsDataDiskSerial {
		return "artifacts-data"
	}

	return "bastion-data"
}

// recordKey is the state key of the record of the disk with serial.
func (m *Manager) recordKey(serial string) string {
	name := m.bastionDataVolumeName()
	if serial == config.ArtifactsDataDiskSerial {
		name = m.options.BlocName + "-artifacts-data"
	}

	return state.ResourceTypeVolume + "." + name
}

// strangerHolder stops a run that would make a VM or a disk beside a holder
// that may keep the one it is meant to have.
func (m *Manager) strangerHolder(ctx context.Context, serial string, strangers []*cpi.Instance) error {
	found := make([]string, 0, len(strangers))

	for _, guest := range strangers {
		disks := "disks that couldn't be read"

		if full, err := m.provider.ComputeManager().GetInstance(ctx, guest.ID); err == nil {
			disks = "no disks"
			if len(full.Volumes) > 0 {
				disks = "the disks " + strings.Join(full.Volumes, ", ")
			}
		}

		found = append(found, fmt.Sprintf("VM %s (%s) on node %s with %s", guest.ID, guest.Name, guest.AvailabilityZone, disks))
	}

	bloc := m.options.BlocName

	return fmt.Errorf("%w: nothing recorded in %s says that %s is this bloc's. It may belong to another bloc named %s. "+
		"Bootstrap takes nothing from it, and stops before it makes a VM or a disk. "+
		"If it is yours, record its disk under the key %q, with the volume ID as the ID and the properties "+
		"holder_vmid, node, role %q, device_serial %q, and preserve true. Then run bootstrap again. If it isn't "+
		"yours, or you can't tell, an administrator has to check whose VM it is and what its disks hold",
		errHeldDisk, m.stateManager.StatePath(bloc), strings.Join(found, "; "), bloc,
		m.recordKey(serial), diskRole(serial), serial)
}

// unreadNodes stops a run that would make a VM or a disk while the disk it is
// meant to have can be on a node that is offline.
func (m *Manager) unreadNodes(offline []string) error {
	return fmt.Errorf("%w: a kept disk of bloc %s could be on a node that is offline (%s). "+
		"Bootstrap stops before it makes a VM or a disk. Run it again once the node is back "+
		"or has been removed from the cluster", errHeldDisk, m.options.BlocName, strings.Join(offline, ", "))
}

// unfoundHolder stops a run whose record says that a holder has the disk, when
// no holder proved to be the bloc's has it. The recorded volume ID carries the
// holder's VMID, and Proxmox gives a free VMID out again, so that ID can be
// another VM's disk by now.
func (m *Manager) unfoundHolder(record *state.Resource, serial string, offline []string) error {
	where := ""
	if len(offline) > 0 {
		where = fmt.Sprintf("A kept disk could be on a node that is offline (%s), so run bootstrap again once "+
			"the node is back or has been removed from the cluster. ", strings.Join(offline, ", "))
	}

	holder, _ := record.Properties["holder_vmid"].(string)

	return fmt.Errorf("%w: the record under %q in %s says that VM %s holds disk %s, and that VM can't be proved "+
		"to be a holder of bloc %s with that disk, because it is gone or not seen, lacks the holder's name or one "+
		"of its tags, or has no disk with the serial %s. %sNothing was changed, and bootstrap stops before it makes "+
		"a VM or a disk, or attaches one", errHeldDisk, m.recordKey(serial), m.stateManager.StatePath(m.options.BlocName),
		holder, record.ID, m.options.BlocName, serial, where)
}

// checkHeldDisk is findHolderDisk for a run that is about to make a VM or a
// disk. A recorded disk that is found outside a holder isn't looked for. A
// record that names a holder gets the disk from that holder or stops the run.
// Otherwise a holder that no record names stops it, and so does an offline
// node that can have the disk.
func (m *Manager) checkHeldDisk(ctx context.Context, disk recordedVolume, serial string) (*holderDisk, error) {
	taker, ok := m.diskTaker()
	if !ok {
		return nil, nil //nolint:nilnil // no holder is not an error
	}

	record, _ := m.stateManager.GetResource(state.ResourceTypeVolume, disk.name)
	onHolder := record != nil && record.Properties["holder_vmid"] != nil

	if !onHolder && disk.id != "" {
		there, err := m.volumeIsThere(ctx, disk.id)

		switch {
		case err != nil:
			return nil, fmt.Errorf("%w. %s, and the read failed: %w", errRecordedVolumeUnknown, m.recordedAs(disk), err)
		case there:
			return nil, nil //nolint:nilnil // the recorded disk is accounted for
		}
	}

	search, err := m.findHolderDisk(ctx, taker, record, serial)

	switch {
	case err != nil:
		return nil, err
	case search.held != nil:
		return search.held, nil
	case onHolder:
		return nil, m.unfoundHolder(record, serial, search.offline)
	case len(search.strangers) > 0:
		return nil, m.strangerHolder(ctx, serial, search.strangers)
	case len(search.offline) > 0 && disk.id == "":
		return nil, m.unreadNodes(search.offline)
	}

	return nil, nil //nolint:nilnil // no holder is not an error
}

func (m *Manager) volumeIsThere(ctx context.Context, id string) (bool, error) {
	storage := m.provider.StorageManager()

	if locator, ok := storage.(cpi.VolumeLocator); ok {
		location, err := locator.LocateVolume(ctx, id)
		if err != nil {
			return false, fmt.Errorf("locate volume %s: %w", id, err)
		}

		return location != nil && len(location.Nodes) > 0, nil
	}

	volume, err := storage.GetVolume(ctx, id)
	if cpi.IsNotFound(err) {
		return false, nil
	}

	return volume != nil, err //nolint:wrapcheck // wrapped by the caller
}

// takeBackDisk puts a bloc's data disk back on a VM when a holder has it, or
// when an earlier run moved it and didn't record its new ID. It reports
// whether the disk is on the VM now.
func (m *Manager) takeBackDisk(ctx context.Context, back takeBack) (bool, error) {
	taker, ok := m.diskTaker()
	if !ok {
		return false, nil
	}

	record, _ := m.stateManager.GetResource(state.ResourceTypeVolume, back.record)
	disk := recordedVolume{name: back.record}

	if record != nil {
		disk.id = record.ID
	}

	onVM, found, err := taker.VolumeBySerial(ctx, back.vmID, back.serial)
	if err != nil {
		return false, fmt.Errorf("%w: couldn't read whether VM %s holds a disk with the serial %s: %w",
			errHeldDisk, back.vmID, back.serial, err)
	}

	if found {
		// Only a record that names a holder says that a run is unfinished.
		if record == nil || record.Properties["holder_vmid"] == nil {
			return false, nil
		}

		search, err := m.findHolderDisk(ctx, taker, record, back.serial)

		switch {
		case err != nil:
			return false, err
		case search.held != nil:
			return false, fmt.Errorf("%w: two disks carry the serial %s, %s on VM %s and %s on VM %s",
				errHeldDisk, back.serial, onVM, back.vmID, search.held.volume, search.held.holder)
		}

		// An earlier run moved the disk and stopped before it was done.
		if err := m.recordTakenBack(back, record, onVM); err != nil {
			return false, err
		}

		return true, m.startStopped(ctx, back)
	}

	held, err := m.checkHeldDisk(ctx, disk, back.serial)
	if err != nil || held == nil {
		return false, err
	}

	return true, m.moveBack(ctx, taker, back, record, held)
}

func (m *Manager) moveBack(
	ctx context.Context, taker diskTaker, back takeBack, record *state.Resource, held *holderDisk,
) error {
	compute := m.provider.ComputeManager()
	bloc := m.options.BlocName
	ctx = cpi.ExpectGuestByID(ctx, back.vmID, cpi.ExpectedGuest{Name: back.vmName, Bloc: bloc})
	ctx = cpi.ExpectGuestByID(ctx, held.holder, cpi.ExpectedGuest{Name: pve.HolderName(bloc), Bloc: bloc})

	if err := compute.StopInstance(ctx, back.vmID); err != nil {
		return fmt.Errorf("%w: couldn't stop VM %s: %w", errHeldDisk, back.vmID, err)
	}

	// From here on every way out protects the holder again, because it can
	// have another disk.
	volume, err := m.moveFromHolder(ctx, taker, back, record, held)
	if err != nil {
		return errors.Join(err, m.protectHolder(context.WithoutCancel(ctx), held.holder, true))
	}

	_, _ = fmt.Fprintf(os.Stdout, "    • Took disk %s back from VM %s\n", volume, held.holder)

	if err := m.dropEmptyHolder(ctx, held.holder); err != nil {
		return errors.Join(err, m.protectHolder(context.WithoutCancel(ctx), held.holder, true))
	}

	if err := compute.StartInstance(ctx, back.vmID); err != nil {
		return fmt.Errorf("start VM %s with its data disk: %w", back.vmID, err)
	}

	return nil
}

// moveFromHolder moves a held disk to its VM and records the ID it has there.
func (m *Manager) moveFromHolder(
	ctx context.Context, taker diskTaker, back takeBack, record *state.Resource, held *holderDisk,
) (string, error) {
	// Proxmox takes no disk from a protected VM.
	if err := m.protectHolder(ctx, held.holder, false); err != nil {
		return "", err
	}

	if err := taker.ReassignVolume(ctx, held.volume, held.holder, back.vmID, back.slot); err != nil {
		return "", fmt.Errorf("%w: couldn't move disk %s from VM %s to VM %s: %w",
			errHeldDisk, held.volume, held.holder, back.vmID, err)
	}

	volume, found, err := taker.VolumeBySerial(ctx, back.vmID, back.serial)
	if err != nil || !found {
		return "", fmt.Errorf("%w: disk %s is on VM %s now, and its new name couldn't be read, so run this again: %w",
			errHeldDisk, held.volume, back.vmID, err)
	}

	return volume, m.recordTakenBack(back, record, volume)
}

func (m *Manager) protectHolder(ctx context.Context, holder string, protected bool) error {
	optioner, ok := m.provider.ComputeManager().(interface {
		EnsureGuestOptions(ctx context.Context, id string, opts cpi.GuestOptions) error
	})
	if !ok {
		return nil
	}

	if err := optioner.EnsureGuestOptions(ctx, holder, cpi.GuestOptions{Protected: protected}); err != nil {
		return fmt.Errorf("%w: couldn't set the protection of VM %s: %w", errHeldDisk, holder, err)
	}

	return nil
}

// dropEmptyHolder deletes a holder whose configuration names no disk, and
// protects one that still has a disk.
func (m *Manager) dropEmptyHolder(ctx context.Context, holder string) error {
	guest, err := m.provider.ComputeManager().GetInstance(ctx, holder)
	if err != nil {
		return fmt.Errorf("%w: couldn't read VM %s: %w", errHeldDisk, holder, err)
	}

	if len(guest.Volumes) > 0 {
		return m.protectHolder(ctx, holder, true)
	}

	if err := m.provider.ComputeManager().DeleteInstance(ctx, holder); err != nil {
		return fmt.Errorf("delete the empty disk holder %s: %w", holder, err)
	}

	return nil
}

// recordTakenBack saves the ID a disk has on the VM that has it again.
func (m *Manager) recordTakenBack(back takeBack, record *state.Resource, volume string) error {
	taken := *record
	taken.ID = volume
	taken.Properties = maps.Clone(record.Properties)
	taken.Properties["vm_id"] = back.vmID
	delete(taken.Properties, "holder_vmid")
	delete(taken.Properties, "node")

	if err := m.stateManager.AddResource(&taken); err != nil {
		return fmt.Errorf("record disk %s: %w", volume, err)
	}

	if err := m.stateManager.Save(); err != nil {
		return fmt.Errorf("save disk %s: %w", volume, err)
	}

	return nil
}

func (m *Manager) startStopped(ctx context.Context, back takeBack) error {
	compute := m.provider.ComputeManager()
	ctx = cpi.ExpectGuestByID(ctx, back.vmID, cpi.ExpectedGuest{Name: back.vmName, Bloc: m.options.BlocName})

	guest, err := compute.GetInstance(ctx, back.vmID)
	if err != nil {
		return fmt.Errorf("read VM %s: %w", back.vmID, err)
	}

	if guest.State == cpi.ResourceStateActive {
		return nil
	}

	if err := compute.StartInstance(ctx, back.vmID); err != nil {
		return fmt.Errorf("start VM %s: %w", back.vmID, err)
	}

	return nil
}
