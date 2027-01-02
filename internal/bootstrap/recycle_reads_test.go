package bootstrap_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/recycle"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

var (
	errRecycleRead = errors.New("the read timed out")
	errNotProved   = errors.New("the VM isn't the one that the caller expects")
)

// recycleVM is one VM of the fake cluster. disk says that it has the data
// disk, and bare says that the disk has no serial there.
type recycleVM struct {
	name, node string
	running    bool
	disk, bare bool

	// lock is what Proxmox VE has the VM locked for.
	lock string
}

// recyclePVE is a cluster whose configured node is pve1. Like the Proxmox VE
// provider, it does nothing with a VM on another node unless the caller says
// which VM it expects under that ID.
type recyclePVE struct {
	cpi.ComputeManager

	vms     map[string]*recycleVM
	fails   map[string]error
	changes []string

	// honorCancel makes each read fail when its context is over.
	honorCancel bool

	// offline are the nodes that nobody could list.
	offline []string

	// onChange runs after each change.
	onChange func()
}

func (f *recyclePVE) vm(ctx context.Context, id string) (*recycleVM, error) {
	if f.honorCancel && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	vm := f.vms[id]
	if vm == nil {
		return nil, errors.New("no VM " + id)
	}

	if want, _ := cpi.GuestExpectedByID(ctx, id); vm.node != "pve1" && want != (cpi.ExpectedGuest{Name: vm.name, Bloc: "lab"}) {
		return nil, errNotProved
	}

	return vm, nil
}

func (f *recyclePVE) change(ctx context.Context, what, id string, do func(*recycleVM)) error {
	vm, err := f.vm(ctx, id)
	if err != nil {
		return err
	}

	f.changes = append(f.changes, what+" "+id)
	do(vm)

	if f.onChange != nil {
		f.onChange()
	}

	return nil
}

// ListInstances leaves out what it can't read, and only
// ListEveryInstanceAndOffline says so.
func (f *recyclePVE) ListInstances(context.Context, map[string]string) ([]*cpi.Instance, error) {
	all := make([]*cpi.Instance, 0, len(f.vms))

	if f.fails["guests"] == nil {
		for id, vm := range f.vms {
			all = append(all, &cpi.Instance{ID: id, Name: vm.name, AvailabilityZone: vm.node})
		}
	}

	return all, nil
}

func (f *recyclePVE) ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error) {
	if err := f.fails["guests"]; err != nil {
		return nil, nil, err
	}

	all, err := f.ListInstances(ctx, filters)

	return all, f.offline, err
}

func (f *recyclePVE) GetInstance(ctx context.Context, id string) (*cpi.Instance, error) {
	vm, err := f.vm(ctx, id)
	if err != nil {
		return nil, err
	}

	if err := f.fails["node of "+id]; err != nil {
		return nil, err
	}

	return &cpi.Instance{
		ID: id, Name: vm.name, AvailabilityZone: vm.node,
		State: map[bool]cpi.ResourceState{true: cpi.ResourceStateActive, false: cpi.ResourceStateStopped}[vm.running],
	}, nil
}

func (f *recyclePVE) StartInstance(ctx context.Context, id string) error {
	return f.change(ctx, "start", id, func(vm *recycleVM) { vm.running = true })
}

func (f *recyclePVE) StopInstance(ctx context.Context, id string) error {
	return f.change(ctx, "stop", id, func(vm *recycleVM) { vm.running = false })
}

func (f *recyclePVE) DeleteInstance(ctx context.Context, id string) error {
	return f.change(ctx, "delete", id, func(*recycleVM) { delete(f.vms, id) })
}

func (f *recyclePVE) RenameInstance(ctx context.Context, id, name string) error {
	return f.change(ctx, "rename", id, func(vm *recycleVM) { vm.name = name })
}

// ArchiveInstance keeps the VM locked until the archive is done. One that
// broke off leaves the VM locked, because the backup itself goes on.
func (f *recyclePVE) ArchiveInstance(ctx context.Context, id, _ string) error {
	err := f.change(ctx, "archive", id, func(vm *recycleVM) { vm.lock = "backup" })
	if err != nil {
		return err
	}

	if err := f.fails["the end of the archive"]; err != nil {
		return err
	}

	f.vms[id].lock = ""

	return nil
}

func (f *recyclePVE) InstanceLock(ctx context.Context, id string) (string, error) {
	vm, err := f.vm(ctx, id)
	if err != nil {
		return "", err
	}

	return vm.lock, f.fails["lock of "+id]
}

// recycleDisks is the storage of a recyclePVE.
type recycleDisks struct {
	cpi.StorageManager

	pve *recyclePVE
}

func (f *recycleDisks) ListVolumes(context.Context, map[string]string) ([]*cpi.Volume, error) {
	return nil, f.pve.fails["volumes"]
}

func (f *recycleDisks) VolumeBySerial(ctx context.Context, id, _ string) (string, bool, error) {
	vm, err := f.pve.vm(ctx, id)
	if err == nil {
		err = f.pve.fails["disks of "+id]
	}

	if err != nil || !vm.disk || vm.bare {
		return "", false, err
	}

	return "shared:vm-" + id + "-data", true, nil
}

func (f *recycleDisks) VolumeInSlot(ctx context.Context, id, slot string) (string, bool, error) {
	vm, err := f.pve.vm(ctx, id)
	if err == nil {
		err = f.pve.fails["slot of "+id]
	}

	if err != nil || !vm.disk || slot != "scsi1" {
		return "", false, err
	}

	return "shared:vm-" + id + "-data", true, nil
}

func (f *recycleDisks) ReassignVolume(ctx context.Context, _, from, to, _ string) error {
	source, err := f.pve.vm(ctx, from)
	if err != nil {
		return err
	}

	target, err := f.pve.vm(ctx, to)
	if err != nil {
		return err
	}

	if source.node != target.node {
		return pve.ErrVMsOnTwoNodes
	}

	if err := f.pve.fails["reassign"]; err != nil {
		return err
	}

	err = f.pve.change(ctx, "reassign", from, func(*recycleVM) {
		lost := f.pve.fails["the disk after the reassign"] != nil
		source.disk, target.disk = false, !lost
		target.bare = f.pve.fails["the end of the reassign"] != nil
	})

	return errors.Join(err, f.pve.fails["the end of the reassign"])
}

func (f *recycleDisks) DetachVolume(ctx context.Context, _, id string) error {
	return f.pve.change(ctx, "detach", id, func(vm *recycleVM) { vm.disk = false })
}

func (f *recycleDisks) AttachVolume(ctx context.Context, _, id, _ string) error {
	if err := f.pve.fails["attach"]; err != nil {
		return err
	}

	return f.pve.change(ctx, "attach", id, func(vm *recycleVM) { vm.disk, vm.bare = true, false })
}

// recycleOf is the recycle of bloc lab on a cluster of vms, which was
// interrupted in phase unless that is empty.
func recycleOf(t *testing.T, vms map[string]*recycleVM, phase recycle.Phase) (*recyclePVE, *bootstrap.BastionRecycleCluster) {
	t.Helper()

	fake := &recyclePVE{vms: vms, fails: map[string]error{}}
	manager := recycleManagerOf(t, fake, fake)
	cluster := bootstrap.NewBastionRecycleCluster(manager, "").WithSafetyCopyTaken(true)

	if phase != "" {
		if err := cluster.SaveJournal(context.Background(), &recycle.Journal{Phase: phase}); err != nil {
			t.Fatal(err)
		}
	}

	return fake, cluster
}

// recycleManagerOf is the manager of bloc lab on the cluster fake, whose VMs
// it manages with compute.
func recycleManagerOf(t *testing.T, fake *recyclePVE, compute cpi.ComputeManager) *bootstrap.Manager {
	t.Helper()

	states, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = states.Load("lab"); err != nil {
		t.Fatal(err)
	}

	return bootstrap.NewManager(
		&config.Config{Name: "lab", Provider: "pve"}, &fakeProvWithStorage{c: compute, s: &recycleDisks{pve: fake}}, states,
		&bootstrap.Options{BlocName: "lab", Provider: "pve", Region: "pve1"})
}

// bothVMs are the bastion on node original and its replacement on node
// replacement. The data disk is on the replacement when moved is true.
func bothVMs(original, replacement string, moved bool) map[string]*recycleVM {
	return map[string]*recycleVM{
		"100": {name: "lab-bastion", node: original, disk: !moved},
		"200": {name: "lab-bastion-next", node: replacement, disk: moved},
	}
}

func TestRecycleStopsBeforeAChangeWhenAReadFails(t *testing.T) {
	t.Parallel()

	for what, says := range map[string]string{
		"guests":       "the guest lab-bastion",
		"volumes":      "the volumes",
		"disks of 100": "the disks of VM 100",
		"disks of 200": "the disks of VM 200",
		"node of 100":  "the node of VM 100",
		"node of 200":  "the node of VM 200",
		"lock of 100":  "the lock of VM 100",
		"lock of 200":  "the lock of VM 200",
	} {
		for _, phase := range []recycle.Phase{"", recycle.PhaseQuiesced, recycle.PhaseHandedOver, recycle.PhaseRetired} {
			t.Run(what+"/"+string(phase), func(t *testing.T) {
				t.Parallel()

				fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), phase)
				fake.fails[what] = errRecycleRead

				err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
				if !errors.Is(err, errRecycleRead) || !strings.Contains(err.Error(), says) {
					t.Errorf("the error is %v, want one that names %q", err, says)
				}

				if len(fake.changes) != 0 {
					t.Errorf("it changed something: %v", fake.changes)
				}

				if journal, err := cluster.LoadJournal(context.Background()); err != nil || (journal != nil) != (phase != "") || journal != nil && journal.Phase != phase {
					t.Errorf("the journal is %+v, %v, want the phase %q", journal, err, phase)
				}
			})
		}
	}
}

// A replacement that can't be seen isn't one that is missing.
func TestRecyclePhasesStopWhenTheGuestsCannotBeListed(t *testing.T) {
	t.Parallel()

	for name, phase := range map[string]func(*bootstrap.BastionRecycleCluster, context.Context) error{
		"stop the original":      (*bootstrap.BastionRecycleCluster).StopOriginal,
		"start the original":     (*bootstrap.BastionRecycleCluster).StartOriginal,
		"build":                  (*bootstrap.BastionRecycleCluster).BuildReplacement,
		"delete the replacement": (*bootstrap.BastionRecycleCluster).DeleteReplacement,
		"hand the disk over":     (*bootstrap.BastionRecycleCluster).HandOverDisk,
		"return the disk":        (*bootstrap.BastionRecycleCluster).ReturnDisk,
		"retire":                 (*bootstrap.BastionRecycleCluster).RetireOriginal,
		"adopt":                  (*bootstrap.BastionRecycleCluster).AdoptReplacement,
		"verify":                 (*bootstrap.BastionRecycleCluster).Verify,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), "")
			fake.fails["guests"] = errRecycleRead

			if err := phase(cluster, context.Background()); !errors.Is(err, errRecycleRead) || len(fake.changes) != 0 {
				t.Errorf("the error is %v with the changes %v, want the failed read and none", err, fake.changes)
			}
		})
	}
}

func TestRecycleResumesWithVMsOnAnotherNode(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		vms   map[string]*recycleVM
		phase recycle.Phase
		want  []string
	}{
		"the original, after the handover": {
			bothVMs("pve2", "pve1", true), recycle.PhaseHandedOver, []string{"delete 100", "rename 200", "start 200"},
		},
		"the replacement, after the handover": {
			bothVMs("pve1", "pve2", true), recycle.PhaseRetired, []string{"delete 100", "rename 200", "start 200"},
		},
		"both, before the handover": {
			bothVMs("pve2", "pve2", false), recycle.PhaseQuiesced,
			[]string{"stop 100", "archive 100", "reassign 100", "delete 100", "rename 200", "start 200"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, cluster := recycleOf(t, c.vms, c.phase)

			if err := recycle.New(cluster, recycle.Options{Archive: true}).Run(context.Background()); err != nil {
				t.Errorf("the recycle: %v", err)
			}

			if !slices.Equal(fake.changes, c.want) {
				t.Errorf("the changes are %v, want %v", fake.changes, c.want)
			}

			if vm := fake.vms["200"]; vm == nil || vm.name != "lab-bastion" || !vm.disk || !vm.running {
				t.Errorf("the new bastion is %+v", vm)
			}
		})
	}
}

func TestRecycleAbortsWithVMsOnAnotherNode(t *testing.T) {
	t.Parallel()

	fake, cluster := recycleOf(t, bothVMs("pve2", "pve2", true), recycle.PhaseHandedOver)

	if err := recycle.New(cluster, recycle.Options{}).Abort(context.Background()); err != nil {
		t.Errorf("the abort: %v", err)
	}

	if want := []string{"reassign 200", "delete 200", "start 100"}; !slices.Equal(fake.changes, want) || !fake.vms["100"].disk {
		t.Errorf("the changes are %v, want %v and the disk back", fake.changes, want)
	}
}

// A handover that worked isn't finished until the disk's new name is known,
// and the next run finds it on the replacement.
func TestHandOverSaysWhenTheNewNameOfTheDiskIsUnknown(t *testing.T) {
	t.Parallel()

	fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), "")
	fake.onChange = func() { fake.fails["volumes"] = errRecycleRead }

	if err := cluster.HandOverDisk(context.Background()); !errors.Is(err, errRecycleRead) || !strings.Contains(err.Error(), "run this again") {
		t.Errorf("the error is %v, want the failed read", err)
	}

	delete(fake.fails, "volumes")

	if err := cluster.HandOverDisk(context.Background()); err != nil || !slices.Equal(fake.changes, []string{"reassign 100"}) {
		t.Errorf("the second run gives %v with the changes %v", err, fake.changes)
	}
}

// Proxmox VE can't hand a disk to a VM on another node, so the recycle says
// so while the bastion still runs.
func TestRecycleStopsWhenTheDiskCannotBeHandedOver(t *testing.T) {
	t.Parallel()

	alone := bothVMs("pve2", "", false)
	delete(alone, "200")

	for name, c := range map[string]struct {
		vms   map[string]*recycleVM
		phase recycle.Phase
		says  string
	}{
		"a fresh run":                 {alone, "", "set region to pve2"},
		"a resume with a replacement": {bothVMs("pve2", "pve1", false), recycle.PhaseHandedOver, "VM 200 on node pve1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, cluster := recycleOf(t, c.vms, c.phase)

			err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
			if !errors.Is(err, bootstrap.ErrRecycleOtherNode) || !strings.Contains(err.Error(), c.says) || len(fake.changes) != 0 {
				t.Errorf("the error is %v with the changes %v, want ErrRecycleOtherNode and none", err, fake.changes)
			}
		})
	}
}

// The bastion can move after the recycle has looked. A detach isn't the way
// out then, because the disk couldn't follow.
func TestHandOverNeverDetachesForAVMOnAnotherNode(t *testing.T) {
	t.Parallel()

	fake, cluster := recycleOf(t, bothVMs("pve2", "pve1", false), "")

	if err := cluster.HandOverDisk(context.Background()); !errors.Is(err, pve.ErrVMsOnTwoNodes) || len(fake.changes) != 0 {
		t.Errorf("the error is %v with the changes %v, want ErrVMsOnTwoNodes and none", err, fake.changes)
	}
}
