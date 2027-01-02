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

// lentVolume is a disk on the same VM that belongs to VM 900, so a detach
// leaves the volume alone.
const lentVolume = "shared:vm-900-data"

// movedDisks is movedCluster with a data disk in the VM's config.
func movedDisks(name, tags string) *movedFakePVE {
	fake := movedCluster(name, tags)

	for _, node := range []string{"pve1", "pve2"} {
		fake.getResponses["/nodes/"+node+"/qemu/100/config"] = map[string]interface{}{
			"name": name, "tags": tags, "digest": "d1", "scsi1": movedVolume + ",serial=ocfpdata", "scsi2": lentVolume,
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
		"detach": func(ctx context.Context, m *StorageManager) error { return m.DetachVolume(ctx, lentVolume, "100") },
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
	if err != nil || disks.Node != "pve2" || len(disks.Disks) != 2 {
		t.Errorf("the disks are %+v, %v", disks, err)
	}

	if volume, ok, err := m.VolumeBySerial(expectBastion(), "100", "ocfpdata"); err != nil || !ok || volume != movedVolume {
		t.Errorf("the volume is %q, %v, %v", volume, ok, err)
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

// Both VMs of a handover can be away from the configured node, and each has a
// name of its own.
func TestReassignVolumeProvesEachOfTwoMovedVMs(t *testing.T) {
	t.Parallel()

	next := cpi.ExpectedGuest{Name: "lab-bastion-next", Bloc: "lab"}

	for name, c := range map[string]struct {
		ctx    context.Context //nolint:containedctx // a case of a table
		proved bool
	}{
		"both are expected":     {cpi.ExpectGuestByID(expectBastion(), "200", next), true},
		"only the first one":    {cpi.ExpectGuestByID(context.Background(), "100", cpi.ExpectedGuest{Name: "lab-bastion", Bloc: "lab"}), false},
		"the names are swapped": {cpi.ExpectGuestByID(cpi.ExpectGuest(context.Background(), next), "200", cpi.ExpectedGuest{Name: "lab-bastion", Bloc: "lab"}), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := movedDisks("lab-bastion", labMarks)
			fake.errs["/nodes/pve1/qemu/200/status/current"] = configMissing("pve1", 200)
			fake.getResponses["/nodes/pve2/qemu/200/status/current"] = map[string]interface{}{"status": "stopped"}
			fake.getResponses["/nodes/pve2/qemu/200/config"] = map[string]interface{}{"name": next.Name, "tags": labMarks, "scsi1": "shared:vm-200-disk-1"}

			err := movedStorage(fake).ReassignVolume(c.ctx, movedVolume, "100", "200", "scsi1")
			if c.proved && (err != nil || len(fake.writes) == 0) {
				t.Errorf("the error is %v with the writes %v, want a reassign", err, fake.writes)
			}

			if !c.proved && (!errors.Is(err, ErrGuestNotProved) || len(fake.writes) != 0) {
				t.Errorf("the error is %v with the writes %v, want ErrGuestNotProved and none", err, fake.writes)
			}
		})
	}
}

// A disk that nobody could look for isn't a disk that is missing.
func TestVolumeBySerialReturnsAReadError(t *testing.T) {
	t.Parallel()

	refused := errors.New("403 Permission check failed")

	for path, id := range map[string]string{onPVE1: "100", onPVE2Conf: "100", "": "not-a-vmid"} {
		fake := movedDisks("lab-bastion", labMarks)
		fake.errs[path] = refused

		if volume, ok, err := movedStorage(fake).VolumeBySerial(expectBastion(), id, "ocfpdata"); err == nil || ok || volume != "" {
			t.Errorf("without %q of %s: %q, %v, %v, want an error", path, id, volume, ok, err)
		}
	}

	if volume, ok, err := movedStorage(movedDisks("lab-bastion", labMarks)).VolumeBySerial(expectBastion(), "100", "other"); err != nil || ok {
		t.Errorf("a serial that no disk has gives %q, %v, %v", volume, ok, err)
	}
}

func TestListVolumesSaysWhenTheAnswerIsNoList(t *testing.T) {
	t.Parallel()

	const content = "/nodes/pve1/storage/shared/content"

	fake := movedDisks("lab-bastion", labMarks)
	fake.getResponses[content] = nil

	if all, err := movedStorage(fake).ListVolumes(context.Background(), map[string]string{"storage": "shared"}); err != nil || len(all) != 0 {
		t.Errorf("an empty storage gives %v, %v", all, err)
	}

	fake.getResponses[content] = "a proxy's page"

	if _, err := movedStorage(fake).ListVolumes(context.Background(), map[string]string{"storage": "shared"}); !errors.Is(err, ErrUnexpectedResponseType) {
		t.Errorf("another answer gives %v, want ErrUnexpectedResponseType", err)
	}
}
