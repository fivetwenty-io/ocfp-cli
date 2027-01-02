package pve

import (
	"context"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// creatingClient answers a POST with a task, which the manager must wait for.
type creatingClient struct {
	*fakePVEClient
	paths []string
}

func (c *creatingClient) PostCtx(ctx context.Context, path string, params map[string]interface{}) (interface{}, error) {
	c.paths = append(c.paths, path)
	_, _ = c.fakePVEClient.PostCtx(ctx, path, params)

	return destroyTask, nil
}

func newCreatingManager(exit string) (*ComputeManager, *creatingClient) {
	manager, fake := newOptionsTestManager()
	fake.getResponses["/cluster/nextid"] = "9100"
	fake.getResponses["/nodes/pve1/tasks/"+destroyTask+"/status"] = map[string]interface{}{
		"status": "stopped", "exitstatus": exit,
	}

	creating := &creatingClient{fakePVEClient: fake, paths: nil}
	manager.client.pveClient = creating

	return manager, creating
}

// The holder exists only to keep disks: it has none of its own, no network,
// is never started at boot, and is protected from the first moment.
func TestCreateHolderMakesAProtectedVMThatCannotRun(t *testing.T) {
	t.Parallel()

	manager, fake := newCreatingManager("OK")

	vmid, err := manager.CreateHolder(context.Background(), "pve1", "ocfpkeep-lab", []string{"ocfp-disk-holder", "ocfp-keeps--lab"})
	if err != nil || vmid != "9100" {
		t.Fatalf("CreateHolder = %q, %v", vmid, err)
	}

	if len(fake.paths) != 1 || fake.paths[0] != "/nodes/pve1/qemu" {
		t.Fatalf("posts = %v", fake.paths)
	}

	params := fake.postParams[0]
	for key, want := range map[string]interface{}{
		"vmid": 9100, "name": "ocfpkeep-lab", "tags": "ocfp-disk-holder;ocfp-keeps--lab",
		"protection": 1, "onboot": 0,
	} {
		if params[key] != want {
			t.Errorf("%s = %v, want %v", key, params[key], want)
		}
	}

	for _, key := range []string{"scsi0", "net0", "ide2", "boot", "start"} {
		if value, ok := params[key]; ok {
			t.Errorf("%s = %v, want none", key, value)
		}
	}
}

func TestCreateHolderFailsWhenItsTaskFails(t *testing.T) {
	t.Parallel()

	manager, _ := newCreatingManager("unable to create VM 9100 - config file already exists")

	if vmid, err := manager.CreateHolder(context.Background(), "pve1", "ocfpkeep-lab", nil); err == nil {
		t.Fatalf("CreateHolder = %q and no error", vmid)
	}
}

// A holder on another node than the configured one is changed only when its
// name and both of its tags are a holder's of that bloc.
func TestAHolderOnAnotherNodeIsProvedByItsOwnTags(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		tags   string
		proved bool
	}{
		"both tags":       {"ocfp-disk-holder;ocfp-keeps--lab", true},
		"another's disks": {"ocfp-disk-holder;ocfp-keeps--lab-two", false},
		"no holder tag":   {"ocfp-keeps--lab", false},
	} {
		manager, fake := newOptionsTestManager()
		fake.getResponses["/nodes/pve2/qemu/9100/config"] = map[string]interface{}{
			"name": "ocfpkeep-lab", "tags": tc.tags,
		}

		ctx := cpi.ExpectGuest(context.Background(), cpi.ExpectedGuest{Name: HolderName("lab"), Bloc: "lab"})
		if err := manager.proveGuest(ctx, "pve2", 9100); (err == nil) != tc.proved {
			t.Errorf("%s: proveGuest = %v, want proved %v", name, err, tc.proved)
		}
	}
}
