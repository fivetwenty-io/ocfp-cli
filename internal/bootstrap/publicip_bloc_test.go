package bootstrap_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// attachingNet records which address is attached to an instance.
type attachingNet struct {
	*fakeNetEnhanced
	attached []string
}

func (n *attachingNet) AssociateFloatingIP(_ context.Context, ipID, _ string) error {
	n.attached = append(n.attached, ipID)

	return nil
}

func sharedProjectManager(t *testing.T, provider, bloc string, existing ...*cpi.PublicIP) (*bootstrap.Manager, *attachingNet, *state.Manager) {
	t.Helper()

	stateManager, err := state.NewManager(filepath.Join(t.TempDir(), ".state"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load(bloc); err != nil {
		t.Fatal(err)
	}

	network := &attachingNet{fakeNetEnhanced: newFakeNetEnhanced()}
	network.createdPublicIPs = existing

	manager := bootstrap.NewManager(
		&config.Config{Name: bloc, Provider: provider, PublicIPs: config.PublicIPsConfig{Ops: 1}},
		&fakeProv{n: network, c: newFakeComputeEnhanced()},
		stateManager,
		&bootstrap.Options{BlocName: bloc, Provider: provider},
	)

	return manager, network, stateManager
}

func recordedAddresses(t *testing.T, stateManager *state.Manager) []string {
	t.Helper()

	resources, err := stateManager.GetResourcesByType("public_ip")
	if err != nil {
		t.Fatal(err)
	}

	ids := make([]string, 0, len(resources))
	for _, resource := range resources {
		ids = append(ids, resource.ID)
	}

	return ids
}

// In a project two blocs share, an address another bloc holds, or one that
// nothing ties to this bloc, must not reach this bloc's state file, where a
// teardown would take it as the bloc's own.
func TestCreatePublicIPsLeavesOtherAddresses(t *testing.T) {
	t.Parallel()

	for name, address := range map[string]*cpi.PublicIP{
		"another bloc's job and index":    {ID: "ip-found", Name: "other-ops-0", Labels: map[string]string{"job": "ops", "index": "0", "bloc": "other"}},
		"job and index without a bloc":    {ID: "ip-found", Name: "hand-made", Labels: map[string]string{"job": "ops", "index": "0"}},
		"this name with another's label":  {ID: "ip-found", Name: "prod-ops-0", Labels: map[string]string{"bloc": "other"}},
		"this name with another's tag":    {ID: "ip-found", Name: "prod-ops-0", Tags: map[string]string{"bloc": "other"}},
		"another's label, shared project": {ID: "ip-found", Labels: map[string]string{"job": "ops", "index": "0", "bloc": "prod-mgmt"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager, _, stateManager := sharedProjectManager(t, "stackit", "prod", address)

			if err := manager.CreatePublicIPs(context.Background()); err != nil {
				t.Fatalf("create: %v", err)
			}

			if got := recordedAddresses(t, stateManager); slices.Contains(got, "ip-found") || !slices.Contains(got, "ip-prod-ops-0") {
				t.Errorf("recorded %v, want a new ip-prod-ops-0 and not ip-found", got)
			}
		})
	}
}

func TestCreatePublicIPsAdoptsItsOwnAddress(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		provider, bloc string
		address        *cpi.PublicIP
	}{
		"job, index, and bloc labels": {"aws", "prod", &cpi.PublicIP{ID: "ip-found", Labels: map[string]string{"job": "ops", "index": "0", "bloc": "prod"}}},
		"its name and no bloc":        {"aws", "prod", &cpi.PublicIP{ID: "ip-found", Name: "prod-ops-0"}},
		// A GCP label holds a cleaned form of the bloc's name.
		"gcp labels": {"gcp", "Prod.Lab", &cpi.PublicIP{ID: "ip-found", Labels: map[string]string{"job": "ops", "index": "0", "bloc": "prod-lab"}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager, _, stateManager := sharedProjectManager(t, tc.provider, tc.bloc, tc.address)

			if err := manager.CreatePublicIPs(context.Background()); err != nil {
				t.Fatalf("create: %v", err)
			}

			if got := recordedAddresses(t, stateManager); !slices.Equal(got, []string{"ip-found"}) {
				t.Errorf("recorded %v, want ip-found", got)
			}
		})
	}
}

func TestAttachBastionPublicIPTakesOnlyTheBlocsAddress(t *testing.T) {
	t.Parallel()

	bastion := func(id, bloc string) *cpi.PublicIP {
		return &cpi.PublicIP{ID: id, Labels: map[string]string{"job": "bastion", "index": "0", "bloc": bloc}}
	}

	manager, network, _ := sharedProjectManager(t, "stackit", "prod", bastion("ip-theirs", "other"), bastion("ip-mine", "prod"))
	if err := manager.AttachBastionPublicIP(context.Background(), "vm-1", "prod-bastion"); err != nil {
		t.Fatalf("attach: %v", err)
	}

	if !slices.Equal(network.attached, []string{"ip-mine"}) {
		t.Errorf("attached %v, want ip-mine", network.attached)
	}

	manager, network, _ = sharedProjectManager(t, "stackit", "prod", bastion("ip-theirs", "other"))
	if err := manager.AttachBastionPublicIP(context.Background(), "vm-1", "prod-bastion"); err == nil {
		t.Errorf("attached %v, want an error and nothing attached", network.attached)
	}
}
