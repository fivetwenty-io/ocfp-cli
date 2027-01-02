package bootstrap_test

import (
	"context"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// A provider returns a VM with an error when the VM exists and isn't ready.
// The step fails, the VM is on record, and the next run makes no second one.
//
//nolint:paralleltest // shares the package test known_hosts file
func TestAVMReturnedWithAnErrorIsRecordedAndNotTakenForReady(t *testing.T) {
	useKnownHosts(t, "")

	t.Run("artifacts", func(t *testing.T) {
		st := &dataVolStorage{}
		manager, compute, _ := newArtifactsOrderManagerOn(t, "stackit", "", st)
		unfinishedVMIsRecorded(t, manager, compute, "artifacts", "prod-artifacts", manager.CreateArtifacts)

		if len(st.calls) != 0 {
			t.Errorf("a disk was made or attached: %v", st.calls)
		}

		if !compute.lastReq.StaticPrivateIPRequired {
			t.Error("the artifacts VM can be made at another address than the one in its certificate")
		}
	})

	t.Run("bastion", func(t *testing.T) {
		manager, compute, _, _ := setupComputeTest(t, "stackit")
		unfinishedVMIsRecorded(t, manager, compute, state.ResourceTypeInstance, "prod-bastion", manager.CreateBastion)

		if !compute.lastReq.StaticPrivateIPRequired {
			t.Error("the bastion can be made at another address than the configured one")
		}
	})
}

// An earlier ocfp could make a bastion at an address that DHCP chose. Such a
// bastion is in use, and a run leaves it and its record as they are.
//
//nolint:paralleltest // shares the package test known_hosts file
func TestABastionOnRecordKeepsTheAddressFromDHCP(t *testing.T) {
	useKnownHosts(t, "")

	manager, compute, _, _ := setupComputeTest(t, "stackit")

	err := manager.StateManager().AddResource(&state.Resource{
		ID: "srv-old", Type: state.ResourceTypeInstance, Name: "prod-bastion",
		Properties: map[string]interface{}{"private_ip": "10.4.0.201"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := manager.CreateBastion(context.Background()); err != nil {
		t.Fatalf("the run stopped on a bastion that is in use: %v", err)
	}

	if compute.lastReq != nil {
		t.Error("the run made a second bastion")
	}

	record, _ := manager.StateManager().GetResource(state.ResourceTypeInstance, "prod-bastion")
	if record == nil || record.ID != "srv-old" || record.Properties["private_ip"] != "10.4.0.201" {
		t.Errorf("record = %+v, want the bastion as it was", record)
	}
}

func unfinishedVMIsRecorded(
	t *testing.T, manager *bootstrap.Manager, compute *fakeComputeEnhanced, kind, name string, step func(context.Context) error,
) {
	t.Helper()

	compute.failAfterCreate = true

	if err := step(context.Background()); err == nil {
		t.Fatal("the step succeeded with a VM that isn't ready")
	}

	made := compute.lastReq
	if made == nil {
		t.Fatal("no VM was made")
	}

	record, _ := manager.StateManager().GetResource(kind, name)
	if record == nil || record.Properties["creation_pending"] != true {
		t.Fatalf("record = %+v, want the unfinished VM", record)
	}

	compute.failAfterCreate = false

	if err := step(context.Background()); err == nil {
		t.Error("the next run took the unfinished VM for a ready one")
	}

	if compute.lastReq != made {
		t.Error("the next run made a second VM")
	}
}
