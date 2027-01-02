package commands_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

func loadState(t *testing.T, dir string) *state.Manager {
	t.Helper()

	stateManager, err := state.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load(keptBloc); err != nil {
		t.Fatal(err)
	}

	return stateManager
}

// lockCloud is keptCloud on a provider that locks a guest while it works on it.
type lockCloud struct {
	*keptCloud

	locks   map[string]string // guest to lock
	from    int               // the read of a guest at which its lock appears
	reads   map[string]int
	readErr error
	offline []string

	unprotected []string
}

type lockCompute struct {
	*keptCompute

	cloud *lockCloud
}

//nolint:ireturn
func (c *lockCloud) ComputeManager() cpi.ComputeManager {
	return &lockCompute{keptCompute: &keptCompute{nukeCompute: c.compute, cloud: c.keptCloud}, cloud: c}
}

func (c *lockCompute) InstanceLock(_ context.Context, id string) (string, error) {
	if c.cloud.readErr != nil {
		return "", c.cloud.readErr
	}

	c.cloud.reads[id]++

	if !slices.ContainsFunc(c.cloud.compute.instances, func(guest *cpi.Instance) bool { return guest.ID == id }) {
		return "", errors.New("no such VM")
	}

	if c.cloud.reads[id] < c.cloud.from {
		return "", nil
	}

	return c.cloud.locks[id], nil
}

func (c *lockCompute) ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error) {
	instances, err := c.ListInstances(ctx, filters)

	return instances, c.cloud.offline, err
}

func (c *lockCompute) EnsureGuestOptions(_ context.Context, id string, _ cpi.GuestOptions) error {
	c.cloud.unprotected = append(c.cloud.unprotected, id)

	return nil
}

func newLockManager(t *testing.T, provider string, opts commands.TeardownOptions) (*commands.TeardownManager, *lockCloud) {
	t.Helper()

	_, kept, dir := newKeptManager(t, opts, true, keptBastion)
	cloud := &lockCloud{keptCloud: kept, locks: map[string]string{keptBastion: "backup"}, reads: map[string]int{}}
	opts.BlocName = keptBloc

	return commands.NewTeardownManager(&config.Config{Name: keptBloc, Provider: provider}, cloud,
		loadState(t, dir), &opts), cloud
}

func TestTeardownRefusesWhileAGuestIsLocked(t *testing.T) {
	for name, readErr := range map[string]error{"locked": nil, "the lock can't be read": errors.New("403 forbidden")} {
		t.Run(name, func(t *testing.T) {
			manager, cloud := newLockManager(t, "pve", commands.TeardownOptions{Nuke: true, Force: true})
			cloud.readErr = readErr

			var err error

			out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
			if err == nil {
				t.Fatalf("the run ended well:\n%s", out)
			}

			want := []string{keptBloc + "-bastion", "pvenode1", "backup"}
			if readErr != nil {
				want = []string{keptBloc + "-bastion", "403 forbidden"}
			}

			for _, says := range want {
				if !strings.Contains(err.Error(), says) {
					t.Errorf("the refusal doesn't say %q: %v", says, err)
				}
			}

			if len(cloud.compute.deleted)+len(cloud.storage.deleted)+len(cloud.detached)+len(cloud.unprotected) != 0 {
				t.Errorf("changed: guests %v, volumes %v, detached %v, unprotected %v",
					cloud.compute.deleted, cloud.storage.deleted, cloud.detached, cloud.unprotected)
			}
		})
	}
}

// A backup can start after the plan was made. The third read of a guest is the
// first one of its own delete, and the fourth comes after its disk is off.
func TestTeardownKeepsAGuestLockedAfterThePlan(t *testing.T) {
	for name, tc := range map[string]struct{ from, detached int }{
		"before the disk comes off": {from: 3},
		"before the delete":         {from: 4, detached: 1},
	} {
		t.Run(name, func(t *testing.T) {
			manager, cloud := newLockManager(t, "pve", commands.TeardownOptions{Nuke: true, Force: true})
			cloud.from = tc.from

			var err error

			out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
			if err == nil {
				t.Fatalf("the run ended well:\n%s", out)
			}

			if slices.Contains(cloud.compute.deleted, keptBastion) || slices.Contains(cloud.unprotected, keptBastion) {
				t.Errorf("deleted %v, unprotected %v", cloud.compute.deleted, cloud.unprotected)
			}

			if len(cloud.detached) != tc.detached {
				t.Errorf("detached %v, want %d", cloud.detached, tc.detached)
			}

			if len(cloud.storage.deleted) != 0 {
				t.Errorf("deleted volumes around a guest that stayed: %v", cloud.storage.deleted)
			}
		})
	}
}

func TestTeardownDryRunShowsLockedGuests(t *testing.T) {
	manager, cloud := newLockManager(t, "pve", commands.TeardownOptions{Nuke: true, DryRun: true})

	var err error

	out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}

	if !strings.Contains(out, "Guests whose lock stops the run") || !strings.Contains(out, "backup") || len(cloud.compute.deleted) != 0 {
		t.Errorf("the plan:\n%s", out)
	}
}

func TestTeardownElsewhereReadsNoLock(t *testing.T) {
	manager, cloud := newLockManager(t, "aws", commands.TeardownOptions{Force: true})

	var err error

	out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
	if err != nil || !slices.Contains(cloud.compute.deleted, keptBastion) || len(cloud.reads) != 0 {
		t.Fatalf("err=%v, deleted %v, reads %v\n%s", err, cloud.compute.deleted, cloud.reads, out)
	}
}

// A state record can name a guest that no list shows. It is gone when every
// node answered, and unreadable while one is offline.
func TestTeardownReadsAnUnlistedGuest(t *testing.T) {
	const unlisted = "20009"

	for name, offline := range map[string][]string{"every node answered": nil, "a node is offline": {"pvenode2"}} {
		t.Run(name, func(t *testing.T) {
			// A run from the state, because a nuke plans only what is listed.
			opts := commands.TeardownOptions{Force: true, BlocName: keptBloc}
			_, kept, dir := newKeptManager(t, opts, true, keptBastion)
			cloud := &lockCloud{keptCloud: kept, reads: map[string]int{}, offline: offline}
			records := loadState(t, dir)

			err := records.AddResource(&state.Resource{
				Type: state.ResourceTypeInstance, Name: keptBloc + "-stale", ID: unlisted,
			})
			if err != nil {
				t.Fatal(err)
			}

			manager := commands.NewTeardownManager(&config.Config{Name: keptBloc, Provider: "pve"}, cloud, records, &opts)
			out := keptStdout(t, func() { err = manager.Execute(context.Background()) })

			if cloud.reads[unlisted] == 0 {
				t.Fatalf("the unlisted guest's lock was never read:\n%s", out)
			}

			if offline == nil {
				if err != nil {
					t.Fatalf("a gone guest stopped the run: %v\n%s", err, out)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), "pvenode2 is offline") {
				t.Errorf("err = %v", err)
			}

			if len(cloud.compute.deleted)+len(cloud.storage.deleted)+len(cloud.detached) != 0 {
				t.Errorf("changed: guests %v, volumes %v, detached %v",
					cloud.compute.deleted, cloud.storage.deleted, cloud.detached)
			}
		})
	}
}
