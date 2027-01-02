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

// strayGuest is another bloc's VM that the director of bloc "lab" runs.
func strayGuest() *cpi.Instance {
	return &cpi.Instance{ID: "201", Name: "lab-two-ocf-bosh-bosh-0", Tags: map[string]string{
		"director--lab-mgmt-bosh": "", "deployment--lab-two-ocf-bosh": "",
	}, AvailabilityZone: "node-b"}
}

//nolint:paralleltest // it swaps standard input and output
func TestNoRunThatDeletesGuestsLeavesStrandedMachines(t *testing.T) {
	for name, tc := range map[string]struct {
		opts    commands.TeardownOptions
		stops   bool
		deleted []string
	}{
		"confirmed by yes": {stops: true},
		"forced":           {opts: commands.TeardownOptions{Force: true}, stops: true},
		"servers only":     {opts: commands.TeardownOptions{Force: true, Servers: true}, stops: true},
		// A name given to --skip can fit the stranded machine too.
		"a skipped name": {opts: commands.TeardownOptions{Force: true, Skip: []string{"ocf"}}, stops: true},
		"bastion only":   {opts: commands.TeardownOptions{Force: true, Bastion: true}, deleted: []string{"101"}},
		"volumes only":   {opts: commands.TeardownOptions{Force: true, Volumes: true}},
		"no instances":   {opts: commands.TeardownOptions{Force: true, Skip: []string{"instance"}}},
		"a dry run":      {opts: commands.TeardownOptions{DryRun: true}},
	} {
		t.Run(name, func(t *testing.T) {
			compute := &nukeCompute{instances: append(directorCluster(), strayGuest())}

			var err error

			shown := answering(t, "y\n", func() {
				err = ownerManager(t, compute, tc.opts).Execute(context.Background())
			})

			if errors.Is(err, commands.ErrTeardownStranded) != tc.stops || (!tc.stops && err != nil) {
				t.Errorf("err = %v, want a stop: %v", err, tc.stops)
			}

			slices.Sort(compute.deleted)

			if !slices.Equal(compute.deleted, tc.deleted) {
				t.Errorf("deleted %v, want %v", compute.deleted, tc.deleted)
			}

			if tc.stops && strings.Contains(shown, "Continue?") {
				t.Errorf("it asked before it stopped:\n%s", shown)
			}
		})
	}
}

//nolint:paralleltest // it swaps standard input and output
func TestAGuestWithoutADeploymentIsLeftAndStopsANuke(t *testing.T) {
	orphan := &cpi.Instance{
		ID: "105", Name: "lab-orphan", Tags: map[string]string{"director--lab-ocf-bosh": ""}, AvailabilityZone: "node-a",
	}
	whole := append(directorCluster(), orphan)
	all := []string{"101", "102", "103", "104"}

	for name, tc := range map[string]struct {
		opts    commands.TeardownOptions
		cluster []*cpi.Instance
		answer  string
		errs    bool
		deleted []string
	}{
		// The rest of the run goes on, and it ends with an error.
		"forced":           {opts: commands.TeardownOptions{Force: true}, errs: true, deleted: all},
		"confirmed by yes": {answer: "y\n", errs: true, deleted: all},
		"servers only":     {opts: commands.TeardownOptions{Force: true, Servers: true}, errs: true, deleted: all},
		"nothing else left": {
			opts: commands.TeardownOptions{Force: true}, cluster: []*cpi.Instance{orphan}, errs: true,
		},
		"nothing else left, not forced": {cluster: []*cpi.Instance{orphan}, errs: true},
		"a nuke":                        {opts: commands.TeardownOptions{Force: true, Nuke: true}, errs: true},
		"dry run":                       {opts: commands.TeardownOptions{DryRun: true}},
		"volumes only":                  {opts: commands.TeardownOptions{Force: true, Volumes: true}},
		"bastion only":                  {opts: commands.TeardownOptions{Force: true, Bastion: true}, deleted: []string{"101"}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := tc.cluster
			if cluster == nil {
				cluster = whole
			}

			compute := &nukeCompute{instances: slices.Clone(cluster)}

			var err error

			shown := answering(t, tc.answer, func() {
				err = ownerManager(t, compute, tc.opts).Execute(context.Background())
			})

			if tc.errs {
				if !errors.Is(err, commands.ErrTeardownNoDeployment) || !strings.Contains(err.Error(), "ID 105") {
					t.Errorf("err = %v, want one that names guest 105", err)
				}
			} else if err != nil {
				t.Errorf("err = %v, want none", err)
			}

			slices.Sort(compute.deleted)

			if !slices.Equal(compute.deleted, tc.deleted) {
				t.Errorf("deleted %v, want %v", compute.deleted, tc.deleted)
			}

			if err != nil && len(tc.deleted) > 0 && strings.Contains(err.Error(), "nothing was deleted") {
				t.Errorf("err = %v, but guests were deleted", err)
			}

			if strings.Contains(shown, "delete 0 resources") {
				t.Errorf("it asked about deleting nothing:\n%s", shown)
			}

			_, section, found := strings.Cut(shown, "no deployment")
			if tc.opts.DryRun && (!found || !strings.Contains(section, "lab-orphan")) {
				t.Errorf("the plan doesn't name the guest:\n%s", shown)
			}
		})
	}
}

// A holder stays, and the bloc's own teardown says that it is there.
func TestNukeNamesTheBlocsDiskHolderAndLeavesIt(t *testing.T) {
	compute := &nukeCompute{instances: append(directorCluster(),
		&cpi.Instance{ID: "9100", Name: "ocfpkeep-lab", AvailabilityZone: "node-a", Tags: map[string]string{
			"ocfp-disk-holder": "", "ocfp-keeps--lab": "",
		}},
		&cpi.Instance{ID: "9200", Name: "ocfpkeep-lab-two", AvailabilityZone: "node-a", Tags: map[string]string{
			"ocfp-disk-holder": "", "ocfp-keeps--lab-two": "",
		}},
	)}

	var err error

	shown := answering(t, "", func() {
		err = ownerManager(t, compute, commands.TeardownOptions{Force: true, Nuke: true}).Execute(context.Background())
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if slices.Contains(compute.deleted, "9100") || slices.Contains(compute.deleted, "9200") {
		t.Errorf("deleted %v", compute.deleted)
	}

	if !strings.Contains(shown, "ocfpkeep-lab (ID 9100") || strings.Contains(shown, "9200") {
		t.Errorf("want the bloc's own holder named and no other:\n%s", shown)
	}
}
