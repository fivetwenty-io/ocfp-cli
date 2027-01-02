package commands

import (
	"context"
	"slices"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// expectCompute records each call with the VM that its context expects.
type expectCompute struct {
	cpi.ComputeManager

	calls []string
}

func (c *expectCompute) note(ctx context.Context, call string) {
	want, ok := cpi.GuestExpected(ctx)
	if !ok {
		want.Name = "nobody"
	}

	c.calls = append(c.calls, call+" "+want.Name+" of "+want.Bloc)
}

func (c *expectCompute) StartInstance(ctx context.Context, _ string) error {
	c.note(ctx, "start")

	return nil
}

func (c *expectCompute) StopInstance(ctx context.Context, _ string) error {
	c.note(ctx, "stop")

	return nil
}

func (c *expectCompute) RebootInstance(ctx context.Context, _ string) error {
	c.note(ctx, "reboot")

	return nil
}

func (c *expectCompute) DeleteInstance(ctx context.Context, _ string) error {
	c.note(ctx, "delete")

	return nil
}

func (c *expectCompute) EnsureGuestOptions(ctx context.Context, _ string, _ cpi.GuestOptions) error {
	c.note(ctx, "options")

	return nil
}

func (c *expectCompute) GetInstance(ctx context.Context, _ string) (*cpi.Instance, error) {
	c.note(ctx, "get")

	return &cpi.Instance{AvailabilityZone: "pve2"}, nil
}

// TestArtifactsCommandsSayWhichVMTheyMean holds the commands to name their VM
// to the provider, which then may follow it to another node.
func TestArtifactsCommandsSayWhichVMTheyMean(t *testing.T) {
	t.Parallel()

	compute := &expectCompute{}
	ac := &artifactsContext{
		parent: context.Background(), blocName: "lab", provider: &preservationProvider{compute: compute},
		lookup: &artifacts.LookupResult{VMID: "100", Name: "lab-artifacts"},
	}

	for _, op := range []string{"start", "stop", "restart"} {
		if err := artifactsLifecycle(ac, op); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
	}

	want := []string{"start lab-artifacts of lab", "stop lab-artifacts of lab", "reboot lab-artifacts of lab"}
	if !slices.Equal(compute.calls, want) {
		t.Errorf("the calls are %q, want %q", compute.calls, want)
	}
}

func TestTeardownSaysWhichVMItMeans(t *testing.T) {
	t.Parallel()

	sm, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = sm.Load("lab"); err != nil {
		t.Fatal(err)
	}

	compute := &expectCompute{}
	m := &TeardownManager{provider: &preservationProvider{compute: compute}, stateManager: sm, options: &TeardownOptions{BlocName: "lab"}}
	bastion := &ResourceToDelete{ID: "100", Name: "lab-bastion"}

	if err = m.deleteComputeResource(context.Background(), bastion); err != nil {
		t.Fatal(err)
	}

	m.buildNukeStorageScope(context.Background(), []*ResourceToDelete{bastion})

	want := []string{"options lab-bastion of lab", "delete lab-bastion of lab", "get lab-bastion of lab"}
	if !slices.Equal(compute.calls, want) {
		t.Errorf("the calls are %q, want %q", compute.calls, want)
	}
}

func TestArtifactsDestroySaysWhichVMItMeans(t *testing.T) {
	t.Parallel()

	sm, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = sm.Load("lab"); err != nil {
		t.Fatal(err)
	}

	compute := &expectCompute{}
	ac := &artifactsContext{
		parent: context.Background(), blocName: "lab", provider: &preservationProvider{compute: compute}, state: sm,
		lookup: &artifacts.LookupResult{VMID: "100", Name: "lab-artifacts"},
	}

	// What follows the deletion is for other tests to hold.
	_ = artifactsDestroy(ac, logger.Get())

	if want := []string{"delete lab-artifacts of lab"}; !slices.Equal(compute.calls, want) {
		t.Errorf("the calls are %q, want %q", compute.calls, want)
	}
}
