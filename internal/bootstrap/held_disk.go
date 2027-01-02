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

// findHolderDisk looks for the disk with serial on the holders that the
// bloc's records name. It is taken only when its record names that holder and
// that volume. Holders of the bloc's name that no record names are returned
// apart, and nothing is read from their disks or changed on them.
func (m *Manager) findHolderDisk(
	ctx context.Context, taker diskTaker, record *state.Resource, serial string,
) (*holderDisk, []*cpi.Instance, error) {
	named, err := m.namedHolders()
	if err != nil {
		return nil, nil, err
	}

	guests, err := m.provider.ComputeManager().ListInstances(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: couldn't list the cluster's guests: %w", errHeldDisk, err)
	}

	bloc := m.options.BlocName

	var (
		held      *holderDisk
		strangers []*cpi.Instance
	)

	for _, guest := range guests {
		if !blocmark.ClaimsToKeep(guest, bloc) {
			continue
		}

		if !named[guest.ID] {
			strangers = append(strangers, guest)

			continue
		}

		if !blocmark.HolderOf(guest, bloc) {
			return nil, nil, fmt.Errorf("%w: VM %s (%s) on node %s is recorded as the holder of bloc %s, "+
				"and can't be proved to be it by both tags and its name", errHeldDisk,
				guest.ID, guest.Name, guest.AvailabilityZone, bloc)
		}

		volume, found, err := taker.VolumeBySerial(ctx, guest.ID, serial)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: couldn't read whether VM %s holds a disk with the serial %s: %w",
				errHeldDisk, guest.ID, serial, err)
		}

		if !found {
			continue
		}

		if record == nil || record.Properties["holder_vmid"] != guest.ID || record.ID != volume {
			return nil, nil, fmt.Errorf("%w: VM %s on node %s holds %s with the serial %s, and the record under %q "+
				"in %s doesn't match it. If the disk is this bloc's, set that record's ID to %s, holder_vmid to %s, "+
				"and node to %s, and then run bootstrap again", errHeldDisk, guest.ID, guest.AvailabilityZone,
				volume, serial, m.recordKey(serial), m.stateManager.StatePath(bloc),
				volume, guest.ID, guest.AvailabilityZone)
		}

		held = &holderDisk{holder: guest.ID, node: guest.AvailabilityZone, volume: volume}
	}

	return held, strangers, nil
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
		"holder_vmid, node, role %q, device_serial %q, and preserve true. Then run bootstrap again",
		errHeldDisk, m.stateManager.StatePath(bloc), strings.Join(found, "; "), bloc,
		m.recordKey(serial), diskRole(serial), serial)
}

// checkHeldDisk is findHolderDisk for a run that is about to make a VM or a
// disk. A holder that no record names stops it, unless the disk the record
// names is found.
func (m *Manager) checkHeldDisk(ctx context.Context, disk recordedVolume, serial string) (*holderDisk, error) {
	taker, ok := m.diskTaker()
	if !ok {
		return nil, nil //nolint:nilnil // no holder is not an error
	}

	record, _ := m.stateManager.GetResource(state.ResourceTypeVolume, disk.name)

	held, strangers, err := m.findHolderDisk(ctx, taker, record, serial)
	if err != nil || held != nil || len(strangers) == 0 {
		return held, err
	}

	if disk.id != "" && record != nil && record.Properties["holder_vmid"] == nil {
		there, err := m.volumeIsThere(ctx, disk.id)

		switch {
		case err != nil:
			return nil, fmt.Errorf("%w. %s, and the read failed: %w", errRecordedVolumeUnknown, m.recordedAs(disk), err)
		case there:
			return nil, nil //nolint:nilnil // the recorded disk is accounted for
		}
	}

	return nil, m.strangerHolder(ctx, serial, strangers)
}

func (m *Manager) volumeIsThere(ctx context.Context, id string) (bool, error) {
	storage := m.provider.StorageManager()

	if locator, ok := storage.(cpi.VolumeLocator); ok {
		location, err := locator.LocateVolume(ctx, id)
		if err != nil {
			return false, fmt.Errorf("locate volume %s: %w", id, err)
		}

		return len(location.Nodes) > 0, nil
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
		other, _, err := m.findHolderDisk(ctx, taker, record, back.serial)

		switch {
		case err != nil:
			return false, err
		case other != nil:
			return false, fmt.Errorf("%w: two disks carry the serial %s, %s on VM %s and %s on VM %s",
				errHeldDisk, back.serial, onVM, back.vmID, other.volume, other.holder)
		case record == nil || record.Properties["holder_vmid"] == nil:
			return false, nil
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

	// Proxmox takes no disk from a protected VM.
	if err := m.protectHolder(ctx, held.holder, false); err != nil {
		return err
	}

	if err := taker.ReassignVolume(ctx, held.volume, held.holder, back.vmID, back.slot); err != nil {
		return errors.Join(fmt.Errorf("%w: couldn't move disk %s from VM %s to VM %s: %w",
			errHeldDisk, held.volume, held.holder, back.vmID, err), m.protectHolder(ctx, held.holder, true))
	}

	volume, found, err := taker.VolumeBySerial(ctx, back.vmID, back.serial)
	if err != nil || !found {
		return fmt.Errorf("%w: disk %s is on VM %s now, and its new name couldn't be read, so run this again: %w",
			errHeldDisk, held.volume, back.vmID, errors.Join(err, m.protectHolder(ctx, held.holder, true)))
	}

	if err := m.recordTakenBack(back, record, volume); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(os.Stdout, "    • Took disk %s back from VM %s\n", volume, held.holder)

	if err := m.dropEmptyHolder(ctx, held.holder); err != nil {
		return err
	}

	if err := compute.StartInstance(ctx, back.vmID); err != nil {
		return fmt.Errorf("start VM %s with its data disk: %w", back.vmID, err)
	}

	return nil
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
