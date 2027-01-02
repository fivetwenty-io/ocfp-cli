package commands

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocmark"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// Proxmox destroys every disk a VM's configuration names, and a disk the VM
// owns can't be detached from it. So a kept disk is handed to the bloc's disk
// holder, a VM that never runs, before its owner is deleted.

var errHolder = errors.New("the bloc's disk holder can't be used")

// holderMaker is a compute manager that can make a disk holder.
type holderMaker interface {
	CreateHolder(ctx context.Context, node, name string, tags []string) (string, error)
}

// diskMover is a storage manager that can hand a disk to another VM.
type diskMover interface {
	serialFinder
	ReassignVolume(ctx context.Context, volumeID, sourceInstanceID, targetInstanceID, targetSlot string) error
}

// A provider that stopped being either would go back to detaching, so the
// build fails instead.
var (
	_ holderMaker = (*pve.ComputeManager)(nil)
	_ diskMover   = (*pve.StorageManager)(nil)
)

// dataDisk is one of the two disks ocfp makes, known for good by its serial.
type dataDisk struct {
	serial, role, label, holderSlot string
}

var dataDisks = []dataDisk{
	{serial: config.BastionDataDiskSerial, role: "bastion-data", label: "bastion data", holderSlot: "scsi1"},
	{serial: config.ArtifactsDataDiskSerial, role: "artifacts-data", label: "artifacts data", holderSlot: "scsi2"},
}

// heldDisk is a kept disk on its way to the holder, or already there.
type heldDisk struct {
	record *state.Resource
	disk   dataDisk
	volume string // what the provider calls it now
}

// holderSet is what the cluster shows of one bloc's disk holders.
type holderSet struct {
	// here is the holder on the owner's node, or nothing.
	here string
	// disks holds, by serial, the disk a holder on any node has.
	disks map[string]struct{ holder, volume string }
	// strangers have the holder's name, and no record of this bloc names them.
	strangers []*cpi.Instance
}

// findHolders reads the holders that the bloc's records name. Two organizations
// can each have a bloc of one name on one cluster, so a holder that no record
// names is left alone. One that a record names and that can't be proved, two on
// the node, and a serial on two of them each stop the run, because ocfp never
// chooses between them.
func (m *TeardownManager) findHolders(
	ctx context.Context, mover diskMover, cluster []*cpi.Instance, node string,
) (holderSet, error) {
	set := holderSet{here: "", disks: map[string]struct{ holder, volume string }{}, strangers: nil}
	bloc := m.options.BlocName

	records, err := m.volumeRecords()
	if err != nil {
		return set, err
	}

	named := map[string]bool{}

	for _, record := range records {
		if holder, _ := record.Properties["holder_vmid"].(string); holder != "" {
			named[holder] = true
		}
	}

	for _, guest := range cluster {
		if !blocmark.ClaimsToKeep(guest, bloc) {
			continue
		}

		if !named[guest.ID] {
			set.strangers = append(set.strangers, guest)

			continue
		}

		if !blocmark.HolderOf(guest, bloc) {
			return set, fmt.Errorf("%w: VM %s (%s) on node %s has the name or the tag of the holder of bloc %s, "+
				"and can't be proved to be it by both tags and its name", errHolder,
				guest.ID, guest.Name, guest.AvailabilityZone, bloc)
		}

		if guest.AvailabilityZone == node {
			if set.here != "" {
				return set, fmt.Errorf("%w: bloc %s has two disk holders on node %s, VMs %s and %s",
					errHolder, bloc, node, set.here, guest.ID)
			}

			set.here = guest.ID
		}

		for _, disk := range dataDisks {
			volume, found, err := mover.VolumeBySerial(ctx, guest.ID, disk.serial)
			if err != nil {
				return set, fmt.Errorf("%w: couldn't read whether VM %s holds a disk with the serial %s: %w",
					errHolder, guest.ID, disk.serial, err)
			}

			if !found {
				continue
			}

			if other, twice := set.disks[disk.serial]; twice {
				return set, fmt.Errorf("%w: two disks carry the serial %s, %s and %s",
					errHolder, disk.serial, other.volume, volume)
			}

			set.disks[disk.serial] = struct{ holder, volume string }{guest.ID, volume}
		}
	}

	return set, nil
}

// recordDisk says which of ocfp's disks a record is of.
func recordDisk(record *state.Resource) (dataDisk, bool) {
	serial, _ := record.Properties["device_serial"].(string)
	role, _ := record.Properties["role"].(string)

	if role == "" {
		// A record from before roles is named like the disk.
		role = "bastion-data"
		if !strings.HasSuffix(record.Name, "-bastion-data") {
			role = "artifacts-data"
		}
	}

	for _, disk := range dataDisks {
		if disk.serial == serial || serial == "" && disk.role == role {
			return disk, true
		}
	}

	return dataDisk{serial: "", role: "", label: "", holderSlot: ""}, false
}

// sortKeptDisks splits the kept disks of a guest into those still to be moved
// and those an earlier run already moved to the holder on the guest's node.
func (m *TeardownManager) sortKeptDisks(
	ctx context.Context, mover diskMover, resource *ResourceToDelete, volumes []string, holders holderSet,
) (toMove, moved []heldDisk, err error) {
	records, err := m.keptRecords()
	if err != nil {
		return nil, nil, err
	}

	onOwner := map[string]string{}

	for _, disk := range dataDisks {
		volume, found, readErr := mover.VolumeBySerial(ctx, resource.ID, disk.serial)
		if readErr != nil {
			return nil, nil, fmt.Errorf("couldn't read whether it holds a disk with the serial %s: %w", disk.serial, readErr)
		}

		if found {
			onOwner[disk.serial] = volume
		}
	}

	for _, id := range volumes {
		record, ok := keptAs(records, id)
		if !ok {
			return nil, nil, fmt.Errorf("the record of disk %s is gone", id)
		}

		found := false

		for _, disk := range dataDisks {
			volume, there := onOwner[disk.serial]
			if !there || !importedIdentityMatches(record.ID, volume) {
				continue
			}

			if other, twice := holders.disks[disk.serial]; twice {
				return nil, nil, fmt.Errorf("%w: two disks carry the serial %s, %s on guest %s and %s on VM %s",
					errHolder, disk.serial, volume, resource.ID, other.volume, other.holder)
			}

			toMove = append(toMove, heldDisk{record: record, disk: disk, volume: volume})
			found = true
		}

		if found {
			continue
		}

		disk, known := recordDisk(record)
		held, there := holders.disks[disk.serial]
		_, stillOnOwner := onOwner[disk.serial]

		if known && there && !stillOnOwner && holders.here != "" && held.holder == holders.here {
			moved = append(moved, heldDisk{record: record, disk: disk, volume: held.volume})

			continue
		}

		return nil, nil, fmt.Errorf("the guest doesn't show disk %s under either of ocfp's serials, and no disk "+
			"holder has it, so neither of ocfp's serials can find it again. %s", id, m.keptAdvice(ctx, id, resource.ID))
	}

	return toMove, moved, nil
}

// holdKeptDisks puts the kept disks of a guest that is to be deleted on the
// bloc's holder. The state learns the holder's VMID before each move and the
// disk's new ID after it, so a run that dies in between knows where to look.
func (m *TeardownManager) holdKeptDisks(
	ctx context.Context, compute cpi.ComputeManager, maker holderMaker, mover diskMover,
	resource *ResourceToDelete, volumes []string,
) error {
	refuse := func(err error) error {
		return fmt.Errorf("refusing to delete %s: %w: %w", resource.ID, errKeptDiskStays, err)
	}

	cluster, err := listInstances(ctx, compute, nil)
	if err != nil {
		return refuse(fmt.Errorf("couldn't list the cluster's guests: %w", err))
	}

	owner := slices.IndexFunc(cluster, func(guest *cpi.Instance) bool { return guest.ID == resource.ID })
	if owner < 0 || cluster[owner].AvailabilityZone == "" {
		return refuse(errors.New("couldn't read which node it is on"))
	}

	node := cluster[owner].AvailabilityZone
	ctx = m.expectGuest(ctx, resource)

	holders, err := m.findHolders(ctx, mover, cluster, node)
	if err != nil {
		return refuse(err)
	}

	m.mentionStrangers(ctx, compute, holders.strangers)

	toMove, moved, err := m.sortKeptDisks(ctx, mover, resource, volumes, holders)
	if err != nil {
		return refuse(err)
	}

	for _, disk := range moved {
		if err := m.recordHeld(disk, holders.here, node, disk.volume); err != nil {
			return refuse(err)
		}
	}

	if len(toMove) == 0 {
		return nil
	}

	holder, ctx, err := m.useHolder(ctx, compute, maker, holders.here, node)
	if err != nil {
		return refuse(err)
	}

	for _, disk := range toMove {
		if err := m.recordHolder(disk, holder, node); err != nil {
			return refuse(err)
		}
	}

	if err := m.stopOwner(ctx, compute, resource); err != nil {
		return refuse(err)
	}

	for _, disk := range toMove {
		if err := m.moveToHolder(ctx, mover, resource, disk, holder, node); err != nil {
			return refuse(err)
		}
	}

	return nil
}

// mentionStrangers names the VMs that have the holder's name and that no record
// of the bloc names. A run that stopped between making a holder and recording it
// leaves one with no disk, so an empty one is said to be empty.
func (m *TeardownManager) mentionStrangers(ctx context.Context, compute cpi.ComputeManager, strangers []*cpi.Instance) {
	for _, guest := range strangers {
		note := ""

		if full, err := compute.GetInstance(ctx, guest.ID); err == nil && len(full.Volumes) == 0 {
			note = ". It holds no disk, as a holder left by a teardown that stopped early does"
		}

		_, _ = fmt.Printf("    • VM %s (%s) on node %s has the name of this bloc's disk holder, and no record of "+
			"this bloc names it, so teardown leaves it alone%s\n", guest.ID, guest.Name, guest.AvailabilityZone, note)
	}
}

// useHolder returns the holder on node, making it when there is none, once its
// tags and name prove it.
func (m *TeardownManager) useHolder(
	ctx context.Context, compute cpi.ComputeManager, maker holderMaker, holder, node string,
) (string, context.Context, error) {
	bloc := m.options.BlocName

	if holder == "" {
		created, err := maker.CreateHolder(ctx, node, pve.HolderName(bloc), pve.HolderTags(bloc))
		if err != nil {
			return "", ctx, err
		}

		holder = created

		_, _ = fmt.Printf("    • Created VM %s (%s) on node %s to keep the disks\n", holder, pve.HolderName(bloc), node)
	}

	ctx = cpi.ExpectGuestByID(ctx, holder, cpi.ExpectedGuest{Name: pve.HolderName(bloc), Bloc: bloc})

	guest, err := compute.GetInstance(ctx, holder)
	if err != nil {
		return "", ctx, fmt.Errorf("%w: couldn't read VM %s: %w", errHolder, holder, err)
	}

	if !blocmark.HolderOf(guest, bloc) {
		return "", ctx, fmt.Errorf("%w: VM %s can't be proved to be it by both tags and its name", errHolder, holder)
	}

	return holder, ctx, nil
}

// stopOwner stops a guest and clears its protection, both of which Proxmox
// needs before it takes a disk from it.
func (m *TeardownManager) stopOwner(ctx context.Context, compute cpi.ComputeManager, resource *ResourceToDelete) error {
	if err := m.refuseLockedGuest(ctx, compute, resource); err != nil {
		return err
	}

	if err := compute.StopInstance(ctx, resource.ID); err != nil {
		return fmt.Errorf("couldn't stop it: %w", err)
	}

	return unprotectGuest(ctx, compute, resource.ID)
}

// unprotectGuest clears a guest's protection where the provider has one.
func unprotectGuest(ctx context.Context, compute cpi.ComputeManager, id string) error {
	optioner, ok := compute.(interface {
		EnsureGuestOptions(ctx context.Context, id string, opts cpi.GuestOptions) error
	})
	if !ok {
		return nil
	}

	if err := optioner.EnsureGuestOptions(ctx, id, cpi.GuestOptions{Protected: false}); err != nil {
		return fmt.Errorf("cannot clear guest protection: %w", err)
	}

	return nil
}

func (m *TeardownManager) moveToHolder(
	ctx context.Context, mover diskMover, resource *ResourceToDelete, disk heldDisk, holder, node string,
) error {
	err := mover.ReassignVolume(ctx, disk.volume, resource.ID, holder, disk.disk.holderSlot)
	if err != nil {
		return fmt.Errorf("couldn't move disk %s to VM %s, so look for it on both: %w", disk.volume, holder, err)
	}

	// Proxmox renames the disk after its new VM.
	volume, found, err := mover.VolumeBySerial(ctx, holder, disk.disk.serial)
	if err != nil {
		return fmt.Errorf("disk %s is on VM %s now, and its new name couldn't be read, so run this again: %w",
			disk.volume, holder, err)
	}

	if !found {
		return fmt.Errorf("the move of disk %s to VM %s was reported as done, and VM %s doesn't show it",
			disk.volume, holder, holder)
	}

	_, _ = fmt.Printf("    • Moved %s to VM %s so it survives the teardown of %s\n", disk.volume, holder, resource.Name)
	logger.Infof("Moved preserved volume %s from instance %s to holder %s as %s", disk.volume, resource.ID, holder, volume)

	return m.recordHeld(disk, holder, node, volume)
}

// recordHolder saves where a disk is about to go.
func (m *TeardownManager) recordHolder(disk heldDisk, holder, node string) error {
	record := *disk.record
	record.Properties = maps.Clone(record.Properties)
	record.Properties["holder_vmid"] = holder
	record.Properties["node"] = node
	record.Properties["device_serial"] = disk.disk.serial

	return m.saveRecord(&record)
}

// recordHeld saves the ID a disk has on the holder.
func (m *TeardownManager) recordHeld(disk heldDisk, holder, node, volume string) error {
	was := disk.record.ID

	record := *disk.record
	record.ID = volume
	record.Properties = maps.Clone(record.Properties)
	record.Properties["vm_id"] = holder
	record.Properties["holder_vmid"] = holder
	record.Properties["node"] = node
	record.Properties["device_serial"] = disk.disk.serial

	if err := m.saveRecord(&record); err != nil {
		return fmt.Errorf("disk %s is on VM %s now: %w", volume, holder, err)
	}

	for i := range m.kept {
		if m.kept[i].id == was {
			m.kept[i].id, m.kept[i].vmID, m.kept[i].node = volume, holder, node
			m.kept[i].holder = pve.HolderName(m.options.BlocName)
			m.kept[i].slot, m.kept[i].label = disk.disk.holderSlot, disk.disk.label
			m.kept[i].size = record.Properties["size_gib"]
		}
	}

	return nil
}

func (m *TeardownManager) saveRecord(record *state.Resource) error {
	if err := m.stateManager.AddResource(record); err != nil {
		return fmt.Errorf("couldn't record disk %s: %w", record.ID, err)
	}

	if err := m.stateManager.Save(); err != nil {
		return fmt.Errorf("couldn't save the state: %w", err)
	}

	return nil
}

// onRecordedHolder fills in a disk that an earlier teardown put on a holder.
// The record has to name the holder as the disk's VM, which is saved only once
// the disk is there, and this run has to have seen the holder.
func (m *TeardownManager) onRecordedHolder(disk keptDisk) keptDisk {
	records, err := m.keptRecords()
	if disk.holder != "" || err != nil {
		return disk
	}

	record, ok := keptAs(records, disk.id)
	if !ok {
		return disk
	}

	vmid, _ := record.Properties["holder_vmid"].(string)
	data, known := recordDisk(record)
	seen := slices.IndexFunc(m.diskHolders, func(guest *ResourceToDelete) bool { return guest.ID == vmid })

	if vmid == "" || record.Properties["vm_id"] != vmid || !known || seen < 0 {
		return disk
	}

	disk.vmID, disk.node = vmid, nodeOf(m.diskHolders[seen])
	disk.holder = m.diskHolders[seen].Name
	disk.slot, disk.label, disk.size = data.holderSlot, data.label, record.Properties["size_gib"]

	return disk
}

// reportHeld says where the disks on a holder are, and how a person deletes
// them. ocfp never does.
func (m *TeardownManager) reportHeld(held []keptDisk) {
	holders := map[string][]keptDisk{}
	for _, disk := range held {
		holders[disk.vmID] = append(holders[disk.vmID], disk)
	}

	bloc := m.options.BlocName

	for _, vmid := range slices.Sorted(maps.Keys(holders)) {
		disks := holders[vmid]

		fmt.Printf("\nKept %d disk(s) of bloc %s in VM %s (%s) on node %s:\n",
			len(disks), bloc, vmid, disks[0].holder, disks[0].node)

		for _, disk := range disks {
			size := ""
			if disk.size != nil {
				size = fmt.Sprintf("  %v GiB", disk.size)
			}

			fmt.Printf("  %s  %s  %s%s\n", disk.slot, disk.label, disk.id, size)
		}

		fmt.Printf("Teardown never deletes this VM or these disks. The next bootstrap of %s takes them back.\n", bloc)
		fmt.Printf("To delete them for good, run on %s. This can't be undone.\n", disks[0].node)
		fmt.Printf("  qm set %s --protection 0 && qm destroy %s\n", vmid, vmid)
	}
}
