package pve

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

const movedVolume = "shared:vm-100-data"

// movedDisks is movedCluster with a data disk in the VM's config.
func movedDisks(name, tags string) *movedFakePVE {
	fake := movedCluster(name, tags)

	for _, node := range []string{"pve1", "pve2"} {
		fake.getResponses["/nodes/"+node+"/qemu/100/config"] = map[string]interface{}{
			"name": name, "tags": tags, "digest": "d1", "scsi1": movedVolume + ",serial=ocfpdata",
		}
		fake.getResponses["/nodes/"+node+"/qemu/100/pending"] = []interface{}{}
		fake.getResponses["/nodes/"+node+"/qemu/100/snapshot"] = []interface{}{map[string]interface{}{"name": "before"}}
	}

	fake.getResponses["/storage/shared"] = map[string]interface{}{"type": "rbd"}

	return fake
}

func movedStorage(fake *movedFakePVE) *StorageManager {
	return &StorageManager{client: movedManager(fake).client}
}

// diskChanges are the calls that change a VM's disks, its snapshots, or its
// name, or that make something of it. node is where its disks were read.
func diskChanges(node string) map[string]func(context.Context, *StorageManager) error {
	return map[string]func(context.Context, *StorageManager) error{
		"attach": func(ctx context.Context, m *StorageManager) error {
			return m.AttachVolume(ctx, movedVolume, "100", "scsi1")
		},
		"detach": func(ctx context.Context, m *StorageManager) error { return m.DetachVolume(ctx, movedVolume, "100") },
		"create": func(ctx context.Context, m *StorageManager) error {
			_, err := m.CreateVolume(ctx, &cpi.VolumeRequest{Name: "data", SizeGB: 1, Type: "shared", InstanceID: "100"})

			return err
		},
		"discard": func(ctx context.Context, m *StorageManager) error {
			_, err := m.EnableDiskDiscard(ctx, node, "100", "scsi1", movedVolume, "d1")

			return err
		},
		"snapshot": func(ctx context.Context, m *StorageManager) error {
			_, err := m.CreateSnapshot(ctx, "100", "before")

			return err
		},
		"delete a snapshot": func(ctx context.Context, m *StorageManager) error { return m.DeleteSnapshot(ctx, "100:before") },
		"reassign": func(ctx context.Context, m *StorageManager) error {
			return m.ReassignVolume(ctx, movedVolume, "100", "100", "scsi1")
		},
		"rename": func(ctx context.Context, m *StorageManager) error { return m.vms().RenameInstance(ctx, "100", "x") },
		"archive": func(ctx context.Context, m *StorageManager) error {
			return m.vms().ArchiveInstance(ctx, "100", "shared")
		},
	}
}

func TestDiskChangesFollowAMovedVMThatIsProved(t *testing.T) {
	t.Parallel()

	for name, change := range diskChanges("pve2") {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := movedDisks("lab-bastion", labMarks)

			if err := change(expectBastion(), movedStorage(fake)); err != nil {
				t.Fatalf("the change of a moved VM: %v", err)
			}

			if len(fake.writes) == 0 || slices.ContainsFunc(fake.writes, func(w string) bool { return !strings.Contains(w, " /nodes/pve2/") }) {
				t.Errorf("the writes are %v, want them all on pve2", fake.writes)
			}
		})
	}
}

func TestDiskChangesLeaveAVMElsewhereThatIsNotProved(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		ctx        context.Context //nolint:containedctx // a case of a table
		name, tags string
	}{
		"nothing is expected":    {context.Background(), "lab-bastion", labMarks},
		"a VMID that was reused": {expectBastion(), "prod-db", "bosh-owner--x;deployment--prod"},
		"another bloc's bastion": {expectBastion(), "lab-bastion", "bloc--prod;managed-by--ocfp"},
	} {
		for verb, change := range diskChanges("pve2") {
			t.Run(name+"/"+verb, func(t *testing.T) {
				t.Parallel()

				fake := movedDisks(c.name, c.tags)

				if err := change(c.ctx, movedStorage(fake)); !errors.Is(err, ErrGuestNotProved) {
					t.Errorf("the error is %v, want ErrGuestNotProved", err)
				}

				if len(fake.writes) != 0 {
					t.Errorf("it changed something: %v", fake.writes)
				}
			})
		}
	}
}

// Nothing new is asked of a VM on the configured node.
func TestDiskChangesOnTheConfiguredNodeStayAsTheyWere(t *testing.T) {
	t.Parallel()

	for verb, change := range diskChanges("pve1") {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			fake := movedDisks("", "")
			delete(fake.errs, onPVE1)
			fake.getResponses[onPVE1] = map[string]interface{}{"status": "running"}

			if err := change(context.Background(), movedStorage(fake)); err != nil {
				t.Fatalf("the change: %v", err)
			}

			if len(fake.writes) == 0 || slices.ContainsFunc(fake.writes, func(w string) bool { return !strings.Contains(w, " /nodes/pve1/") }) {
				t.Errorf("the writes are %v, want them all on pve1", fake.writes)
			}

			if slices.ContainsFunc(fake.gets, func(p string) bool { return p == "/nodes" || strings.HasPrefix(p, "/nodes/pve2") }) {
				t.Errorf("it read another node: %v", fake.gets)
			}
		})
	}
}

func TestDiskReadsFindAMovedVM(t *testing.T) {
	t.Parallel()

	m := movedStorage(movedDisks("lab-bastion", labMarks))

	disks, err := m.VMDisks(expectBastion(), "100")
	if err != nil || disks.Node != "pve2" || len(disks.Disks) != 1 {
		t.Errorf("the disks are %+v, %v", disks, err)
	}

	if volume, ok := m.VolumeBySerial(expectBastion(), "100", "ocfpdata"); !ok || volume != movedVolume {
		t.Errorf("the volume is %q, %v", volume, ok)
	}

	if all, err := m.ListSnapshots(expectBastion(), "100", nil); err != nil || len(all) != 1 {
		t.Errorf("the snapshots are %v, %v", all, err)
	}

	if _, err := m.GetSnapshot(expectBastion(), "100:before"); err != nil {
		t.Errorf("the snapshot: %v", err)
	}

	_, err = movedStorage(movedDisks("prod-db", "bosh-owner--x")).VMDisks(expectBastion(), "100")
	if !errors.Is(err, ErrGuestNotProved) {
		t.Errorf("another VM than the expected one gives %v, want ErrGuestNotProved", err)
	}
}

// Proxmox VE can't reassign a disk to a VM on another node.
func TestReassignVolumeNeedsBothVMsOnOneNode(t *testing.T) {
	t.Parallel()

	fake := movedDisks("lab-bastion", labMarks)
	fake.getResponses["/nodes/pve1/qemu/200/status/current"] = map[string]interface{}{"status": "stopped"}

	err := movedStorage(fake).ReassignVolume(expectBastion(), movedVolume, "100", "200", "scsi1")
	if !errors.Is(err, ErrVMsOnTwoNodes) || len(fake.writes) != 0 {
		t.Errorf("the error is %v with the writes %v, want ErrVMsOnTwoNodes and none", err, fake.writes)
	}
}
