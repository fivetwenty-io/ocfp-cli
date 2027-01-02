package bootstrap_test

import (
	"context"
	"errors"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// recycleLookup is a recycle of bloc "lab" on a cluster holding guests.
func recycleLookup(guests ...*cpi.Instance) *bootstrap.BastionRecycleCluster {
	compute := &fakeComputeEnhanced{instances: map[string]*cpi.Instance{}}
	for _, guest := range guests {
		compute.instances[guest.ID] = guest
	}

	manager := bootstrap.NewManager(&config.Config{Name: "lab", Provider: "pve"}, &fakeProvWithStorage{c: compute}, nil,
		&bootstrap.Options{BlocName: "lab", Provider: "pve"})

	return bootstrap.NewBastionRecycleCluster(manager, "").WithSafetyCopyTaken(true)
}

func TestRecycleLeavesAnotherBlocsGuestOfItsName(t *testing.T) {
	t.Parallel()

	other := &cpi.Instance{ID: "1", Name: "lab-bastion", Tags: map[string]string{"bloc--other": ""}}

	observed, err := recycleLookup(other).Observe(context.Background())
	if err != nil || observed.OriginalExists {
		t.Errorf("observed %+v, err %v; want no original", observed, err)
	}

	if err := recycleLookup(other).StopOriginal(context.Background()); !errors.Is(err, bootstrap.ErrRecycleNoBastion) {
		t.Errorf("StopOriginal err = %v, want ErrRecycleNoBastion", err)
	}
}

func TestRecycleRefusesTwoGuestsOfOneName(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"lab-bastion", "lab-bastion-next"} {
		cluster := recycleLookup(&cpi.Instance{ID: "1", Name: name}, &cpi.Instance{ID: "2", Name: name})

		if _, err := cluster.Observe(context.Background()); !errors.Is(err, bootstrap.ErrRecycleAmbiguousGuest) {
			t.Errorf("%s: Observe err = %v, want ErrRecycleAmbiguousGuest", name, err)
		}
	}
}
