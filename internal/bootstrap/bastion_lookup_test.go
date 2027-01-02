package bootstrap_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// clusterCompute is a provider whose VMs sit on nodes. Its plain listing
// leaves out what it can't read, and only ListEveryInstanceAndOffline says so.
type clusterCompute struct {
	*fakeComputeEnhanced

	// offline has the offline nodes for each complete listing in turn. The
	// last entry holds for every one after it.
	offline [][]string
	unread  error
	reads   int
}

func (c *clusterCompute) ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error) {
	if c.unread != nil {
		return nil, nil, c.unread
	}

	var offline []string
	if len(c.offline) > 0 {
		offline = c.offline[min(c.reads, len(c.offline)-1)]
	}

	c.reads++

	instances, err := c.ListInstances(ctx, filters)

	return instances, offline, err
}

func newClusterBastion(t *testing.T, offline ...[]string) (*bootstrap.Manager, *clusterCompute) {
	t.Helper()

	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load("prod"); err != nil {
		t.Fatal(err)
	}

	setupBastionPrerequisites(t, stateManager)

	compute := &clusterCompute{fakeComputeEnhanced: newFakeComputeEnhanced(), offline: offline}
	compute.pveFilters = true

	return bootstrap.NewManager(createComputeTestConfig(), &fakeProv{n: &fakeNet{}, c: compute}, stateManager,
		&bootstrap.Options{BlocName: "prod", Provider: "pve", Region: "eu01", Yes: true}), compute
}

// A bastion on a node that nobody could read isn't missing, so a second one
// would take its name and its address.
func TestCreateBastionStopsWhenANodeIsNotRead(t *testing.T) {
	t.Parallel()

	up := []string(nil)
	cases := map[string]struct {
		offline [][]string
		unread  error
		says    []string
	}{
		"a node is offline":           {offline: [][]string{{"pve2"}}, says: []string{"pve2"}},
		"two nodes are offline":       {offline: [][]string{{"pve2", "pve3"}}, says: []string{"pve2", "pve3"}},
		"a node comes back meanwhile": {offline: [][]string{{"pve2"}, up}, says: []string{"pve2"}},
		"a node goes down meanwhile":  {offline: [][]string{up, {"pve3"}}, says: []string{"pve3"}},
		"a node doesn't answer": {
			unread: errors.New("could not list the VMs of node pve2"), says: []string{"pve2"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager, compute := newClusterBastion(t, tc.offline...)
			compute.unread = tc.unread

			err := manager.CreateBastion(context.Background())
			if err == nil {
				t.Fatal("bootstrap went on without having read every node")
			}

			for _, want := range append(tc.says, "prod-bastion", "stops before it makes a VM") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should say %q", err, want)
				}
			}

			if compute.lastReq != nil || len(compute.keypairs) != 0 {
				t.Error("something was made")
			}
		})
	}
}

// Nothing is made when the bastion is found, so a node that is down doesn't
// matter then.
func TestCreateBastionTakesTheOneItFindsWithANodeDown(t *testing.T) {
	t.Parallel()

	own := pveTagged(map[string]string{"bloc": "prod", "managed-by": "ocfp"})

	for name, tags := range map[string]map[string]string{"tagged": own, "untagged": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager, compute := newClusterBastion(t, []string{"pve2"})
			compute.instances["202"] = &cpi.Instance{ID: "202", Name: "prod-bastion", Tags: tags}

			if err := manager.CreateBastion(context.Background()); err != nil {
				t.Fatal(err)
			}

			record, _ := manager.StateManager().GetResource(state.ResourceTypeInstance, "prod-bastion")
			if compute.lastReq != nil || record == nil || record.ID != "202" {
				t.Errorf("made %v and recorded %v, want VM 202 taken", compute.lastReq, record)
			}
		})
	}
}

func TestCreateBastionMakesOneWhenEveryNodeWasRead(t *testing.T) {
	t.Parallel()

	manager, compute := newClusterBastion(t)

	if err := manager.CreateBastion(context.Background()); err != nil {
		t.Fatal(err)
	}

	if compute.lastReq == nil || compute.reads == 0 {
		t.Errorf("made a VM %v after %d complete listings", compute.lastReq != nil, compute.reads)
	}
}
