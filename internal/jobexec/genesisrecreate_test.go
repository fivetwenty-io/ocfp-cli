//go:build unix

package jobexec

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGenesisDeployRecreateIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbGenesisDeployRecreate]
	if !ok {
		t.Fatalf("the verb table lacks %s", verbGenesisDeployRecreate)
	}

	if v.cancelBudget != 60*time.Second || v.run == nil {
		t.Errorf("%s has the cancel budget %s, want 60s, and a run function", verbGenesisDeployRecreate, v.cancelBudget)
	}
}

// Each mode is one switch of a plain deploy, run in the repository of the
// deployment, and genesis gets nothing of the request.
func TestGenesisDeployRecreateRunsTheModesCommand(t *testing.T) {
	t.Parallel()

	for mode, want := range map[string][]string{
		"recreate": {"lab-mgmt", "deploy", "--yes", "--redact", "--recreate"},
		"fix":      {"lab-mgmt", "deploy", "--yes", "--redact", "--fix"},
	} {
		g := startGenesisVerb(t, verbGenesisDeployRecreate, map[string]string{
			envGenesisEnv: "lab-mgmt", envGenesisDeployment: "lab-mgmt-cf", envGenesisDeployMode: mode,
		}, blocRepos())

		code, lines := g.wait(t)
		if code != 0 || !slices.Contains(lines, "stdout: lab-mgmt deploy in cf") {
			t.Errorf("%s exited %d:\n%q", mode, code, lines)

			continue
		}

		if got := g.recorded(t, "args"); !slices.Equal(got, want) {
			t.Errorf("%s ran genesis with %q, want %q", mode, got, want)
		}

		if slices.ContainsFunc(g.recorded(t, "env"), func(kv string) bool { return strings.HasPrefix(kv, "OCFP_GENESIS_") }) {
			t.Errorf("%s gave genesis a value of the request", mode)
		}
	}
}

// The verb never falls back to a plain deploy, and it never guesses the
// deployment, so a request without either value is refused.
func TestGenesisDeployRecreateRefusesWhatItCannotRun(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ name, mode, deployment, want string }{
		{"no mode", "", "lab-mgmt-cf", "neither recreate nor fix"},
		{"both modes", "recreate,fix", "lab-mgmt-cf", "neither recreate nor fix"},
		{"a switch", "--recreate-persistent-disks", "lab-mgmt-cf", "neither recreate nor fix"},
		{"no deployment", "recreate", "", "names no deployment"},
		{"another environment's deployment", "fix", "lab-ocf-cf", "names no deployment"},
	} {
		env := map[string]string{envGenesisEnv: "lab-mgmt", envGenesisDeployMode: c.mode}
		if c.deployment != "" {
			env[envGenesisDeployment] = c.deployment
		}

		// Only one repository holds the environment, so a plain deploy
		// that names no deployment would run.
		g := startGenesisVerb(t, verbGenesisDeployRecreate, env, map[string][]string{"cf": {"lab-mgmt"}})

		code, lines := g.wait(t)
		said := strings.Join(lines, "\n")

		if code != 1 || !strings.Contains(said, c.want) || (genesisFake{out: g.out}).ran(t) {
			t.Errorf("%s: exited %d with %q, want 1, %q, and no genesis", c.name, code, lines, c.want)
		}

		if c.mode != "" && strings.Contains(said, c.mode) && c.want == "neither recreate nor fix" {
			t.Errorf("%s: the refusal writes out the mode", c.name)
		}
	}
}

// BOSH's own refusal of a deploy, and the cancel of its task, have the codes
// that an operation's have.
func TestGenesisDeploysGiveBOSHsRefusalItsCode(t *testing.T) {
	for _, c := range []struct{ verb, number, message, want string }{
		{verbGenesisDeploy, "10001", "Task 42 cancelled", codeBOSHTaskCanceled},
		{verbGenesisDeploy, "100", "Failed to acquire lock for lock:deployment:lab-mgmt-cf", codeBOSHBusy},
		{verbGenesisDeployRecreate, "10001", "Task 42 cancelled", codeBOSHTaskCanceled},
		{verbGenesisDeployRecreate, "100", "Failed to acquire lock for lock:deployment:lab-mgmt-cf", codeBOSHBusy},
	} {
		answerBOSH(t, map[string][2]string{"deploy": {taskFailed, "1"}, "task": {taskEvents(c.number, c.message), "1"}})

		g := startGenesisVerb(t, c.verb, map[string]string{
			envGenesisEnv: "lab-mgmt", envGenesisDeployment: "lab-mgmt-cf", envGenesisDeployMode: "recreate",
		}, blocRepos())

		code, lines := g.wait(t)
		if code != 1 || !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "stderr: "+c.want+": ") }) {
			t.Errorf("%s exited %d with %q, want 1 and %s", c.verb, code, lines, c.want)
		}

		if asked := g.recorded(t, "asked"); !slices.Contains(asked, "lab-mgmt bosh --parent task --event 42") {
			t.Errorf("%s asked %q, want the task's events", c.verb, asked)
		}
	}
}

// No director manages the management director's own deployment, so Genesis
// has nothing to repair its VM with. A recreate of it runs.
func TestGenesisDeployRecreateRefusesAFixOfTheManagementDirector(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		env, mode string
		refused   bool
	}{
		{"lab-mgmt", "fix", true},
		{"lab-mgmt", "recreate", false},
		{"lab-ocf", "fix", false},
	} {
		g := startGenesisVerb(t, verbGenesisDeployRecreate, map[string]string{
			envGenesisEnv: c.env, envGenesisDeployment: c.env + "-bosh", envGenesisDeployMode: c.mode,
		}, map[string][]string{"bosh": {"lab-mgmt", "lab-ocf"}})

		code, lines := g.wait(t)
		said := slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "stderr: "+codeBOSHNoFix+": ") })

		if said != c.refused || (code == 1) != c.refused || (genesisFake{out: g.out}).ran(t) == c.refused {
			t.Errorf("%s of %s exited %d with %q, want it refused: %t", c.mode, c.env, code, lines, c.refused)
		}
	}
}
