package commands_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// ownerCluster is a cluster bloc "lab" shares. Only 101 carries its mark.
func ownerCluster() []*cpi.Instance {
	tagged := func(id, name string, tags ...string) *cpi.Instance {
		marks := map[string]string{}
		for _, tag := range tags {
			marks[tag] = ""
		}

		return &cpi.Instance{ID: id, Name: name, Tags: marks, AvailabilityZone: "node-a"}
	}

	return []*cpi.Instance{
		tagged("101", "lab-bastion", "bloc--lab"),
		tagged("102", "lab-mgmt-bosh-bosh-0", "job--bosh"),
		tagged("201", "lab-two-bastion", "bloc--lab-two"),
		tagged("202", "lab-two-mgmt-bosh-bosh-0"),
		tagged("301", "lab-db", "bloc--other"),
		tagged("302", "lab-cache", "bloc--lab", "bloc--other"),
		tagged("401", "lab-red-worker"),
	}
}

func ownerManager(t *testing.T, compute cpi.ComputeManager, opts commands.TeardownOptions) *commands.TeardownManager {
	t.Helper()

	opts.BlocName = "lab"
	opts.KnownBlocs = []string{"lab", "lab-red"}

	return newNukeManager(t, &ownerProvider{compute: compute}, &opts)
}

// ownerProvider is a nukeProvider whose compute manager a test can replace.
type ownerProvider struct {
	fakeProviderCreds
	compute cpi.ComputeManager
}

//nolint:ireturn
func (p *ownerProvider) ComputeManager() cpi.ComputeManager { return p.compute }

//nolint:ireturn
func (p *ownerProvider) StorageManager() cpi.StorageManager { return &nukeStorage{} }

// --force deletes what is proven the bloc's and leaves the rest. A nuke stops
// before its first deletion, so that the bastion isn't gone first.
func TestForcedTeardownLeavesGuestsCountedOnlyByName(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		opts    commands.TeardownOptions
		deleted []string
	}{
		"force": {commands.TeardownOptions{Force: true}, []string{"101"}},
		"nuke":  {commands.TeardownOptions{Force: true, Nuke: true}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			compute := &nukeCompute{instances: ownerCluster()}
			err := ownerManager(t, compute, tc.opts).Execute(context.Background())

			if !slices.Equal(compute.deleted, tc.deleted) {
				t.Errorf("deleted %v, want %v", compute.deleted, tc.deleted)
			}

			if !errors.Is(err, commands.ErrTeardownLeftByName) {
				t.Fatalf("err = %v, want ErrTeardownLeftByName", err)
			}

			for _, want := range []string{"lab-mgmt-bosh-bosh-0", "ID 102", "node-a"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q, want it to name %q", err, want)
				}
			}

			for _, other := range []string{"lab-two", "lab-db", "lab-cache", "lab-red"} {
				if strings.Contains(err.Error(), other) {
					t.Errorf("err = %q, want nothing of another bloc in it (%s)", err, other)
				}
			}
		})
	}
}

// With nothing else to delete, a guest left by --force still ends the run.
func TestForcedTeardownWithOnlyNamedGuestsFails(t *testing.T) {
	t.Parallel()

	compute := &nukeCompute{instances: ownerCluster()[1:2]}

	err := ownerManager(t, compute, commands.TeardownOptions{Force: true}).Execute(context.Background())
	if !errors.Is(err, commands.ErrTeardownLeftByName) || len(compute.deleted) != 0 {
		t.Errorf("err = %v, deleted %v; want ErrTeardownLeftByName and nothing deleted", err, compute.deleted)
	}
}

// answering runs run with answer on standard input and returns what it wrote
// to standard output. The tests that use it don't run in parallel.
func answering(t *testing.T, answer string, run func()) string {
	t.Helper()

	in, err := os.CreateTemp(t.TempDir(), "in")
	if err != nil {
		t.Fatal(err)
	}

	if _, err = in.WriteString(answer); err != nil {
		t.Fatal(err)
	}

	if _, err = in.Seek(0, 0); err != nil {
		t.Fatal(err)
	}

	out, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}

	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = in, out

	defer func() { os.Stdin, os.Stdout = stdin, stdout }()

	run()

	written, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}

	return string(written)
}

//nolint:paralleltest // it swaps standard input and output
func TestTeardownQuestionListsGuestsCountedOnlyByName(t *testing.T) {
	compute := &nukeCompute{instances: ownerCluster()}
	manager := ownerManager(t, compute, commands.TeardownOptions{})

	var err error

	shown := answering(t, "y\n", func() { err = manager.Execute(context.Background()) })
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	slices.Sort(compute.deleted)

	if !slices.Equal(compute.deleted, []string{"101", "102"}) {
		t.Errorf("deleted %v, want 101 and 102", compute.deleted)
	}

	_, apart, found := strings.Cut(shown, "Counted only by name")
	if !found {
		t.Fatalf("the plan has no part for guests counted only by name:\n%s", shown)
	}

	for _, want := range []string{"102", "lab-mgmt-bosh-bosh-0", "node-a"} {
		if !strings.Contains(apart, want) {
			t.Errorf("that part doesn't name %q:\n%s", want, apart)
		}
	}
}

// changedCompute lists the cluster as it was, and reads one guest as it is now.
type changedCompute struct {
	*nukeCompute
	now map[string]*cpi.Instance
}

func (c changedCompute) GetInstance(ctx context.Context, id string) (*cpi.Instance, error) {
	if instance, ok := c.now[id]; ok {
		return instance, nil
	}

	return c.nukeCompute.GetInstance(ctx, id)
}

// A guest is read again before it is deleted, because its VMID can have been
// given to another bloc's guest since the listing.
func TestTeardownReadsAGuestAgainBeforeDeletingIt(t *testing.T) {
	t.Parallel()

	for name, now := range map[string]*cpi.Instance{
		"tagged for another bloc": {ID: "101", Name: "lab-bastion", Tags: map[string]string{"bloc--other": ""}},
		"its mark is gone":        {ID: "101", Name: "lab-bastion"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			compute := &nukeCompute{instances: ownerCluster()[:1]}
			manager := ownerManager(t, changedCompute{compute, map[string]*cpi.Instance{"101": now}},
				commands.TeardownOptions{Force: true})

			err := manager.Execute(context.Background())
			if len(compute.deleted) != 0 || !errors.Is(err, commands.ErrTeardownIncomplete) {
				t.Errorf("err = %v, deleted %v; want ErrTeardownIncomplete and nothing deleted", err, compute.deleted)
			}
		})
	}
}

func TestTeardownRefusesTwoBlocNamesWithOneMark(t *testing.T) {
	t.Parallel()

	compute := &nukeCompute{instances: ownerCluster()}
	opts := commands.TeardownOptions{BlocName: "lab", KnownBlocs: []string{"a b", "a_b"}, Force: true, Nuke: true}

	err := newNukeManager(t, &ownerProvider{compute: compute}, &opts).Execute(context.Background())
	if err == nil || len(compute.deleted) != 0 {
		t.Errorf("err = %v, deleted %v; want a refusal and nothing deleted", err, compute.deleted)
	}
}

// A run that wouldn't delete instances doesn't fail over the ones it left.
func TestForcedTeardownWithoutInstancesDoesNotNameThem(t *testing.T) {
	t.Parallel()

	for name, opts := range map[string]commands.TeardownOptions{
		"skipped":   {Force: true, Nuke: true, Skip: []string{"instance"}},
		"selective": {Force: true, Volumes: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			compute := &nukeCompute{instances: ownerCluster()}
			if err := ownerManager(t, compute, opts).Execute(context.Background()); err != nil {
				t.Errorf("Execute: %v", err)
			}
		})
	}
}
