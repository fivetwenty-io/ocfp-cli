package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
)

// A volume the state marks to be kept is never deleted by teardown, and the
// guest that holds it stays until the disk is off it.

var (
	errKeptDisk      = errors.New("the state marks this volume to be kept")
	errKeptDiskStays = errors.New("a kept disk couldn't be taken off the guest")
	errHeldForGuest  = errors.New("held back, because a guest with a kept disk is still there")
)

// keptDisk is a volume the state marks to be kept.
type keptDisk struct {
	name, id, vmID, node string
}

// keptRecords reads, from the state as it is now, the volumes marked to be kept.
func (m *TeardownManager) keptRecords() ([]*state.Resource, error) {
	if m.stateManager == nil || m.stateManager.Current() == nil {
		return nil, errors.New("cannot verify preserved volumes without bloc state")
	}

	var records []*state.Resource

	for key, record := range m.stateManager.Current().Resources {
		resourceType, _, _ := strings.Cut(key, ".")
		if record != nil && normalizeResourceType(resourceType) == ResourceVolume && shouldPreserveVolume(record.Properties) {
			records = append(records, record)
		}
	}

	sort.Slice(records, func(i, j int) bool { return records[i].ID < records[j].ID })

	return records, nil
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
		m.kept = append(m.kept, keptDisk{name: record.Name, id: record.ID, vmID: owner, node: nodes[record.ID]})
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
	case errors.Is(err, errKeptDiskStays):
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

	_, _ = fmt.Fprintf(os.Stdout, "\nKept, and not deleted:\n")

	for _, disk := range m.kept {
		_, _ = fmt.Fprintf(os.Stdout, "  %s (ID %s), %s\n", disk.name, disk.id, m.whereKept(disk))
	}

	if !m.onPVE() {
		_, _ = fmt.Fprintf(os.Stdout, "ocfp never deletes a kept disk. To delete one, use the provider's own tools. "+
			"The next bootstrap stops until the record of a deleted disk is removed from the state file.\n")
	}
}
