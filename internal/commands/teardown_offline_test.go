package commands_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// offlineCloud reports offline nodes from one read of the cluster on.
type offlineCloud struct {
	*keptCloud

	offline     []string
	from, reads int
}

type offlineCompute struct {
	*keptCompute

	cloud *offlineCloud
}

//nolint:ireturn
func (c *offlineCloud) ComputeManager() cpi.ComputeManager {
	return &offlineCompute{keptCompute: &keptCompute{nukeCompute: c.compute, cloud: c.keptCloud}, cloud: c}
}

func (c *offlineCompute) ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error) {
	instances, err := c.ListInstances(ctx, filters)

	c.cloud.reads++
	if c.cloud.reads < c.cloud.from {
		return instances, nil, err
	}

	return instances, c.cloud.offline, err
}

// A guest of the bloc can be on a node that is offline, so a real run changes
// nothing until the node is back or has left the cluster. --force doesn't
// change that, and a dry run says so.
func TestTeardownChangesNothingWhileANodeIsOffline(t *testing.T) {
	for name, tc := range map[string]struct {
		from   int
		dryRun bool
	}{
		"offline when the plan is made": {from: 1},
		"offline after the plan":        {from: 2},
		"a dry run":                     {from: 1, dryRun: true},
	} {
		t.Run(name, func(t *testing.T) {
			opts := commands.TeardownOptions{Nuke: true, Force: true, BlocName: keptBloc, DryRun: tc.dryRun}
			_, kept, dir := newKeptManager(t, opts, true, keptBastion)
			cloud := &offlineCloud{keptCloud: kept, offline: []string{"pvenode2"}, from: tc.from}
			manager := offlineManager(t, cloud, dir, opts)

			var err error

			out := keptStdout(t, func() { err = manager.Execute(context.Background()) })

			if tc.dryRun {
				if err != nil || !strings.Contains(out, "Offline nodes that stop the run") || !strings.Contains(out, "pvenode2") {
					t.Fatalf("err=%v\n%s", err, out)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), "pvenode2") ||
				!strings.Contains(err.Error(), "remove it from the cluster") {
				t.Fatalf("the run doesn't stop and name the node: %v\n%s", err, out)
			}

			if len(cloud.compute.deleted) != 0 || len(cloud.storage.deleted) != 0 || len(slices.Compact(cloud.detached)) != 0 {
				t.Errorf("deleted guests %v, volumes %v, detached %v",
					cloud.compute.deleted, cloud.storage.deleted, cloud.detached)
			}
		})
	}
}

func offlineManager(t *testing.T, cloud cpi.Provider, dir string, opts commands.TeardownOptions) *commands.TeardownManager {
	t.Helper()

	records, err := state.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = records.Load(keptBloc); err != nil {
		t.Fatal(err)
	}

	return commands.NewTeardownManager(&config.Config{Name: keptBloc, Provider: "pve"}, cloud, records, &opts)
}
