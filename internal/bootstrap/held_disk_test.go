package bootstrap_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

const (
	onHolder  = "local-lvm-data:vm-9100-disk-0"
	onBastion = "local-lvm-data:vm-100-disk-1"
)

// heldCloud is a PVE cluster where a disk holder has the bloc's data disk.
type heldCloud struct {
	*fakeComputeEnhanced

	holder *cpi.Instance
	// other is a holder of another bloc of the same name.
	other *cpi.Instance
	// serials holds the volume each guest has under the bastion disk's serial.
	serials map[string]string
	ops     []string
	made    string
	// offline names the nodes that are offline.
	offline []string
	// keeps names the disks the holder has besides the bastion's.
	keeps []string
}

func (c *heldCloud) ListInstances(ctx context.Context, filters map[string]string) ([]*cpi.Instance, error) {
	instances, err := c.fakeComputeEnhanced.ListInstances(ctx, filters)
	if c.holder != nil {
		instances = append(instances, c.holder)
	}

	if c.other != nil {
		instances = append(instances, c.other)
	}

	return instances, err
}

func (c *heldCloud) ListEveryInstanceAndOffline(
	ctx context.Context, filters map[string]string,
) ([]*cpi.Instance, []string, error) {
	instances, err := c.ListInstances(ctx, filters)

	return instances, c.offline, err
}

func (c *heldCloud) CreateInstance(ctx context.Context, req *cpi.InstanceRequest) (*cpi.Instance, error) {
	instance, err := c.fakeComputeEnhanced.CreateInstance(ctx, req)
	if instance != nil {
		c.made = instance.ID
	}

	return instance, err
}

func (c *heldCloud) GetInstance(ctx context.Context, id string) (*cpi.Instance, error) {
	if c.other != nil && id == c.other.ID {
		clone := *c.other
		clone.Volumes = []string{c.serials[id]}

		return &clone, nil
	}

	if c.holder != nil && id == c.holder.ID {
		clone := *c.holder
		clone.Volumes = slices.Clone(c.keeps)

		if volume := c.serials[id]; volume != "" {
			clone.Volumes = append(clone.Volumes, volume)
		}

		return &clone, nil
	}

	return c.fakeComputeEnhanced.GetInstance(ctx, id)
}

func (c *heldCloud) StopInstance(_ context.Context, id string) error {
	c.ops = append(c.ops, "stop "+id)

	return nil
}

func (c *heldCloud) StartInstance(_ context.Context, id string) error {
	c.ops = append(c.ops, "start "+id)

	return nil
}

func (c *heldCloud) DeleteInstance(_ context.Context, id string) error {
	c.ops = append(c.ops, "delete "+id)

	return nil
}

func (c *heldCloud) EnsureGuestOptions(_ context.Context, id string, opts cpi.GuestOptions) error {
	if opts.Protected {
		c.ops = append(c.ops, "protect "+id)
	} else {
		c.ops = append(c.ops, "unprotect "+id)
	}

	return nil
}

type heldStorage struct {
	nodeStorage

	cloud *heldCloud
	// serial is the one the held disk carries.
	serial string
	// attached is the disk last attached.
	attached string
	// afterMove runs once a disk has been handed over.
	afterMove func()
	// found and unread answer the search for an unrecorded data disk, and
	// searched says whether it was made.
	found    []string
	unread   error
	searched bool
}

// FindDataVolumes makes this a provider like Proxmox VE, whose volumes don't
// say which bloc they belong to.
func (s *heldStorage) FindDataVolumes(context.Context, string, string, string) ([]string, error) {
	s.searched = true

	return s.found, s.unread
}

func (s *heldStorage) VolumeBySerial(_ context.Context, instanceID, serial string) (string, bool, error) {
	if serial != s.serial {
		return "", false, nil
	}

	volume, found := s.cloud.serials[instanceID]

	return volume, found, nil
}

func (s *heldStorage) AttachVolume(ctx context.Context, volumeID, instanceID, device string) error {
	s.attached = volumeID

	return s.nodeStorage.AttachVolume(ctx, volumeID, instanceID, device)
}

func (s *heldStorage) ReassignVolume(_ context.Context, volumeID, sourceID, targetID, targetSlot string) error {
	s.cloud.ops = append(s.cloud.ops, "move "+volumeID+" from "+sourceID+" "+targetSlot)
	delete(s.cloud.serials, sourceID)
	s.cloud.serials[targetID] = onBastion

	if s.afterMove != nil {
		s.afterMove()
	}

	return nil
}

func newHeldBastion(t *testing.T) (*bootstrap.Manager, *heldCloud, *heldStorage, *state.Manager) {
	t.Helper()

	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load("prod"); err != nil {
		t.Fatal(err)
	}

	setupBastionPrerequisites(t, stateManager)

	err = stateManager.AddResource(&state.Resource{
		ID: onHolder, Type: state.ResourceTypeVolume, Name: "prod-bastion-data", State: "active",
		Properties: map[string]interface{}{
			"role": "bastion-data", "preserve": true, "vm_id": "9100", "holder_vmid": "9100", "node": "pve2",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := createComputeTestConfig()
	cfg.Bastion.Data = config.BastionDataConfig{
		Enabled: true, DiskSizeGiB: 64, StoragePool: "local-lvm-data",
		Filesystem: config.BastionFilesystemExt4, Mountpoint: "/data",
	}

	cloud := &heldCloud{
		fakeComputeEnhanced: newFakeComputeEnhanced(),
		holder: &cpi.Instance{
			ID: "9100", Name: "ocfpkeep-prod", AvailabilityZone: "pve2", State: "stopped",
			Tags: map[string]string{"ocfp-disk-holder": "", "ocfp-keeps--prod": ""},
		},
		serials: map[string]string{"9100": onHolder},
	}
	storage := &heldStorage{cloud: cloud, serial: config.BastionDataDiskSerial}
	provider := &fakeProvWithStorage{n: &fakeNet{}, c: cloud, s: storage}

	return bootstrap.NewManager(cfg, provider, stateManager, &bootstrap.Options{
		BlocName: "prod", Provider: "pve", Region: "pve1", Yes: true,
	}), cloud, storage, stateManager
}

func bootstrapBastion(manager *bootstrap.Manager) error {
	if err := manager.CreateBastion(context.Background()); err != nil {
		return err
	}

	return manager.EnsureBastionDataVolume(context.Background())
}

func TestBootstrapTakesTheDiskBackFromItsHolder(t *testing.T) {
	t.Parallel()

	manager, cloud, storage, stateManager := newHeldBastion(t)
	if err := bootstrapBastion(manager); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	if cloud.lastReq.Node != "pve2" || !cloud.lastReq.CreateStopped {
		t.Errorf("the VM was asked for on node %q, stopped %v", cloud.lastReq.Node, cloud.lastReq.CreateStopped)
	}

	want := []string{
		"stop " + cloud.made,
		"unprotect 9100",
		"move " + onHolder + " from 9100 scsi1",
		"delete 9100",
		"start " + cloud.made,
	}
	if !slices.Equal(cloud.ops, want) {
		t.Errorf("ops = %q, want %q", cloud.ops, want)
	}

	if storage.called("CreateVolume") || storage.called("AttachVolume") {
		t.Errorf("calls = %v", storage.calls)
	}

	record, err := stateManager.GetResource(state.ResourceTypeVolume, "prod-bastion-data")
	if err != nil {
		t.Fatal(err)
	}

	if record.ID != onBastion || record.Properties["vm_id"] != cloud.made || record.Properties["holder_vmid"] != nil {
		t.Errorf("record = %s %v", record.ID, record.Properties)
	}
}

func TestBootstrapStopsAtAHolderItCannotTrust(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		setUp func(*heldCloud, *heldStorage)
		says  string
	}{
		"no holder tag": {func(c *heldCloud, _ *heldStorage) {
			c.holder.Tags = map[string]string{"ocfp-keeps--prod": ""}
		}, "can't be proved"},
		"the recorded disk is still somewhere else": {func(c *heldCloud, s *heldStorage) {
			c.serials["9100"] = "local-lvm-data:vm-9100-disk-7"
			s.location = &cpi.VolumeLocation{Nodes: []string{"pve1"}, NewVMNode: "pve1", Usable: true}
		}, "doesn't match"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager, cloud, storage, _ := newHeldBastion(t)
			tc.setUp(cloud, storage)

			err := bootstrapBastion(manager)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("bootstrap = %v, want it to say %q", err, tc.says)
			}

			if cloud.lastReq != nil || storage.called("CreateVolume") || len(cloud.ops) != 0 {
				t.Errorf("ops = %q, calls = %v", cloud.ops, storage.calls)
			}
		})
	}
}

// A holder that has the artifacts disk too stays, and is protected again.
func TestAHolderWithAnotherDiskStaysProtected(t *testing.T) {
	t.Parallel()

	manager, cloud, _, _ := newHeldBastion(t)
	cloud.keeps = []string{"local-lvm-data:vm-9100-disk-1"}

	if err := bootstrapBastion(manager); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	if slices.Contains(cloud.ops, "delete 9100") || !slices.Contains(cloud.ops, "protect 9100") {
		t.Errorf("ops = %q", cloud.ops)
	}
}

// A run that moved the disk and died left the record on the holder's ID.
func TestBootstrapRecordsADiskThatAnEarlierRunMovedBack(t *testing.T) {
	t.Parallel()

	manager, cloud, storage, stateManager := newHeldBastion(t)
	cloud.instances["100"] = &cpi.Instance{ID: "100", Name: "prod-bastion", State: "stopped"}
	cloud.serials = map[string]string{"100": onBastion}

	err := stateManager.AddResource(&state.Resource{
		ID: "100", Type: state.ResourceTypeInstance, Name: "prod-bastion", State: "active",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := manager.EnsureBastionDataVolume(context.Background()); err != nil {
		t.Fatalf("EnsureBastionDataVolume: %v", err)
	}

	if want := []string{"start 100"}; !slices.Equal(cloud.ops, want) {
		t.Errorf("ops = %q, want %q", cloud.ops, want)
	}

	if storage.called("AttachVolume") {
		t.Errorf("calls = %v", storage.calls)
	}

	record, err := stateManager.GetResource(state.ResourceTypeVolume, "prod-bastion-data")
	if err != nil {
		t.Fatal(err)
	}

	if record.ID != onBastion || record.Properties["vm_id"] != "100" {
		t.Errorf("record = %s %v", record.ID, record.Properties)
	}
}

// The artifacts VM takes its disk back the same way.
func TestTheArtifactsVMTakesItsDiskBack(t *testing.T) {
	t.Parallel()

	manager, cloud, storage, stateManager := newHeldBastion(t)
	cloud.instances["101"] = &cpi.Instance{ID: "101", Name: "prod-artifacts", State: "stopped"}
	storage.serial = config.ArtifactsDataDiskSerial

	err := stateManager.AddResource(&state.Resource{
		ID: onHolder, Type: state.ResourceTypeVolume, Name: "prod-artifacts-data", State: "active",
		Properties: map[string]interface{}{"role": "artifacts-data", "preserve": true, "vm_id": "9100", "holder_vmid": "9100"},
	})
	if err != nil {
		t.Fatal(err)
	}

	volume, err := manager.AttachArtifactsDataVolume(context.Background(), "101", "prod-artifacts")
	if err != nil || volume.ID != onBastion {
		t.Fatalf("AttachArtifactsDataVolume = %v, %v", volume, err)
	}

	want := []string{"stop 101", "unprotect 9100", "move " + onHolder + " from 9100 scsi1", "delete 9100", "start 101"}
	if !slices.Equal(cloud.ops, want) {
		t.Errorf("ops = %q, want %q", cloud.ops, want)
	}

	if storage.called("CreateVolume") || storage.called("AttachVolume") {
		t.Errorf("calls = %v", storage.calls)
	}
}

// otherHolder adds the holder of another organization's bloc of the same name.
func otherHolder(cloud *heldCloud) {
	clone := *cloud.holder
	clone.ID = "9200"
	cloud.other = &clone
	cloud.serials["9200"] = "local-lvm-data:vm-9200-disk-0"
}

// A bloc's name proves nothing, so a holder is taken from only on the word of
// the bloc's own record.
func TestBootstrapTakesNothingFromAHolderItsRecordDoesNotName(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		setUp func(*testing.T, *heldCloud, *state.Manager)
		says  []string
	}{
		"no record": {func(t *testing.T, c *heldCloud, s *state.Manager) {
			t.Helper()

			if err := s.RemoveResource(state.ResourceTypeVolume, "prod-bastion-data"); err != nil {
				t.Fatal(err)
			}

			otherHolder(c)
			c.holder = nil
		}, []string{"VM 9200", "pve2", "vm-9200-disk-0", "another bloc", "volume.prod-bastion-data", "administrator"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager, cloud, storage, stateManager := newHeldBastion(t)
			tc.setUp(t, cloud, stateManager)

			err := bootstrapBastion(manager)
			if err == nil {
				t.Fatal("bootstrap went on")
			}

			for _, want := range tc.says {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to say %q", err, want)
				}
			}

			// No text of ours tells anyone to delete a VM that can't be
			// proved theirs.
			if strings.Contains(err.Error(), "delet") {
				t.Errorf("error = %v", err)
			}

			if cloud.lastReq != nil || storage.called("CreateVolume") || len(cloud.ops) != 0 {
				t.Errorf("ops = %q, calls = %v", cloud.ops, storage.calls)
			}
		})
	}
}

// The other bloc's holder doesn't stop a bloc whose record names its own.
func TestBootstrapTakesItsOwnDiskBesideAnotherBlocsHolder(t *testing.T) {
	t.Parallel()

	manager, cloud, _, _ := newHeldBastion(t)
	otherHolder(cloud)

	if err := bootstrapBastion(manager); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	for _, op := range cloud.ops {
		if strings.Contains(op, "9200") {
			t.Errorf("the other holder was touched: %q", cloud.ops)
		}
	}

	if cloud.serials["9200"] != "local-lvm-data:vm-9200-disk-0" {
		t.Errorf("the other holder's disk changed: %q", cloud.serials["9200"])
	}
}

// A bloc whose recorded disk is found isn't stopped by another bloc's holder.
func TestAnotherBlocsHolderDoesNotStopABlocThatHasItsDisk(t *testing.T) {
	t.Parallel()

	manager, cloud, storage, stateManager := newHeldBastion(t)
	otherHolder(cloud)
	cloud.holder = nil
	storage.location = &cpi.VolumeLocation{Nodes: []string{"pve1"}, NewVMNode: "pve1", Usable: true}

	record, err := stateManager.GetResource(state.ResourceTypeVolume, "prod-bastion-data")
	if err != nil {
		t.Fatal(err)
	}

	delete(record.Properties, "holder_vmid")

	if err := manager.CreateBastion(context.Background()); err != nil {
		t.Fatalf("CreateBastion: %v", err)
	}

	if len(cloud.ops) != 0 {
		t.Errorf("ops = %q", cloud.ops)
	}
}

// The holder can still have the other disk, so a run that fails after it
// cleared the protection sets it again.
func TestAFailedSaveProtectsTheHolderAgain(t *testing.T) {
	t.Parallel()

	manager, cloud, storage, stateManager := newHeldBastion(t)
	cloud.keeps = []string{"local-lvm-data:vm-9100-disk-1"}

	// A save of an existing state writes its backup first, and no user can
	// rename a file onto a directory. A folder's mode wouldn't stop root.
	if err := stateManager.Save(); err != nil {
		t.Fatal(err)
	}

	backup := stateManager.StatePath("prod") + ".backup"
	storage.afterMove = func() {
		err := errors.Join(os.RemoveAll(backup), os.Mkdir(backup, 0o700),
			os.WriteFile(filepath.Join(backup, "in-the-way"), nil, 0o600))
		if err != nil {
			t.Errorf("block the save: %v", err)
		}
	}

	err := bootstrapBastion(manager)
	if err == nil || !strings.Contains(err.Error(), "save disk") {
		t.Fatalf("bootstrap = %v", err)
	}

	if len(cloud.ops) == 0 || cloud.ops[len(cloud.ops)-1] != "protect 9100" {
		t.Errorf("ops = %q", cloud.ops)
	}
}

// A teardown that died between the move and the save left the holder right and
// the volume ID old.
func TestBootstrapTakesADiskWhoseMoveWasNotRecorded(t *testing.T) {
	t.Parallel()

	manager, cloud, _, stateManager := newHeldBastion(t)

	record, err := stateManager.GetResource(state.ResourceTypeVolume, "prod-bastion-data")
	if err != nil {
		t.Fatal(err)
	}

	record.ID = "local-lvm-data:vm-101-disk-1"

	if err := bootstrapBastion(manager); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	if !slices.Contains(cloud.ops, "move "+onHolder+" from 9100 scsi1") {
		t.Errorf("ops = %q", cloud.ops)
	}
}

// A kept disk can be on a node that can't be read, so nothing is made.
func TestBootstrapMakesNoDataDiskWhileANodeIsOffline(t *testing.T) {
	t.Parallel()

	manager, cloud, storage, stateManager := newHeldBastion(t)
	cloud.holder = nil
	cloud.serials = map[string]string{}
	cloud.offline = []string{"pve3"}
	cloud.instances["100"] = &cpi.Instance{ID: "100", Name: "prod-bastion", State: "active"}

	if err := stateManager.RemoveResource(state.ResourceTypeVolume, "prod-bastion-data"); err != nil {
		t.Fatal(err)
	}

	err := stateManager.AddResource(&state.Resource{
		ID: "100", Type: state.ResourceTypeInstance, Name: "prod-bastion", State: "active",
	})
	if err != nil {
		t.Fatal(err)
	}

	err = manager.EnsureBastionDataVolume(context.Background())
	if err == nil {
		t.Fatal("bootstrap went on")
	}

	for _, want := range []string{"pve3", "kept disk", "removed from the cluster"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to say %q", err, want)
		}
	}

	if storage.called("CreateVolume") || len(cloud.ops) != 0 {
		t.Errorf("ops = %q, calls = %v", cloud.ops, storage.calls)
	}

	if _, err := stateManager.GetResource(state.ResourceTypeVolume, "prod-bastion-data"); err == nil {
		t.Error("a disk was recorded")
	}
}

// A bloc whose recorded disk is found isn't stopped by an offline node.
func TestAnOfflineNodeDoesNotStopABlocThatHasItsDisk(t *testing.T) {
	t.Parallel()

	manager, cloud, storage, stateManager := newHeldBastion(t)
	cloud.holder = nil
	cloud.serials = map[string]string{}
	cloud.offline = []string{"pve3"}
	cloud.instances["100"] = &cpi.Instance{ID: "100", Name: "prod-bastion", State: "active"}
	storage.location = &cpi.VolumeLocation{Nodes: []string{"pve1"}, NewVMNode: "pve1", Usable: true}

	record, err := stateManager.GetResource(state.ResourceTypeVolume, "prod-bastion-data")
	if err != nil {
		t.Fatal(err)
	}

	delete(record.Properties, "holder_vmid")

	err = stateManager.AddResource(&state.Resource{
		ID: "100", Type: state.ResourceTypeInstance, Name: "prod-bastion", State: "active",
	})
	if err != nil {
		t.Fatal(err)
	}

	err = manager.EnsureBastionDataVolume(context.Background())
	if err != nil {
		t.Fatalf("EnsureBastionDataVolume: %v", err)
	}

	if storage.attached != onHolder || storage.attachedTo != "100" {
		t.Errorf("attached %q to %q, want %q to 100", storage.attached, storage.attachedTo, onHolder)
	}
}

// A teardown that moved the artifacts disk and then kept the VM leaves no
// attach pending, and the record still names the holder.
func TestAKeptArtifactsVMTakesItsDiskBackFromTheRecordedHolder(t *testing.T) {
	t.Parallel()

	manager, cloud, storage, stateManager := newHeldBastion(t)
	cloud.instances["101"] = &cpi.Instance{ID: "101", Name: "prod-artifacts", State: "stopped"}
	storage.serial = config.ArtifactsDataDiskSerial

	vm := &state.Resource{
		ID: "101", Type: "artifacts", Name: "prod-artifacts", State: "active",
		Properties: map[string]interface{}{"vm_id": "101"},
	}

	for _, resource := range []*state.Resource{vm, {
		ID: onHolder, Type: state.ResourceTypeVolume, Name: "prod-artifacts-data", State: "active",
		Properties: map[string]interface{}{
			"role": "artifacts-data", "preserve": true, "vm_id": "9100", "holder_vmid": "9100",
		},
	}} {
		if err := stateManager.AddResource(resource); err != nil {
			t.Fatal(err)
		}
	}

	if err := manager.ReconcileArtifactsState(context.Background(), vm, "prod-artifacts"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if !slices.Contains(cloud.ops, "move "+onHolder+" from 9100 scsi1") {
		t.Errorf("ops = %q", cloud.ops)
	}

	if vm.Properties["data_volume_id"] != onBastion {
		t.Errorf("the VM's record = %v", vm.Properties)
	}
}

// The recorded volume ID carries the holder's VMID, which Proxmox gives out
// again, so a holder that can't be found must never end in an attach.
func TestARecordedHolderThatCannotBeFoundStopsBootstrap(t *testing.T) {
	t.Parallel()

	holders := map[string]func(*heldCloud){
		// The ID is still there, on another VM.
		"gone": func(c *heldCloud) {
			c.holder = nil
			c.serials = map[string]string{"555": onHolder}
		},
		"another VM has its VMID": func(c *heldCloud) {
			c.holder = &cpi.Instance{ID: "9100", Name: "somebody", AvailabilityZone: "pve2"}
		},
		"without the serial": func(c *heldCloud) {
			c.serials = map[string]string{}
			c.keeps = []string{onHolder}
		},
	}

	type run struct {
		record string
		serial string
		// vm is the VM that wants the disk, when there is one already.
		vm    string
		start func(*bootstrap.Manager) error
	}

	runs := map[string]run{
		"a new bastion": {record: "prod-bastion-data", start: bootstrapBastion},
		"the bastion": {record: "prod-bastion-data", vm: "prod-bastion", start: func(m *bootstrap.Manager) error {
			return m.EnsureBastionDataVolume(context.Background())
		}},
		"the artifacts VM": {
			record: "prod-artifacts-data", serial: config.ArtifactsDataDiskSerial, vm: "prod-artifacts",
			start: func(m *bootstrap.Manager) error {
				_, err := m.AttachArtifactsDataVolume(context.Background(), "101", "prod-artifacts")

				return err
			},
		},
	}

	for holderName, setUp := range holders {
		for runName, tc := range runs {
			t.Run(holderName+", "+runName, func(t *testing.T) {
				t.Parallel()

				manager, cloud, storage, stateManager := newHeldBastion(t)
				setUp(cloud)
				storage.location = &cpi.VolumeLocation{Nodes: []string{"pve2"}, NewVMNode: "pve2", Usable: true}

				resources := []*state.Resource{}

				switch tc.vm {
				case "prod-bastion":
					cloud.instances["100"] = &cpi.Instance{ID: "100", Name: tc.vm, State: "active"}
					resources = append(resources, &state.Resource{
						ID: "100", Type: state.ResourceTypeInstance, Name: tc.vm, State: "active",
					})
				case "prod-artifacts":
					storage.serial = tc.serial
					cloud.instances["101"] = &cpi.Instance{ID: "101", Name: tc.vm, State: "active"}
					resources = append(resources, &state.Resource{
						ID: onHolder, Type: state.ResourceTypeVolume, Name: tc.record, State: "active",
						Properties: map[string]interface{}{
							"role": "artifacts-data", "preserve": true, "vm_id": "9100", "holder_vmid": "9100",
						},
					})
				}

				for _, resource := range resources {
					if err := stateManager.AddResource(resource); err != nil {
						t.Fatal(err)
					}
				}

				err := tc.start(manager)
				if err == nil {
					t.Fatal("bootstrap went on")
				}

				for _, want := range []string{"VM 9100", onHolder, "volume." + tc.record, "Nothing was changed"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %v, want it to say %q", err, want)
					}
				}

				if strings.Contains(err.Error(), "delet") {
					t.Errorf("error = %v", err)
				}

				if cloud.lastReq != nil || storage.called("CreateVolume") || storage.called("AttachVolume") ||
					len(cloud.ops) != 0 {
					t.Errorf("ops = %q, calls = %v", cloud.ops, storage.calls)
				}
			})
		}
	}
}

// The search for an unrecorded disk looks at the VM that is to have the disk,
// so it knows nothing of a holder. The holder has to be asked first.
func TestTheHolderComesBeforeTheSearchForAnUnrecordedDisk(t *testing.T) {
	t.Parallel()

	const leftover = "local-lvm-data:vm-100-disk-3"

	disks := map[string]struct {
		record string
		serial string
		ensure func(*bootstrap.Manager, *heldCloud, *state.Manager) error
	}{
		// The bastion is there already, so that the disk's own step is what
		// runs into the holder.
		"bastion": {"prod-bastion-data", config.BastionDataDiskSerial, func(
			m *bootstrap.Manager, c *heldCloud, s *state.Manager,
		) error {
			c.instances["100"] = &cpi.Instance{ID: "100", Name: "prod-bastion", State: "active"}

			if err := s.AddResource(&state.Resource{
				ID: "100", Type: state.ResourceTypeInstance, Name: "prod-bastion", State: "active",
			}); err != nil {
				return err
			}

			return m.EnsureBastionDataVolume(context.Background())
		}},
		"artifacts": {"prod-artifacts-data", config.ArtifactsDataDiskSerial, func(
			m *bootstrap.Manager, c *heldCloud, _ *state.Manager,
		) error {
			c.instances["101"] = &cpi.Instance{ID: "101", Name: "prod-artifacts", State: "stopped"}
			_, err := m.AttachArtifactsDataVolume(context.Background(), "101", "prod-artifacts")

			return err
		}},
	}

	for name, disk := range disks {
		for _, recorded := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, recorded %t", name, recorded), func(t *testing.T) {
				t.Parallel()

				manager, cloud, storage, stateManager := newHeldBastion(t)
				storage.serial = disk.serial
				storage.found = []string{leftover}
				storage.unread = errors.New("node pve3 (offline)")

				if err := stateManager.RemoveResource(state.ResourceTypeVolume, "prod-bastion-data"); err != nil {
					t.Fatal(err)
				}

				if recorded {
					err := stateManager.AddResource(&state.Resource{
						ID: onHolder, Type: state.ResourceTypeVolume, Name: disk.record, State: "active",
						Properties: map[string]interface{}{"preserve": true, "vm_id": "9100", "holder_vmid": "9100"},
					})
					if err != nil {
						t.Fatal(err)
					}
				}

				err := disk.ensure(manager, cloud, stateManager)
				moved := slices.Contains(cloud.ops, "move "+onHolder+" from 9100 scsi1")

				switch {
				case recorded && (err != nil || !moved):
					t.Errorf("err = %v, ops = %q", err, cloud.ops)
				case !recorded && (err == nil || !strings.Contains(err.Error(), "VM 9100") || moved):
					t.Errorf("err = %v, ops = %q", err, cloud.ops)
				}

				if storage.searched || storage.called("CreateVolume") {
					t.Errorf("searched = %v, calls = %v", storage.searched, storage.calls)
				}
			})
		}
	}
}
