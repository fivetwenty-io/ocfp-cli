package commands_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

const (
	holderVMID = "9100"
	movedDisk  = "vmdata:vm-9100-disk-0"
)

// holderCloud is the kept fixture on a provider that can make a disk holder
// and hand a disk to it.
type holderCloud struct {
	*keptCloud

	dir   string
	state *state.Manager
	// serials holds the volume each guest has under each serial.
	serials map[string]map[string]string
	ops     []string
	// savedFirst is what the state file said about the holder when the disk
	// was handed over.
	savedFirst  string
	reassignErr error
	// unread is a node that can't be read.
	unread string
}

type holderCompute struct {
	*keptCompute

	cloud *holderCloud
}

type holderStorage struct {
	*keptStorage

	cloud *holderCloud
}

//nolint:ireturn
func (c *holderCloud) ComputeManager() cpi.ComputeManager {
	return &holderCompute{keptCompute: &keptCompute{nukeCompute: c.compute, cloud: c.keptCloud}, cloud: c}
}

//nolint:ireturn
func (c *holderCloud) StorageManager() cpi.StorageManager {
	return &holderStorage{keptStorage: &keptStorage{nukeStorage: c.storage, cloud: c.keptCloud}, cloud: c}
}

func (c *holderCompute) CreateHolder(_ context.Context, node, name string, tags []string) (string, error) {
	c.cloud.ops = append(c.cloud.ops, "create "+name+" on "+node)
	c.cloud.addGuest(holderVMID, name, node, tags...)

	return holderVMID, nil
}

func (c *holderCompute) StopInstance(_ context.Context, id string) error {
	c.cloud.ops = append(c.cloud.ops, "stop "+id)

	return nil
}

func (c *holderCompute) EnsureGuestOptions(_ context.Context, id string, opts cpi.GuestOptions) error {
	if !opts.Protected {
		c.cloud.ops = append(c.cloud.ops, "unprotect "+id)
	}

	return nil
}

func (c *holderCompute) DeleteInstance(ctx context.Context, id string) error {
	c.cloud.ops = append(c.cloud.ops, "delete "+id)

	return c.keptCompute.DeleteInstance(ctx, id)
}

func (s *holderStorage) VolumeBySerial(_ context.Context, instanceID, serial string) (string, bool, error) {
	volume, found := s.cloud.serials[instanceID][serial]

	return volume, found, nil
}

// GetVolume asks the configured node alone, as Proxmox's does.
func (s *holderStorage) GetVolume(_ context.Context, id string) (*cpi.Volume, error) {
	for key, volumes := range s.cloud.storage.byNodeStorage {
		for _, volume := range volumes {
			if strings.HasPrefix(key, "pvenode1/") && volume.ID == id {
				return volume, nil
			}
		}
	}

	return nil, &cpi.ProviderError{Code: "NotFound", Message: "no such volume"}
}

// LocateVolume asks every node.
func (s *holderStorage) LocateVolume(_ context.Context, id string) (*cpi.VolumeLocation, error) {
	location := &cpi.VolumeLocation{NewVMNode: "pvenode1"}

	for key, volumes := range s.cloud.storage.byNodeStorage {
		node, _, _ := strings.Cut(key, "/")
		if node != s.cloud.unread && slices.ContainsFunc(volumes, func(v *cpi.Volume) bool { return v.ID == id }) {
			location.Nodes = append(location.Nodes, node)
		}
	}

	if len(location.Nodes) == 0 && s.cloud.unread != "" {
		return nil, errors.New("couldn't read which nodes have the volume")
	}

	return location, nil
}

func (s *holderStorage) ReassignVolume(_ context.Context, volumeID, sourceID, targetID, targetSlot string) error {
	s.cloud.ops = append(s.cloud.ops, "move "+volumeID+" to "+targetID+" "+targetSlot)

	record := holderRecord(s.cloud.dir)
	s.cloud.savedFirst, _ = record.Properties["holder_vmid"].(string)

	if s.cloud.reassignErr != nil {
		return s.cloud.reassignErr
	}

	delete(s.cloud.serials[sourceID], "ocfpdata")
	s.cloud.serials[targetID] = map[string]string{"ocfpdata": movedDisk}
	s.cloud.compute.configs[sourceID] = nil
	s.cloud.compute.configs[targetID] = []string{movedDisk}
	s.cloud.rename(volumeID, movedDisk, targetID)

	return nil
}

// rename shows a moved disk as Proxmox does, under its new VM's number.
func (c *holderCloud) rename(from, to, owner string) {
	for _, volumes := range c.storage.byNodeStorage {
		for i, volume := range volumes {
			if volume.ID == from {
				volumes[i] = &cpi.Volume{ID: to, Name: to, AttachedTo: owner}
			}
		}
	}
}

func (c *holderCloud) addGuest(id, name, node string, tags ...string) {
	set := map[string]string{}
	for _, tag := range tags {
		set[tag] = ""
	}

	c.compute.instances = append(c.compute.instances,
		&cpi.Instance{ID: id, Name: name, Tags: set, AvailabilityZone: node, State: cpi.ResourceStateActive})
}

func holderRecord(dir string) *state.Resource {
	stateManager, err := state.NewManager(dir)
	if err != nil {
		panic(err)
	}

	loaded, err := stateManager.Load(keptBloc)
	if err != nil {
		panic(err)
	}

	return loaded.Resources[state.ResourceTypeVolume+"."+keptBloc+"-bastion-data"]
}

func newHolderManager(t *testing.T) (*commands.TeardownManager, *holderCloud) {
	t.Helper()

	manager, cloud := newHolderManagerWith(t, commands.TeardownOptions{}, func(*holderCloud) {})

	if _, err := manager.PrepareResourcesForTest(context.Background()); err != nil {
		t.Fatal(err)
	}

	return manager, cloud
}

// newHolderManagerWith is newHolderManager before anything has been read, with
// the cluster and the state as setUp leaves them.
func newHolderManagerWith(
	t *testing.T, opts commands.TeardownOptions, setUp func(*holderCloud),
) (*commands.TeardownManager, *holderCloud) {
	t.Helper()

	_, kept, dir := newKeptManager(t, opts, true, keptBastion)
	cloud := &holderCloud{
		keptCloud: kept, dir: dir, state: nil,
		serials: map[string]map[string]string{keptBastion: {"ocfpdata": keptVolume}},
	}

	stateManager, err := state.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load(keptBloc); err != nil {
		t.Fatal(err)
	}

	cloud.state = stateManager
	cfg := &config.Config{Name: keptBloc, Provider: "pve"}
	setUp(cloud)
	opts.BlocName = keptBloc

	return commands.NewTeardownManager(cfg, cloud, stateManager, &opts), cloud
}

// recordNames has the bloc's record of a data disk name a holder.
func (c *holderCloud) recordNames(t *testing.T, role, vmid string) {
	t.Helper()

	name := keptBloc + "-" + role
	record := &state.Resource{
		Type: state.ResourceTypeVolume, Name: name, ID: "vmdata:vm-" + vmid + "-disk-1",
		Properties: map[string]interface{}{"preserve": true, "role": role},
	}

	if found, err := c.state.GetResource(state.ResourceTypeVolume, name); err == nil {
		clone := *found
		clone.Properties = maps.Clone(found.Properties)
		record = &clone
	}

	record.Properties["holder_vmid"] = vmid

	if err := c.state.AddResource(record); err != nil {
		t.Fatal(err)
	}

	if err := c.state.Save(); err != nil {
		t.Fatal(err)
	}
}

func deleteBastion(manager *commands.TeardownManager) error {
	return manager.DeleteWithRetryForTest(context.Background(), &commands.ResourceToDelete{
		Type: commands.ResourceInstance, ID: keptBastion, Name: keptBloc + "-bastion",
	})
}

func TestTeardownMovesAKeptDiskToAHolderBeforeItDeletesTheOwner(t *testing.T) {
	manager, cloud := newHolderManager(t)

	var err error

	out := keptStdout(t, func() {
		err = deleteBastion(manager)
		manager.ReportKeptForTest()
	})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}

	want := []string{
		"create ocfpkeep-ocfp-cf1-lab on pvenode1",
		"stop 20000",
		"unprotect 20000",
		"move " + keptVolume + " to 9100 scsi1",
		"unprotect 20000",
		"delete 20000",
	}
	if !slices.Equal(cloud.ops, want) {
		t.Errorf("ops = %q, want %q", cloud.ops, want)
	}

	if len(cloud.detached) != 0 {
		t.Errorf("the disk was detached: %v", cloud.detached)
	}

	if cloud.savedFirst != holderVMID {
		t.Errorf("the holder wasn't saved before the move: %q", cloud.savedFirst)
	}

	record := holderRecord(cloud.dir)
	if record.ID != movedDisk || record.Properties["vm_id"] != holderVMID || record.Properties["node"] != "pvenode1" {
		t.Errorf("record = %s %v", record.ID, record.Properties)
	}

	for _, line := range []string{
		"Kept 1 disk(s) of bloc ocfp-cf1-lab in VM 9100 (ocfpkeep-ocfp-cf1-lab) on node pvenode1:",
		"scsi1  bastion data  " + movedDisk,
		"Teardown never deletes this VM or these disks. The next bootstrap of ocfp-cf1-lab takes them back.",
		"To delete them for good, run on pvenode1. This can't be undone.",
		"qm set 9100 --protection 0 && qm destroy 9100",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("the output has no %q:\n%s", line, out)
		}
	}
}

func TestTeardownUsesTheHolderItAlreadyHas(t *testing.T) {
	manager, cloud := newHolderManager(t)
	cloud.addGuest(holderVMID, "ocfpkeep-"+keptBloc, "pvenode1", "ocfp-disk-holder", "ocfp-keeps--"+keptBloc)
	cloud.recordNames(t, "bastion-data", holderVMID)

	if err := deleteBastion(manager); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if len(cloud.ops) == 0 || cloud.ops[0] != "stop 20000" {
		t.Errorf("ops = %q", cloud.ops)
	}
}

// A run that died between the move and the save left the record on the old ID.
func TestTeardownFindsADiskThatAnEarlierRunMoved(t *testing.T) {
	manager, cloud := newHolderManager(t)
	cloud.addGuest(holderVMID, "ocfpkeep-"+keptBloc, "pvenode1", "ocfp-disk-holder", "ocfp-keeps--"+keptBloc)
	cloud.recordNames(t, "bastion-data", holderVMID)
	cloud.serials = map[string]map[string]string{holderVMID: {"ocfpdata": movedDisk}}
	cloud.compute.configs[keptBastion] = nil

	if err := deleteBastion(manager); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if want := []string{"unprotect 20000", "delete 20000"}; !slices.Equal(cloud.ops, want) {
		t.Errorf("ops = %q, want %q", cloud.ops, want)
	}

	if record := holderRecord(cloud.dir); record.ID != movedDisk || record.Properties["vm_id"] != holderVMID {
		t.Errorf("record = %s %v", record.ID, record.Properties)
	}
}

func TestTeardownStopsAtAHolderItCannotTrust(t *testing.T) {
	name := "ocfpkeep-" + keptBloc
	keeps := "ocfp-keeps--" + keptBloc

	for _, tc := range []struct {
		name  string
		setUp func(*testing.T, *holderCloud)
		says  string
	}{
		{"no holder tag", func(t *testing.T, c *holderCloud) {
			c.addGuest(holderVMID, name, "pvenode1", keeps)
			c.recordNames(t, "bastion-data", holderVMID)
		}, "can't be proved"},
		{"another name", func(t *testing.T, c *holderCloud) {
			c.addGuest(holderVMID, "spare", "pvenode1", "ocfp-disk-holder", keeps)
			c.recordNames(t, "bastion-data", holderVMID)
		}, "can't be proved"},
		{"two on the node", func(t *testing.T, c *holderCloud) {
			c.addGuest(holderVMID, name, "pvenode1", "ocfp-disk-holder", keeps)
			c.addGuest("9101", name, "pvenode1", "ocfp-disk-holder", keeps)
			c.recordNames(t, "bastion-data", holderVMID)
			c.recordNames(t, "artifacts-data", "9101")
		}, "two disk holders"},
		{"the serial is there already", func(t *testing.T, c *holderCloud) {
			c.addGuest(holderVMID, name, "pvenode1", "ocfp-disk-holder", keeps)
			c.serials[holderVMID] = map[string]string{"ocfpdata": movedDisk}
			c.recordNames(t, "bastion-data", holderVMID)
		}, "two disks"},
		{"the serial is on a holder elsewhere", func(t *testing.T, c *holderCloud) {
			c.addGuest("9101", name, "pvenode2", "ocfp-disk-holder", keeps)
			c.serials["9101"] = map[string]string{"ocfpdata": "vmdata:vm-9101-disk-0"}
			c.recordNames(t, "artifacts-data", "9101")
		}, "two disks"},
		{"the disk has no serial", func(t *testing.T, c *holderCloud) {
			c.serials = map[string]map[string]string{}
		}, "neither of ocfp's serials"},
		{"the move fails", func(t *testing.T, c *holderCloud) {
			c.reassignErr = errors.New("refused")
		}, "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, cloud := newHolderManager(t)
			tc.setUp(t, cloud)

			before := holderRecord(cloud.dir)

			err := deleteBastion(manager)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("delete = %v, want it to say %q", err, tc.says)
			}

			if slices.Contains(cloud.ops, "delete "+keptBastion) || len(cloud.detached) != 0 {
				t.Errorf("ops = %q, detached = %v", cloud.ops, cloud.detached)
			}

			after := holderRecord(cloud.dir)
			if after.ID != before.ID {
				t.Errorf("the record's disk went from %s to %s", before.ID, after.ID)
			}

			// A refused move comes after the holder is saved, so that a move
			// that did happen can still be found. The record keeps naming it.
			if tc.says == "refused" {
				return
			}

			moved := slices.ContainsFunc(cloud.ops, func(op string) bool { return strings.HasPrefix(op, "move ") })
			if moved || after.Properties["holder_vmid"] != before.Properties["holder_vmid"] {
				t.Errorf("ops = %q, holder_vmid went from %v to %v",
					cloud.ops, before.Properties["holder_vmid"], after.Properties["holder_vmid"])
			}
		})
	}
}

// Two organizations can each have a bloc of one name on one cluster, so a
// holder that the bloc's record doesn't name is left alone.
func TestTeardownLeavesAnotherBlocsHolderOfTheSameName(t *testing.T) {
	manager, cloud := newHolderManager(t)
	cloud.addGuest("9200", "ocfpkeep-"+keptBloc, "pvenode1", "ocfp-disk-holder", "ocfp-keeps--"+keptBloc)
	cloud.serials["9200"] = map[string]string{"ocfpdata": "vmdata:vm-9200-disk-0"}

	var err error

	out := keptStdout(t, func() { err = deleteBastion(manager) })
	if err != nil {
		t.Fatalf("delete: %v", err)
	}

	if len(cloud.ops) == 0 || cloud.ops[0] != "create ocfpkeep-"+keptBloc+" on pvenode1" {
		t.Errorf("ops = %q", cloud.ops)
	}

	for _, op := range cloud.ops {
		if strings.Contains(op, "9200") {
			t.Errorf("the other holder was touched: %q", cloud.ops)
		}
	}

	if cloud.serials["9200"]["ocfpdata"] != "vmdata:vm-9200-disk-0" {
		t.Errorf("the other holder's disk changed: %v", cloud.serials["9200"])
	}

	if !strings.Contains(out, "VM 9200") {
		t.Errorf("the output doesn't mention the other holder:\n%s", out)
	}
}

// The records of the kept disks are what the next bootstrap goes by, so a full
// teardown has to leave them.
func TestAFullTeardownKeepsTheRecordThatNamesTheHolder(t *testing.T) {
	manager, cloud := newHolderManagerWith(t, commands.TeardownOptions{Nuke: true, Force: true}, func(*holderCloud) {})

	var err error

	out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
	if err != nil {
		t.Fatalf("execute: %v\n%s", err, out)
	}

	record := holderRecord(cloud.dir)
	if record == nil || record.ID != movedDisk || record.Properties["holder_vmid"] != holderVMID {
		t.Fatalf("the record after the run = %+v", record)
	}

	if slices.Contains(cloud.storage.deleted, movedDisk) {
		t.Errorf("deleted the kept disk: %v", cloud.storage.deleted)
	}
}

// A later teardown says again where the disks are and how to delete them.
func TestALaterTeardownNamesTheDisksOnTheRecordedHolder(t *testing.T) {
	manager, _ := newHolderManagerWith(t, commands.TeardownOptions{Nuke: true, Force: true}, func(c *holderCloud) {
		c.addGuest(holderVMID, "ocfpkeep-"+keptBloc, "pvenode1", "ocfp-disk-holder", "ocfp-keeps--"+keptBloc)
		c.recordNames(t, "bastion-data", holderVMID)

		record, err := c.state.GetResource(state.ResourceTypeVolume, keptBloc+"-bastion-data")
		if err != nil {
			t.Fatal(err)
		}

		record.ID = movedDisk
		record.Properties["vm_id"] = holderVMID

		if err := c.state.Save(); err != nil {
			t.Fatal(err)
		}

		c.serials = map[string]map[string]string{holderVMID: {"ocfpdata": movedDisk}}
		c.compute.configs[keptBastion] = nil
		c.compute.configs[holderVMID] = []string{movedDisk}
		c.rename(keptVolume, movedDisk, holderVMID)
	})

	var err error

	out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
	if err != nil {
		t.Fatalf("execute: %v\n%s", err, out)
	}

	for _, line := range []string{
		"in VM 9100 (ocfpkeep-ocfp-cf1-lab) on node pvenode1:",
		"scsi1  bastion data  " + movedDisk,
		"qm set 9100 --protection 0 && qm destroy 9100",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("the output has no %q:\n%s", line, out)
		}
	}
}

// A holder on another node keeps its disk on that node's own storage, which the
// configured node doesn't list.
func TestNukeLooksForAKeptDiskOnEveryNode(t *testing.T) {
	const unrecorded = "vmdata:vm-20001-disk-1"

	for _, tc := range []struct {
		name string
		// node is what the record says, and listed is the node that
		// lists the disk. The config names pvenode1.
		node, listed, unread string
		refused              bool
	}{
		{name: "on the recorded node", node: "pvenode2", listed: "pvenode2"},
		{name: "on the configured node", listed: "pvenode1"},
		// Another node's local storage may hold a leftover of the same name.
		{name: "on a third node only", node: "pvenode2", listed: "pvenode3", refused: true},
		{name: "the record names no node", listed: "pvenode2", refused: true},
		{name: "that node can't be read", node: "pvenode2", listed: "pvenode2", unread: "pvenode2", refused: true},
		{name: "no node lists the disk", node: "pvenode2", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, cloud := newHolderManagerWith(t, commands.TeardownOptions{Nuke: true, Force: true}, func(c *holderCloud) {
				c.addGuest(holderVMID, "ocfpkeep-"+keptBloc, "pvenode2", "ocfp-disk-holder", "ocfp-keeps--"+keptBloc)
				c.recordNames(t, "bastion-data", holderVMID)

				record, err := c.state.GetResource(state.ResourceTypeVolume, keptBloc+"-bastion-data")
				if err != nil {
					t.Fatal(err)
				}

				record.ID = movedDisk
				record.Properties["vm_id"] = holderVMID

				if tc.node != "" {
					record.Properties["node"] = tc.node
				}

				if err := c.state.Save(); err != nil {
					t.Fatal(err)
				}

				c.serials = map[string]map[string]string{holderVMID: {"ocfpdata": movedDisk}}
				c.compute.configs[keptBastion] = nil
				c.compute.configs[holderVMID] = []string{movedDisk}
				c.storage.byNodeStorage["pvenode1/vmdata"] = slices.DeleteFunc(c.storage.byNodeStorage["pvenode1/vmdata"],
					func(v *cpi.Volume) bool { return v.ID == keptVolume })
				c.unread = tc.unread

				if tc.listed != "" {
					key := tc.listed + "/vmdata"
					c.storage.byNodeStorage[key] = append(c.storage.byNodeStorage[key],
						&cpi.Volume{ID: movedDisk, Name: movedDisk, AttachedTo: holderVMID})
				}
			})

			var err error

			out := keptStdout(t, func() { err = manager.Execute(context.Background()) })

			if refused := !slices.Contains(cloud.storage.deleted, unrecorded); refused != tc.refused {
				t.Errorf("refused = %v, want %v, deleted %v", refused, tc.refused, cloud.storage.deleted)
			}

			if (err != nil) != tc.refused {
				t.Errorf("execute = %v\n%s", err, out)
			}

			if slices.Contains(cloud.storage.deleted, movedDisk) || slices.Contains(cloud.ops, "delete "+holderVMID) {
				t.Errorf("deleted = %v, ops = %q", cloud.storage.deleted, cloud.ops)
			}
		})
	}
}
