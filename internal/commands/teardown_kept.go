package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
)

// A volume the state marks to be kept is never deleted by teardown, and the
// guest that holds it stays until the disk is off it.

var (
	errKeptDisk      = errors.New("the state marks this volume to be kept")
	errKeptDiskStays = errors.New("a data disk that is to be kept is still on the guest")
	errHeldForGuest  = errors.New("held back, because a guest that had to stay is still there")
)

// keptDisk is a volume the state marks to be kept.
type keptDisk struct {
	name, id, vmID, node string

	// holder is the name of the disk holder that has it, when one does, and
	// slot, label, and size say what is printed about it then.
	holder, slot, label string
	size                any
}

// volumeRecords reads the state's volume records, as the state is now. A record
// that state sync wrote is keyed by its bare ID and says nothing about whether
// the disk is to be kept, so it isn't one of them.
func (m *TeardownManager) volumeRecords() ([]*state.Resource, error) {
	if m.stateManager == nil || m.stateManager.Current() == nil {
		return nil, errors.New("cannot verify preserved volumes without bloc state")
	}

	var records []*state.Resource

	for key, record := range m.stateManager.Current().Resources {
		resourceType, _, _ := strings.Cut(key, ".")
		if record != nil && normalizeResourceType(resourceType) == ResourceVolume {
			records = append(records, record)
		}
	}

	sort.Slice(records, func(i, j int) bool { return records[i].ID < records[j].ID })

	return records, nil
}

// keptRecords reads the volumes the state marks to be kept.
func (m *TeardownManager) keptRecords() ([]*state.Resource, error) {
	records, err := m.volumeRecords()

	return slices.DeleteFunc(records, func(record *state.Resource) bool {
		return !shouldPreserveVolume(record.Properties)
	}), err
}

// serialFinder is a provider that can say which volume a guest has under one of
// the serials ocfp gives its data disks.
type serialFinder interface {
	VolumeBySerial(ctx context.Context, instanceID, serial string) (string, bool, error)
}

// A provider that stops being a serialFinder would skip the check without a
// word, so the build fails instead.
var _ serialFinder = (*pve.StorageManager)(nil)

// refuseUnknownDisk keeps a guest that still holds an ocfp data disk. A state
// with an old volume ID matches nothing on the guest, so the guest is asked
// what it holds under ocfp's serials before it is destroyed.
func (m *TeardownManager) refuseUnknownDisk(ctx context.Context, resource *ResourceToDelete) error {
	finder, ok := m.provider.StorageManager().(serialFinder)
	if !ok {
		return nil
	}

	records, err := m.volumeRecords()
	if err != nil {
		return fmt.Errorf("refusing to delete %s: %w: %w", resource.ID, errKeptDiskStays, err)
	}

	ctx = m.expectGuest(ctx, resource)

	for _, serial := range []string{config.BastionDataDiskSerial, config.ArtifactsDataDiskSerial} {
		volume, found, err := finder.VolumeBySerial(ctx, resource.ID, serial)
		if err != nil {
			return fmt.Errorf("refusing to delete %s: %w: couldn't read whether it holds a disk with the serial %s: %w",
				resource.ID, errKeptDiskStays, serial, err)
		}

		if !found || m.tookOff(volume, resource.ID) {
			continue
		}

		named, kept := false, false

		for _, record := range records {
			if importedIdentityMatches(record.ID, volume) {
				named = true
				kept = kept || shouldPreserveVolume(record.Properties)
			}
		}

		switch {
		case kept:
			return fmt.Errorf("refusing to delete %s: %w: disk %s is marked to be kept and is still on it. %s",
				resource.ID, errKeptDiskStays, volume, m.keptAdvice(ctx, volume, resource.ID))
		case !named:
			return fmt.Errorf("refusing to delete %s: %w: it holds disk %s, which the state doesn't know. %s",
				resource.ID, errKeptDiskStays, volume, m.keptAdvice(ctx, volume, resource.ID))
		}
	}

	return nil
}

// tookOff reports whether this run detached the volume from the guest.
func (m *TeardownManager) tookOff(volume, guestID string) bool {
	for id, guest := range m.detached {
		if guest == guestID && importedIdentityMatches(id, volume) {
			return true
		}
	}

	return false
}

// keptAs returns the record that keeps the volume with this provider id.
func keptAs(records []*state.Resource, id string) (*state.Resource, bool) {
	for _, record := range records {
		if importedIdentityMatches(record.ID, id) {
			return record, true
		}
	}

	return nil, false
}

// leaveKeptDisks takes the kept volumes out of the plan, whichever way they got
// into it, and remembers them so that the run can name them.
func (m *TeardownManager) leaveKeptDisks(plan []*ResourceToDelete) []*ResourceToDelete {
	records, err := m.keptRecords()
	if err != nil {
		m.noteUnread("state file", err, ResourceVolume, ResourceInstance, ResourceArtifacts)

		return plan
	}

	nodes := map[string]string{}

	for _, record := range records {
		owner, _ := record.Properties["vm_id"].(string)

		for _, resource := range plan {
			if resource.ID == owner && isGuest(resource) {
				nodes[record.ID] = nodeOf(resource)
			}
		}
	}

	kept := func(resource *ResourceToDelete) bool {
		if resource.Type != ResourceVolume {
			return false
		}

		record, ok := keptAs(records, resource.ID)
		if ok && nodeOf(resource) != "" {
			nodes[record.ID] = nodeOf(resource)
		}

		return ok
	}

	plan = slices.DeleteFunc(plan, kept)
	m.unattributed = slices.DeleteFunc(m.unattributed, kept)

	for _, record := range records {
		owner, _ := record.Properties["vm_id"].(string)
		m.kept = append(m.kept, keptDisk{
			name: record.Name, id: record.ID, vmID: owner, node: nodes[record.ID],
			holder: "", slot: "", label: "", size: nil,
		})
	}

	return plan
}

// refuseKeptDisk is the second check, made where a volume is deleted.
func (m *TeardownManager) refuseKeptDisk(id string) error {
	records, err := m.keptRecords()
	if err != nil {
		return fmt.Errorf("refusing to delete volume %s: %w: %w", id, errKeptDisk, err)
	}

	if _, ok := keptAs(records, id); ok {
		return fmt.Errorf("refusing to delete volume %s: %w", id, errKeptDisk)
	}

	return nil
}

// refuseUnknownVolume is the check for a volume that no record names. On a
// provider that gives a disk a new ID when it moves it, such a volume can be a
// data disk that the state still holds under its old ID.
func (m *TeardownManager) refuseUnknownVolume(ctx context.Context, id string) error {
	storage := m.provider.StorageManager()

	finder, ok := storage.(serialFinder)
	if !ok {
		return nil
	}

	records, err := m.volumeRecords()
	if err != nil {
		return fmt.Errorf("refusing to delete volume %s: %w: %w", id, errKeptDisk, err)
	}

	if _, named := keptAs(records, id); named {
		return nil
	}

	if err := m.refuseSerialDisk(ctx, finder, id); err != nil {
		return err
	}

	for _, record := range records {
		if !shouldPreserveVolume(record.Properties) || m.placed(ctx, storage, record) {
			continue
		}

		return fmt.Errorf("refusing to delete volume %s: %w: the provider doesn't show disk %s, which the record "+
			"%s.%s marks to be kept, so this volume may be that disk. No volume without a record of its own "+
			"is deleted until that is settled", id, errKeptDisk, record.ID, state.ResourceTypeVolume, record.Name)
	}

	return nil
}

// guestVolume matches a volume ID that names the guest that owns it.
var guestVolume = regexp.MustCompile(`[:/](?:vm|base)-([0-9]+)-`)

// refuseSerialDisk keeps a volume that the guest it names holds under one of
// ocfp's serials.
func (m *TeardownManager) refuseSerialDisk(ctx context.Context, finder serialFinder, id string) error {
	owner := guestVolume.FindStringSubmatch(id)
	if owner == nil {
		return nil
	}

	instances, err := listInstances(ctx, m.provider.ComputeManager(), nil)
	if err != nil {
		return fmt.Errorf("refusing to delete volume %s: %w: couldn't read whether guest %s is there: %w",
			id, errKeptDisk, owner[1], err)
	}

	if !slices.ContainsFunc(instances, func(instance *cpi.Instance) bool { return instance.ID == owner[1] }) {
		return nil
	}

	for _, serial := range []string{config.BastionDataDiskSerial, config.ArtifactsDataDiskSerial} {
		volume, found, err := finder.VolumeBySerial(ctx, owner[1], serial)
		if err != nil {
			return fmt.Errorf("refusing to delete volume %s: %w: couldn't read whether guest %s holds it under "+
				"the serial %s: %w", id, errKeptDisk, owner[1], serial, err)
		}

		if found && importedIdentityMatches(volume, id) {
			return fmt.Errorf("refusing to delete volume %s: %w: guest %s holds it under the serial %s, and no "+
				"record names it", id, errKeptDisk, owner[1], serial)
		}
	}

	return nil
}

// placed reports whether the provider shows the record's volume. An answer
// that can't be read is no proof that it does. Where volumes sit on nodes,
// GetVolume looks at the configured one only, so the node the record names
// counts too. No other node does, because a volume ID on local storage can be
// on two nodes at once.
func (m *TeardownManager) placed(ctx context.Context, storage cpi.StorageManager, record *state.Resource) bool {
	if locator, ok := storage.(cpi.VolumeLocator); ok {
		location, err := locator.LocateVolume(ctx, record.ID)
		if err != nil || location == nil {
			return false
		}

		node, _ := record.Properties["node"].(string)

		return slices.ContainsFunc(location.Nodes, func(has string) bool {
			return has != "" && (has == location.NewVMNode || has == node)
		})
	}

	volume, err := storage.GetVolume(ctx, record.ID)

	return err == nil && volume != nil
}

// keptDisksOn returns the kept volumes that have to come off a guest before it
// is destroyed: those the state records on it, and those its own configuration
// shows it holds.
func (m *TeardownManager) keptDisksOn(ctx context.Context, compute cpi.ComputeManager, guestID string) ([]string, error) {
	records, err := m.keptRecords()
	if err != nil {
		return nil, fmt.Errorf("read recorded volumes before deleting %s: %w", guestID, err)
	}

	volumes := preservedVolumesForInstance(records, guestID)

	// The guest is asked only when the state leaves a kept disk unplaced.
	if len(volumes) < len(records) {
		guest, err := compute.GetInstance(ctx, guestID)

		switch {
		case cpi.IsNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("read which disks guest %s holds: %w", guestID, err)
		default:
			for _, attached := range guest.Volumes {
				if record, ok := keptAs(records, attached); ok && !slices.Contains(volumes, record.ID) {
					volumes = append(volumes, record.ID)
				}
			}
		}
	}

	sort.Strings(volumes)

	for _, id := range volumes {
		if m.holders == nil {
			m.holders = map[string]string{}
		}

		m.holders[id] = guestID
	}

	return volumes, nil
}

// diskSlotReader is a storage manager that can say which slot of a guest's
// configuration holds a volume.
type diskSlotReader interface {
	VolumeSlot(ctx context.Context, instanceID, volumeID string) (string, bool)
}

// keptAdvice says what a person can do with a disk that couldn't be taken off
// its guest. ocfp itself never moves or deletes it.
func (m *TeardownManager) keptAdvice(ctx context.Context, volumeID, guestID string) string {
	if !m.onPVE() {
		return fmt.Sprintf("Volume %s is kept. If you no longer want it, delete it with the provider's own tools. "+
			"The next bootstrap then stops until its record, %s, is removed from the state file",
			volumeID, m.keptRecordKey(volumeID))
	}

	slot, where := "<slot>", fmt.Sprintf(", where <slot> is the line of `qm config %s` that names %s", guestID, volumeID)

	if reader, ok := m.provider.StorageManager().(diskSlotReader); ok {
		if read, found := reader.VolumeSlot(ctx, guestID, volumeID); found {
			slot, where = read, ""
		}
	}

	return fmt.Sprintf("The disk is safe where it is, on VM %[1]s. Deleting that VM by hand would delete the disk too. "+
		"To keep it, first move it to another stopped VM on the same node with "+
		"`qm disk move %[1]s %[2]s --target-vmid <stopped VMID>`%[3]s, and add `--target-disk <free slot>` "+
		"if the other VM already uses that slot. ocfp never runs this", guestID, slot, where)
}

// keptRecordKey is the state file's key for the record that keeps a volume.
func (m *TeardownManager) keptRecordKey(volumeID string) string {
	records, err := m.keptRecords()
	if err == nil {
		if record, ok := keptAs(records, volumeID); ok {
			return state.ResourceTypeVolume + "." + record.Name
		}
	}

	return "the volume's record"
}

// noteStayed records whether a guest is still there because of a kept disk.
func (m *TeardownManager) noteStayed(guestID string, err error) {
	switch {
	case err == nil:
		delete(m.stayed, guestID)
		delete(m.unseen, guestID)
	case errors.Is(err, errKeptDiskStays), errors.Is(err, errGuestUnseen),
		errors.Is(err, errGuestLocked), errors.Is(err, errLockUnread):
		if errors.Is(err, errGuestUnseen) {
			if m.unseen == nil {
				m.unseen = map[string]error{}
			}

			m.unseen[guestID] = err
		}

		if m.stayed == nil {
			m.stayed = map[string]bool{}
		}

		m.stayed[guestID] = true
	}
}

// heldForGuest reports whether a resource has to wait, because a guest that
// stayed may need it. Only guests and load balancers come before or beside one
// in the order of deletion.
func (m *TeardownManager) heldForGuest(resource *ResourceToDelete) bool {
	return len(m.stayed) > 0 && !isGuest(resource) && resource.Type != ResourceLoadBalancer
}

// whereKept says where a kept disk is, as far as this run knows.
func (m *TeardownManager) whereKept(disk keptDisk) string {
	var where string

	holder := m.holders[disk.id]
	if holder == "" {
		holder = disk.vmID
	}

	switch guest := m.detached[disk.id]; {
	case disk.holder != "":
		where = "on VM " + disk.vmID + " (" + disk.holder + ")"
	case guest != "":
		where = "detached from guest " + guest
	case holder == "":
		where = "on no recorded guest"
	case m.stayed[holder]:
		where = "still on guest " + holder
	default:
		where = "recorded on guest " + holder
	}

	if disk.node != "" {
		where += ", node " + disk.node
	}

	return where
}

func (m *TeardownManager) keptSection() ui.Section {
	rows := make([][]string, 0, len(m.kept))
	for _, disk := range m.kept {
		rows = append(rows, []string{disk.name, disk.id, m.whereKept(disk)})
	}

	return ui.Section{
		Title:   fmt.Sprintf("Kept, and not deleted (%d)", len(rows)),
		Headers: []string{"NAME", "ID", "WHERE"},
		Rows:    rows,
	}
}

// reportKept names the kept disks at the end of a run. A dry run's plan has
// already named them, and its stdout may be JSON.
func (m *TeardownManager) reportKept() {
	if m.options.DryRun || len(m.kept) == 0 {
		return
	}

	var held, other []keptDisk

	for _, disk := range m.kept {
		disk = m.onRecordedHolder(disk)

		if disk.holder != "" {
			held = append(held, disk)
		} else {
			other = append(other, disk)
		}
	}

	if len(other) > 0 {
		_, _ = fmt.Fprintf(os.Stdout, "\nKept, and not deleted:\n")
	}

	for _, disk := range other {
		_, _ = fmt.Fprintf(os.Stdout, "  %s (ID %s), %s\n", disk.name, disk.id, m.whereKept(disk))
	}

	m.reportHeld(held)

	if !m.onPVE() {
		_, _ = fmt.Fprintf(os.Stdout, "ocfp never deletes a kept disk. To delete one, use the provider's own tools. "+
			"The next bootstrap stops until the record of a deleted disk is removed from the state file.\n")
	}
}
