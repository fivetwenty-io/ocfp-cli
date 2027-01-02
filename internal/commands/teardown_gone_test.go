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

// goneCloud loses sight of the bastion after the plan was made: when its disk
// is detached, or when its delete fails. The offline nodes go silent then too.
type goneCloud struct {
	*keptCloud

	at      string // "detach" or "delete"
	offline []string
	lost    bool
}

type goneCompute struct {
	*keptCompute

	cloud *goneCloud
}

type goneStorage struct {
	*keptStorage

	cloud *goneCloud
}

//nolint:ireturn
func (c *goneCloud) ComputeManager() cpi.ComputeManager {
	return &goneCompute{keptCompute: &keptCompute{nukeCompute: c.compute, cloud: c.keptCloud}, cloud: c}
}

//nolint:ireturn
func (c *goneCloud) StorageManager() cpi.StorageManager {
	return &goneStorage{keptStorage: &keptStorage{nukeStorage: c.storage, cloud: c.keptCloud}, cloud: c}
}

func (c *goneCloud) loseBastion() {
	c.lost = true
	c.compute.instances = slices.DeleteFunc(c.compute.instances, func(guest *cpi.Instance) bool {
		return guest.ID == keptBastion
	})
}

func (s *goneStorage) DetachVolume(ctx context.Context, volumeID, instanceID string) error {
	if s.cloud.at == "detach" {
		s.cloud.loseBastion()
	}

	return s.keptStorage.DetachVolume(ctx, volumeID, instanceID)
}

func (c *goneCompute) DeleteInstance(ctx context.Context, id string) error {
	if c.cloud.at == "delete" && id == keptBastion {
		c.cloud.loseBastion()

		return errors.New("failed to delete VM: no answer")
	}

	return c.keptCompute.DeleteInstance(ctx, id)
}

func (c *goneCompute) ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error) {
	instances, err := c.ListInstances(ctx, filters)

	if !c.cloud.lost {
		return instances, nil, err
	}

	return instances, c.cloud.offline, err
}

// A guest is gone only when every node answered and none shows it.
func TestTeardownCountsAGuestOnASilentNodeAsStillThere(t *testing.T) {
	for name, tc := range map[string]struct {
		at      string
		offline []string
	}{
		"a node goes offline before the delete":    {at: "detach", offline: []string{"pvenode2"}},
		"a node goes offline as the delete fails":  {at: "delete", offline: []string{"pvenode2"}},
		"every node answers and the guest is gone": {at: "delete"},
	} {
		t.Run(name, func(t *testing.T) {
			// A run from the state, because only that one drops a guest's record.
			opts := commands.TeardownOptions{Force: true, BlocName: keptBloc}
			_, kept, dir := newKeptManager(t, opts, true, keptBastion)
			cloud := &goneCloud{keptCloud: kept, at: tc.at, offline: tc.offline}

			records, err := state.NewManager(dir)
			if err != nil {
				t.Fatal(err)
			}

			if _, err = records.Load(keptBloc); err != nil {
				t.Fatal(err)
			}

			err = records.AddResource(&state.Resource{
				Type: state.ResourceTypeInstance, Name: keptBloc + "-bastion", ID: keptBastion,
			})
			if err != nil {
				t.Fatal(err)
			}

			manager := commands.NewTeardownManager(&config.Config{Name: keptBloc, Provider: "pve"}, cloud, records, &opts)
			out := keptStdout(t, func() { err = manager.Execute(context.Background()) })

			if tc.offline == nil {
				if err != nil || bastionRecordRemains(t, dir) {
					t.Fatalf("a gone guest: err=%v, record kept=%v\n%s", err, bastionRecordRemains(t, dir), out)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), "pvenode2 is offline") {
				t.Errorf("the run doesn't name the node: %v\n%s", err, out)
			}

			if !bastionRecordRemains(t, dir) {
				t.Error("the record of a guest that may still be there is gone")
			}

			if slices.Contains(cloud.compute.deleted, keptBastion) || len(cloud.storage.deleted) != 0 {
				t.Errorf("deleted guests %v, volumes %v", cloud.compute.deleted, cloud.storage.deleted)
			}
		})
	}
}

func bastionRecordRemains(t *testing.T, dir string) bool {
	t.Helper()

	records, err := state.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}

	loaded, err := records.Load(keptBloc)
	if err != nil {
		t.Fatal(err)
	}

	for _, record := range loaded.Resources {
		if record.ID == keptBastion {
			return true
		}
	}

	return false
}
