package commands_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// directorCluster is bloc "lab" as BOSH leaves it: its VMs carry no bloc tag.
func directorCluster() []*cpi.Instance {
	vm := func(id, name string, tags ...string) *cpi.Instance {
		marks := map[string]string{}
		for _, tag := range tags {
			marks[tag] = ""
		}

		return &cpi.Instance{ID: id, Name: name, Tags: marks, AvailabilityZone: "node-a"}
	}

	return []*cpi.Instance{
		vm("101", "lab-bastion", "bloc--lab"),
		vm("102", "lab-mgmt-bosh-bosh-0", "director--bosh-init", "deployment--lab-mgmt-bosh", "bosh-owner--0a0a"),
		vm("103", "lab-ocf-bosh-bosh-0", "director--lab-mgmt-bosh", "deployment--lab-ocf-bosh", "bosh-owner--1a2b"),
		vm("104", "redis-6f1a-node-0", "director--lab-ocf-bosh", "deployment--redis-6f1a"),
		vm("900", "bosh-parker-900", "bosh-parker", "director--1a2b"),
		vm("901", "lab-parker-901", "bosh-parker", "bloc--lab"),
	}
}

//nolint:paralleltest // it swaps standard input and output
func TestNukeTakesTheDirectorsVMsAndNamesItsParkers(t *testing.T) {
	compute := &nukeCompute{instances: directorCluster()}

	var err error

	shown := answering(t, "", func() {
		err = ownerManager(t, compute, commands.TeardownOptions{Force: true, Nuke: true}).Execute(context.Background())
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	slices.Sort(compute.deleted)

	if !slices.Equal(compute.deleted, []string{"101", "102", "103", "104"}) {
		t.Errorf("deleted %v, want 101 to 104", compute.deleted)
	}

	_, after, found := strings.Cut(shown, "Summary:")
	if !found || !strings.Contains(after, "bosh-parker-900") {
		t.Errorf("the parker isn't named at the end:\n%s", shown)
	}
}

// Without its director nobody could manage another bloc's machines.
func TestNukeStopsWhenItsDirectorRunsAnotherBlocsMachines(t *testing.T) {
	t.Parallel()

	stray := &cpi.Instance{ID: "201", Name: "lab-two-ocf-bosh-bosh-0", Tags: map[string]string{
		"director--lab-mgmt-bosh": "", "deployment--lab-two-ocf-bosh": "",
	}, AvailabilityZone: "node-b"}
	compute := &nukeCompute{instances: append(directorCluster(), stray)}
	opts := commands.TeardownOptions{BlocName: "lab", KnownBlocs: []string{"lab-two"}, Force: true, Nuke: true}

	err := newNukeManager(t, &ownerProvider{compute: compute}, &opts).Execute(context.Background())
	if !errors.Is(err, commands.ErrTeardownStranded) || len(compute.deleted) != 0 {
		t.Fatalf("err = %v, deleted %v; want ErrTeardownStranded and nothing deleted", err, compute.deleted)
	}

	for _, want := range []string{"lab-two-ocf-bosh-bosh-0", "ID 201", "node-b"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to name %q", err, want)
		}
	}
}

//nolint:paralleltest // it swaps standard input and output
func TestTeardownNamesGuestsWhoseTagsDisagree(t *testing.T) {
	compute := &nukeCompute{instances: ownerCluster()}

	shown := answering(t, "", func() {
		_ = ownerManager(t, compute, commands.TeardownOptions{DryRun: true}).Execute(context.Background())
	})

	_, apart, found := strings.Cut(shown, "tags disagree")
	if !found || !strings.Contains(apart, "lab-cache") {
		t.Errorf("the plan doesn't name the guest whose tags disagree:\n%s", shown)
	}
}
