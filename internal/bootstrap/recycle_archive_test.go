package bootstrap_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/recycle"
)

// The run ends with the bastion stopped. The command that its text names
// starts the bastion again, once the archive no longer has it locked.
func TestAFailedArchiveEndsTheRecycleAndAbortStartsTheBastion(t *testing.T) {
	t.Parallel()

	fake := &recyclePVE{vms: onlyOriginal(true), fails: map[string]error{}}
	fake.fails["the end of the archive"] = errRecycleRead

	var said strings.Builder

	manager := recycleManagerOf(t, fake, fake)
	cluster := bootstrap.NewBastionRecycleCluster(manager, "nfs-backup").WithOutput(&said)

	err := recycle.New(cluster, recycle.Options{}).Run(context.Background())
	if !errors.Is(err, errRecycleRead) {
		t.Fatalf("the error is %v, want the failed archive", err)
	}

	for _, want := range []string{"to nfs-backup", "lab-bastion is stopped", "deleted no VM", "`ocfp bastion recycle --bloc lab --abort`", "One possible cause", "limit of backups"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error is %q, want it to say %q", err, want)
		}
	}

	if want := []string{"stop 100", "archive 100"}; !slices.Equal(fake.changes, want) {
		t.Errorf("the changes are %v, want %v", fake.changes, want)
	}

	for _, want := range []string{"every disk of lab-bastion", "the backups on nfs-backup"} {
		if !strings.Contains(said.String(), want) {
			t.Errorf("it said %q, want %q", said.String(), want)
		}
	}

	// --abort is a run of its own, without the storage.
	abort := recycle.New(bootstrap.NewBastionRecycleCluster(manager, ""), recycle.Options{})
	fake.changes = nil

	if err := abort.Abort(context.Background()); !errors.Is(err, bootstrap.ErrRecycleVMLocked) || len(fake.changes) != 0 {
		t.Errorf("while the archive still runs the abort ends with %v and the changes %v, want ErrRecycleVMLocked and none", err, fake.changes)
	}

	fake.vms["100"].lock = ""

	if err := abort.Abort(context.Background()); err != nil {
		t.Errorf("the abort: %v", err)
	}

	if want := []string{"start 100"}; !slices.Equal(fake.changes, want) || !fake.vms["100"].running {
		t.Errorf("the changes are %v and running is %t, want %v and a running bastion", fake.changes, fake.vms["100"].running, want)
	}
}

// noArchive is a provider that can't take an archive.
type noArchive struct{ cpi.ComputeManager }

// The bastion still runs when a run ends because it could take no safety copy.
func TestRecycleStopsNoVMWithoutAWayToASafetyCopy(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		storage string
		archive bool
		want    error
	}{
		"no storage":             {"", true, bootstrap.ErrNoSafetyCopy},
		"no way to take archive": {"nfs-backup", false, bootstrap.ErrArchiveUnsupported},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := &recyclePVE{vms: onlyOriginal(true), fails: map[string]error{}}

			var compute cpi.ComputeManager = fake
			if !c.archive {
				compute = noArchive{fake}
			}

			err := recycle.New(bootstrap.NewBastionRecycleCluster(recycleManagerOf(t, fake, compute), c.storage), recycle.Options{}).Run(context.Background())
			if !errors.Is(err, c.want) || len(fake.changes) != 0 {
				t.Errorf("the error is %v with the changes %v, want %v and none", err, fake.changes, c.want)
			}
		})
	}
}
