package bootstrap_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/recycle"
)

func TestRecycleStopsBeforeAChangeWhenAVMIsLocked(t *testing.T) {
	t.Parallel()

	for id, says := range map[string]string{
		"100": `VM 100 (lab-bastion) has the lock "backup"`,
		"200": `VM 200 (lab-bastion-next) has the lock "backup"`,
	} {
		for _, phase := range []recycle.Phase{"", recycle.PhaseQuiesced, recycle.PhaseSecured, recycle.PhaseHandedOver, recycle.PhaseRetired} {
			t.Run(id+"/"+string(phase), func(t *testing.T) {
				t.Parallel()

				fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", phase == recycle.PhaseRetired), phase)
				fake.vms[id].lock = "backup"

				err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
				if !errors.Is(err, bootstrap.ErrRecycleVMLocked) || !strings.Contains(err.Error(), says) || len(fake.changes) != 0 {
					t.Errorf("the error is %v with the changes %v, want ErrRecycleVMLocked with %q and none", err, fake.changes, says)
				}
			})
		}
	}
}

// A lock can come after the run has looked, so each step that stops or deletes
// a VM, or moves the disk, looks again.
func TestEachStepOfTheRecycleRefusesALockedVM(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		run   func(*bootstrap.BastionRecycleCluster, context.Context) error
		moved bool
		locks []string
	}{
		"stop the original":      {(*bootstrap.BastionRecycleCluster).StopOriginal, false, []string{"100", "200"}},
		"start the original":     {(*bootstrap.BastionRecycleCluster).StartOriginal, false, []string{"100"}},
		"hand the disk over":     {(*bootstrap.BastionRecycleCluster).HandOverDisk, false, []string{"100", "200"}},
		"return the disk":        {(*bootstrap.BastionRecycleCluster).ReturnDisk, true, []string{"100", "200"}},
		"retire":                 {(*bootstrap.BastionRecycleCluster).RetireOriginal, true, []string{"100", "200"}},
		"delete the replacement": {(*bootstrap.BastionRecycleCluster).DeleteReplacement, false, []string{"100", "200"}},
	} {
		for _, id := range c.locks {
			t.Run(name+"/"+id, func(t *testing.T) {
				t.Parallel()

				fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", c.moved), "")
				fake.vms[id].lock = "migrate"

				err := c.run(cluster, context.Background())
				if !errors.Is(err, bootstrap.ErrRecycleVMLocked) || !strings.Contains(err.Error(), "VM "+id) || len(fake.changes) != 0 {
					t.Fatalf("the error is %v with the changes %v, want ErrRecycleVMLocked for VM %s and none", err, fake.changes, id)
				}

				fake.vms[id].lock = ""
				fake.fails["lock of "+id] = errRecycleRead

				if err := c.run(cluster, context.Background()); !errors.Is(err, errRecycleRead) || len(fake.changes) != 0 {
					t.Errorf("with an unread lock the error is %v with the changes %v, want the failed read and none", err, fake.changes)
				}
			})
		}
	}
}

// The recycle's own archive locks the bastion while it runs. The run goes on
// once the archive is done. When the archive outlives the run that started it,
// the next run waits for it to end.
func TestRecycleDoesNotRefuseItsOwnArchive(t *testing.T) {
	t.Parallel()

	fake, cluster := recycleOf(t, bothVMs("pve1", "pve1", false), recycle.PhaseQuiesced)
	engine := recycle.New(cluster, recycle.Options{Archive: true})
	fake.fails["the end of the archive"] = errRecycleRead

	if err := engine.Run(context.Background()); !errors.Is(err, errRecycleRead) {
		t.Errorf("the error is %v, want the archive that broke off", err)
	}

	delete(fake.fails, "the end of the archive")

	if err := engine.Run(context.Background()); !errors.Is(err, bootstrap.ErrRecycleVMLocked) {
		t.Fatalf("while the archive still runs the error is %v, want ErrRecycleVMLocked", err)
	}

	if want := []string{"stop 100", "archive 100"}; !slices.Equal(fake.changes, want) {
		t.Errorf("the changes are %v, want %v", fake.changes, want)
	}

	fake.vms["100"].lock = ""
	fake.changes = nil

	if err := engine.Run(context.Background()); err != nil {
		t.Errorf("the recycle: %v", err)
	}

	if want := []string{"archive 100", "reassign 100", "delete 100", "rename 200", "start 200"}; !slices.Equal(fake.changes, want) {
		t.Errorf("the changes are %v, want %v", fake.changes, want)
	}
}
