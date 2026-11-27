//go:build unix

package jobexec

import (
	"slices"
	"testing"
	"time"
)

func TestGenesisDiffIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbGenesisDiff]
	if !ok {
		t.Fatalf("the verb table lacks %s", verbGenesisDiff)
	}

	if v.cancelBudget != 60*time.Second || v.run == nil {
		t.Errorf("%s has the cancel budget %s, want 60s, and a run function", verbGenesisDiff, v.cancelBudget)
	}

	if len(verbErrs) != 0 {
		t.Errorf("the table refused registrations: %v", verbErrs)
	}
}

func TestGenesisDiffRunsTheExactCommand(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDiff, genesisDiffArgs(), "lab-a", map[string][]string{"ocf": {"lab-a"}})
	j, buf := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	if got, want := f.recorded(t, "args"), []string{"lab-a", "deploy", "--dry-run", "--yes", "--redact"}; !slices.Equal(got, want) {
		t.Fatalf("genesis ran with %q, want %q", got, want)
	}

	got := outputOf(t, buf)
	if got[0] != "step_started genesis.diff " || got[len(got)-1] != "step_finished genesis.diff succeeded" {
		t.Errorf("records %q do not open and close the genesis.diff step", got)
	}
}

// A request for genesis.diff runs in a verb process of its own and runs a
// Genesis dry run of the environment it names.
func TestGenesisDiffRunsThroughTheVerbProcess(t *testing.T) {
	t.Parallel()

	g := startGenesisVerb(t, verbGenesisDiff, map[string]string{envGenesisEnv: "lab-m"}, map[string][]string{"ocf": {"lab-a"}, "mgmt": {"lab-m"}})

	code, lines := g.wait(t)
	if code != 0 {
		t.Fatalf("the verb exited %d:\n%q", code, lines)
	}

	if got, want := g.recorded(t, "args"), []string{"lab-m", "deploy", "--dry-run", "--yes", "--redact"}; !slices.Equal(got, want) {
		t.Errorf("genesis ran with %q, want %q", got, want)
	}

	if !slices.Contains(lines, "stdout: lab-m deploy in mgmt") {
		t.Errorf("the verb logged %q, without genesis's output", lines)
	}
}

// Without an environment, genesis.diff refuses rather than act on every
// environment the way genesis.info may.
func TestGenesisDiffRefusesWithoutAnEnvironment(t *testing.T) {
	t.Parallel()

	g := startGenesisVerb(t, verbGenesisDiff, map[string]string{}, map[string][]string{"ocf": {"lab-a"}})

	code, lines := g.wait(t)
	if code != 1 {
		t.Errorf("the verb exited %d, want 1", code)
	}

	if len(lines) != 1 || lines[0] != "stderr: genesis.diff needs the environment to act on in "+envGenesisEnv+", and the request named none" {
		t.Errorf("the verb logged %q, want the one refusal", lines)
	}

	if (genesisFake{out: g.out}).ran(t) {
		t.Error("genesis ran")
	}
}
