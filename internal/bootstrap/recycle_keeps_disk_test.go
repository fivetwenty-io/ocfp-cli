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
	"github.com/fivetwenty-io/ocfp-cli/internal/recycle"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// onlyOriginal is a bloc whose recycle hasn't built a replacement.
func onlyOriginal(disk bool) map[string]*recycleVM {
	return map[string]*recycleVM{"100": {name: "lab-bastion", node: "pve1", running: true, disk: disk}}
}

func TestAFailedReassignEndsTheRunAndSaysWhereTheDiskIs(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		fails   string
		after   string
		changes []string
		says    string
	}{
		"it was refused":                  {"reassign", "", nil, "on VM 100 (lab-bastion) now"},
		"it broke off after the move":     {"the end of the reassign", "", []string{"reassign 100"}, "on VM 200 (lab-bastion-next) now"},
		"and the disks can't be read now": {"the end of the reassign", "disks of 200", []string{"reassign 100"}, "isn't known"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), recycle.PhaseHandedOver)
			broke := errors.New("the reassign broke off")
			fake.fails[c.fails] = broke
			fake.onChange = func() {
				if c.after != "" {
					fake.fails[c.after] = errRecycleRead
				}
			}

			err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
			if !errors.Is(err, broke) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("the error is %v, want the failed reassign and %q", err, c.says)
			}

			if !slices.Equal(fake.changes, c.changes) {
				t.Errorf("the changes are %v, want %v", fake.changes, c.changes)
			}
		})
	}
}

// The read that tells where the disk is has to work when the handover failed
// because the run was canceled.
func TestACanceledReassignStillSaysWhereTheDiskIs(t *testing.T) {
	t.Parallel()

	fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), "")
	ctx, cancel := context.WithCancel(context.Background())
	fake.honorCancel = true
	fake.fails["the end of the reassign"] = context.Canceled
	fake.onChange = cancel

	err := cluster.HandOverDisk(ctx)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "on VM 200 (lab-bastion-next) now") {
		t.Errorf("the error is %v, want the canceled reassign and the VM", err)
	}
}

// The disk can be on the new VM without its serial, which the guest finds it
// by. A run that goes on, and one that goes back, both put the serial back.
func TestARunAfterAnUnfinishedReassignFindsTheDisk(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		run  func(*recycle.Engine, context.Context) error
		want []string
		id   string
	}{
		"it goes on": {
			(*recycle.Engine).Run, []string{"attach 200", "delete 100", "rename 200", "start 200"}, "200",
		},
		"it goes back": {
			(*recycle.Engine).Abort, []string{"reassign 200", "delete 200", "start 100"}, "100",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			vms := bothVMs("pve1", "pve1", true)
			vms["200"].bare = true
			fake, cluster := recycleOf(t, vms, recycle.PhaseHandedOver)

			if err := c.run(recycle.New(cluster, recycle.Options{}), context.Background()); err != nil {
				t.Errorf("the run: %v", err)
			}

			if !slices.Equal(fake.changes, c.want) {
				t.Errorf("the changes are %v, want %v", fake.changes, c.want)
			}

			if vm := fake.vms[c.id]; vm == nil || !vm.disk || vm.bare || !vm.running {
				t.Errorf("the bastion is %+v, want it running with the disk and its serial", vm)
			}
		})
	}
}

func TestTheSerialThatCannotBePutBackStopsTheRun(t *testing.T) {
	t.Parallel()

	vms := bothVMs("pve1", "pve1", true)
	vms["200"].bare = true
	fake, cluster := recycleOf(t, vms, recycle.PhaseHandedOver)
	fake.fails["attach"] = errRecycleRead

	err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
	if !errors.Is(err, errRecycleRead) || !strings.Contains(err.Error(), "VM 200 (lab-bastion-next) has the data disk") || len(fake.changes) != 0 {
		t.Errorf("the error is %v with the changes %v, want the failed attach and none", err, fake.changes)
	}
}

func TestADiskInTheSlotOfBothVMsIsNotGuessed(t *testing.T) {
	t.Parallel()

	vms := bothVMs("pve1", "pve1", true)
	vms["200"].bare = true
	vms["100"].disk, vms["100"].bare = true, true

	fake, cluster := recycleOf(t, vms, recycle.PhaseHandedOver)

	err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
	if !errors.Is(err, bootstrap.ErrRecycleDiskUnknown) || len(fake.changes) != 0 {
		t.Errorf("the error is %v with the changes %v, want ErrRecycleDiskUnknown and none", err, fake.changes)
	}
}

func TestASlotThatCannotBeReadStopsTheHandover(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"100", "200"} {
		fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), recycle.PhaseHandedOver)
		fake.vms["100"].disk = false
		fake.fails["slot of "+id] = errRecycleRead

		err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
		if !errors.Is(err, errRecycleRead) || !strings.Contains(err.Error(), "VM "+id) || len(fake.changes) != 0 {
			t.Errorf("the error is %v with the changes %v, want the failed read of VM %s and none", err, fake.changes, id)
		}
	}
}

func TestAReassignThatLosesTheDiskIsAnError(t *testing.T) {
	t.Parallel()

	fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), recycle.PhaseHandedOver)
	fake.fails["the disk after the reassign"] = errRecycleRead

	err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
	if !errors.Is(err, bootstrap.ErrRecycleDiskUnknown) || !strings.Contains(err.Error(), "Neither VM 200 (lab-bastion-next) nor VM 100 (lab-bastion)") {
		t.Errorf("the error is %v, want ErrRecycleDiskUnknown with both VMs", err)
	}

	if want := []string{"reassign 100"}; !slices.Equal(fake.changes, want) {
		t.Errorf("the changes are %v, want %v", fake.changes, want)
	}
}

func TestAbortFinishesWhenTheOriginalStillHasTheDisk(t *testing.T) {
	t.Parallel()

	fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), recycle.PhaseHandedOver)

	if err := recycle.New(cluster, recycle.Options{}).Abort(context.Background()); err != nil {
		t.Errorf("the abort: %v", err)
	}

	if want := []string{"delete 200", "start 100"}; !slices.Equal(fake.changes, want) || !fake.vms["100"].disk {
		t.Errorf("the changes are %v, want %v and the disk on VM 100", fake.changes, want)
	}

	if journal, err := cluster.LoadJournal(context.Background()); err != nil || journal != nil {
		t.Errorf("the journal is %+v, %v, want none", journal, err)
	}
}

// Each delete takes the VM's disks with it, so each reads where the data disk
// is, whatever the phases before it did.
func TestADeleteNeedsTheDiskOnTheOtherVM(t *testing.T) {
	t.Parallel()

	type deletion struct {
		doomed, other string
		run           func(*bootstrap.BastionRecycleCluster, context.Context) error
	}

	retire := deletion{"100", "200", (*bootstrap.BastionRecycleCluster).RetireOriginal}
	undo := deletion{"200", "100", (*bootstrap.BastionRecycleCluster).DeleteReplacement}

	for name, c := range map[string]struct {
		spoil func(f *recyclePVE, d deletion)
		want  error
	}{
		"the disk is on the other one": {func(*recyclePVE, deletion) {}, nil},
		"the VM has the disk": {func(f *recyclePVE, d deletion) {
			f.vms[d.doomed].disk, f.vms[d.other].disk = true, false
		}, bootstrap.ErrRecycleDeleteRefused},
		"both have one":                       {func(f *recyclePVE, d deletion) { f.vms[d.doomed].disk = true }, bootstrap.ErrRecycleDeleteRefused},
		"neither has it":                      {func(f *recyclePVE, d deletion) { f.vms[d.other].disk = false }, bootstrap.ErrRecycleDeleteRefused},
		"the other one has it bare":           {func(f *recyclePVE, d deletion) { f.vms[d.other].bare = true }, bootstrap.ErrRecycleDeleteRefused},
		"the other one is gone":               {func(f *recyclePVE, d deletion) { delete(f.vms, d.other) }, bootstrap.ErrRecycleDeleteRefused},
		"the other one's node is offline":     {func(f *recyclePVE, d deletion) { delete(f.vms, d.other); f.offline = []string{"pve3"} }, bootstrap.ErrRecycleNodeOffline},
		"its own disks can't be read":         {func(f *recyclePVE, d deletion) { f.fails["disks of "+d.doomed] = errRecycleRead }, errRecycleRead},
		"the other one's disks can't be read": {func(f *recyclePVE, d deletion) { f.fails["disks of "+d.other] = errRecycleRead }, errRecycleRead},
	} {
		for verb, d := range map[string]deletion{"retire": retire, "delete the replacement": undo} {
			t.Run(verb+"/"+name, func(t *testing.T) {
				t.Parallel()

				fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", d.other == "200"), "")
				c.spoil(fake, d)

				err := d.run(cluster, context.Background())
				if c.want == nil {
					if err != nil || !slices.Equal(fake.changes, []string{"delete " + d.doomed}) {
						t.Errorf("the error is %v with the changes %v, want a delete of VM %s", err, fake.changes, d.doomed)
					}

					return
				}

				if !errors.Is(err, c.want) || len(fake.changes) != 0 {
					t.Errorf("the error is %v with the changes %v, want %v and none", err, fake.changes, c.want)
				}
			})
		}
	}
}

// A run that can't see the disk on either VM stops before it stops a VM.
func TestRecycleStopsWhenNeitherVMHasTheDisk(t *testing.T) {
	t.Parallel()

	gone := func(vms map[string]*recycleVM) map[string]*recycleVM {
		for _, vm := range vms {
			vm.disk = false
		}

		return vms
	}

	for name, c := range map[string]struct {
		vms   map[string]*recycleVM
		phase recycle.Phase
		want  error
	}{
		"a fresh run":               {onlyOriginal(false), "", recycle.ErrDiskOnNeitherVM},
		"without a journal":         {gone(bothVMs("pve1", "pve1", false)), "", recycle.ErrDiskOnNeitherVM},
		"in the quiesce":            {gone(bothVMs("pve1", "pve1", false)), recycle.PhaseQuiesced, recycle.ErrDiskOnNeitherVM},
		"in the handover":           {gone(bothVMs("pve1", "pve1", false)), recycle.PhaseHandedOver, bootstrap.ErrRecycleDiskUnknown},
		"in the retire":             {gone(bothVMs("pve1", "pve1", false)), recycle.PhaseRetired, recycle.ErrDiskOnNeitherVM},
		"after the original's gone": {map[string]*recycleVM{"200": {name: "lab-bastion-next", node: "pve1"}}, recycle.PhaseAdopted, recycle.ErrDiskOnNeitherVM},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, cluster := recycleOf(t, c.vms, c.phase)

			err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
			if !errors.Is(err, c.want) || len(fake.changes) != 0 {
				t.Errorf("the error is %v with the changes %v, want %v and none", err, fake.changes, c.want)
			}
		})
	}
}

// A VM on a node that is down looks missing, and a second replacement would be
// built for it.
func TestRecycleStopsWhenAMissingVMCanBeOnAnOfflineNode(t *testing.T) {
	t.Parallel()

	fake, cluster := recycleOf(t, onlyOriginal(true), "")
	fake.offline = []string{"pve3"}

	err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
	if !errors.Is(err, bootstrap.ErrRecycleNodeOffline) || !strings.Contains(err.Error(), "lab-bastion-next") || !strings.Contains(err.Error(), "pve3") || len(fake.changes) != 0 {
		t.Errorf("the error is %v with the changes %v, want one that names the VM and node pve3, and none", err, fake.changes)
	}

	if err := cluster.BuildReplacement(context.Background()); !errors.Is(err, bootstrap.ErrRecycleNodeOffline) || len(fake.changes) != 0 {
		t.Errorf("the build gives %v with the changes %v, want ErrRecycleNodeOffline and none", err, fake.changes)
	}
}

func TestAnOfflineNodeDoesNotStopARunThatSeesBothVMs(t *testing.T) {
	t.Parallel()

	fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), recycle.PhaseHandedOver)
	fake.offline = []string{"pve3"}

	if err := cluster.HandOverDisk(context.Background()); err != nil || !slices.Equal(fake.changes, []string{"reassign 100"}) {
		t.Errorf("the handover gives %v with the changes %v", err, fake.changes)
	}
}

// reattachOnly is the storage of a provider that can't reassign a disk.
type reattachOnly struct {
	cpi.StorageManager

	pve *recyclePVE

	// silent leaves out which VM has the disk.
	silent bool
}

func (f *reattachOnly) ListVolumes(context.Context, map[string]string) ([]*cpi.Volume, error) {
	disk := &cpi.Volume{ID: "lab-bastion-data", Name: "lab-bastion-data"}

	for id, vm := range f.pve.vms {
		if vm.disk && !f.silent {
			disk.AttachedTo = id
		}
	}

	return []*cpi.Volume{disk}, nil
}

func (f *reattachOnly) DetachVolume(ctx context.Context, volume, id string) error {
	return f.pve.change(ctx, "detach "+volume, id, func(vm *recycleVM) { vm.disk = false })
}

func (f *reattachOnly) AttachVolume(ctx context.Context, volume, id, _ string) error {
	return f.pve.change(ctx, "attach "+volume, id, func(vm *recycleVM) { vm.disk = true })
}

// reattachOf is the recycle of bloc lab on a provider that can't reassign a
// disk.
func reattachOf(t *testing.T, provider string, vms map[string]*recycleVM) (*recyclePVE, *bootstrap.BastionRecycleCluster) {
	t.Helper()

	states, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = states.Load("lab"); err != nil {
		t.Fatal(err)
	}

	// The bootstrap records the disk that it makes.
	if err = states.AddResource(&state.Resource{ID: "lab-bastion-data", Type: state.ResourceTypeVolume, Name: "lab-bastion-data", Provider: provider}); err != nil {
		t.Fatal(err)
	}

	fake := &recyclePVE{vms: vms, fails: map[string]error{}}

	return fake, bootstrap.NewBastionRecycleCluster(bootstrap.NewManager(
		&config.Config{Name: "lab", Provider: provider},
		&fakeProvWithStorage{c: fake, s: &reattachOnly{pve: fake, silent: provider == "stackit"}}, states,
		&bootstrap.Options{BlocName: "lab", Provider: provider}), "").WithSafetyCopyTaken(true)
}

func TestAProviderWithoutAReassignDetachesAndAttaches(t *testing.T) {
	t.Parallel()

	fake, cluster := reattachOf(t, "azure", bothVMs("pve1", "pve1", false))

	if err := cluster.HandOverDisk(context.Background()); err != nil {
		t.Errorf("the handover: %v", err)
	}

	if want := []string{"detach lab-bastion-data 100", "attach lab-bastion-data 200"}; !slices.Equal(fake.changes, want) {
		t.Errorf("the changes are %v, want %v", fake.changes, want)
	}
}

// STACKIT doesn't tell which VM has a disk, so nothing there can show that a
// delete leaves the data disk alone.
func TestRecycleStopsWhereTheProviderDoesNotTellWhoHasADisk(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		vms  map[string]*recycleVM
		says string
	}{
		"a fresh run":        {onlyOriginal(true), "on stackit"},
		"with a replacement": {bothVMs("pve1", "pve1", true), "VM 200 (lab-bastion-next) was left in place"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, cluster := reattachOf(t, "stackit", c.vms)

			err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
			if !errors.Is(err, bootstrap.ErrRecycleOwnerUntold) || !strings.Contains(err.Error(), c.says) || len(fake.changes) != 0 {
				t.Errorf("the error is %v with the changes %v, want ErrRecycleOwnerUntold with %q and none", err, fake.changes, c.says)
			}
		})
	}
}

func TestAbortNamesTheReplacementThatItLeaves(t *testing.T) {
	t.Parallel()

	for phase, want := range map[recycle.Phase][]string{
		recycle.PhaseBuilt:      {"start 100"},
		recycle.PhaseHandedOver: {"detach lab-bastion-data 200", "attach lab-bastion-data 100", "start 100"},
	} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()

			fake, cluster := reattachOf(t, "stackit", bothVMs("pve1", "pve1", phase == recycle.PhaseHandedOver))

			var said strings.Builder

			cluster.WithOutput(&said)

			if err := cluster.SaveJournal(context.Background(), &recycle.Journal{Phase: phase}); err != nil {
				t.Fatal(err)
			}

			if err := recycle.New(cluster, recycle.Options{}).Abort(context.Background()); err != nil {
				t.Errorf("the abort: %v", err)
			}

			if !slices.Equal(fake.changes, want) {
				t.Errorf("the changes are %v, want %v", fake.changes, want)
			}

			if !strings.Contains(said.String(), "Leaving VM 200 (lab-bastion-next) in place") {
				t.Errorf("it said %q, want the VM that it leaves", said.String())
			}
		})
	}
}
