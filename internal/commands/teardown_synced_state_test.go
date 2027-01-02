package commands_test

import (
	"context"
	"slices"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// TestTeardownAfterStateSyncDeletesNoOtherBlocsVM fills a state file the way
// `state sync` does, with every VM of the cluster, and tears one bloc down.
func TestTeardownAfterStateSyncDeletesNoOtherBlocsVM(t *testing.T) {
	t.Parallel()

	for name, opts := range map[string]commands.TeardownOptions{
		"force": {Force: true},
		"nuke":  {Force: true, Nuke: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			compute := &nukeCompute{instances: twoBlocCluster()}
			provider := &nukeProvider{compute: compute, storage: &nukeStorage{}}
			dir := t.TempDir()

			synced, err := state.NewManager(dir)
			if err != nil {
				t.Fatalf("state manager: %v", err)
			}

			reconciler, err := state.NewReconciler(provider, synced, "this-lab")
			if err != nil {
				t.Fatalf("reconciler: %v", err)
			}

			result, err := reconciler.Reconcile(context.Background(), state.ReconcileOptions{Strategy: state.MergeStrategyFull, Force: true})
			if err != nil || result.ResourcesAdded != len(compute.instances) {
				t.Fatalf("sync added %v resources, err %v", result, err)
			}

			stateManager, err := state.NewManager(dir)
			if err != nil {
				t.Fatalf("state manager: %v", err)
			}

			if _, err = stateManager.Load("this-lab"); err != nil {
				t.Fatalf("load state: %v", err)
			}

			opts.BlocName = "this-lab"
			manager := commands.NewTeardownManager(&config.Config{Name: "this-lab", Provider: "pve"}, provider, stateManager, &opts)

			if err = manager.Execute(context.Background()); err != nil {
				t.Logf("teardown ended with: %v", err)
			}

			if !slices.Contains(compute.deleted, "101") {
				t.Errorf("the bloc's own bastion was not deleted; all deletions: %v", compute.deleted)
			}

			for _, id := range []string{"301", "302"} {
				if slices.Contains(compute.deleted, id) {
					t.Errorf("deleted VM %s of another bloc; all deletions: %v", id, compute.deleted)
				}
			}
		})
	}
}

// twoBlocCluster holds a bastion and a director VM of this-lab, and the same
// of other-lab.
func twoBlocCluster() []*cpi.Instance {
	return []*cpi.Instance{
		{ID: "101", Name: "this-lab-bastion", Tags: map[string]string{"bloc--this-lab": ""}},
		{ID: "102", Name: "this-lab-mgmt-bosh-bosh-0", Tags: map[string]string{
			"director--bosh-init": "", "deployment--this-lab-mgmt-bosh": "",
		}},
		{ID: "301", Name: "other-lab-bastion", Tags: map[string]string{"bloc--other-lab": ""}},
		{ID: "302", Name: "other-lab-mgmt-bosh-bosh-0", Tags: map[string]string{
			"director--bosh-init": "", "deployment--other-lab-mgmt-bosh": "",
		}},
	}
}
