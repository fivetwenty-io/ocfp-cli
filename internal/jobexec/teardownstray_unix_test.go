//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// strayed makes the request name dep on director as the stray to delete.
func (f *tdFake) strayed(dep, director string) {
	f.t.stray = func() (string, string) { return dep, director }
}

// strayDeletes are the delete-deployment calls genesis got.
func (f *tdFake) strayDeletes(t *testing.T) []string {
	t.Helper()

	var out []string

	for _, c := range f.calls(t) {
		if strings.Contains(c, " delete-deployment") {
			out = append(out, c)
		}
	}

	return out
}

// planLogs runs the plan and returns its log.
func (f *tdFake) planLogs(t *testing.T) string {
	t.Helper()

	code, got := runTD(t, f, teardownDeploy.plan)
	if code != 0 {
		t.Fatalf("plan = %d, %q, %q", code, got.steps(), got.finished(tdStepInventory).Message)
	}

	return strings.Join(got.logs, "\n")
}

func TestTeardownStrayIsRegisteredAndItsEnvPasses(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbTeardownStray]
	if !ok || v.cancelBudget != tdBudget || v.run == nil {
		t.Errorf("verb %s = %+v, %v; want it registered with the teardown budget", verbTeardownStray, v, ok)
	}

	got := passedEnv(map[string]string{envTeardownStray: "hand-made", envTeardownStrayDirector: "mgmt", "PATH": "/evil"})
	if want := []string{envTeardownStray + "=hand-made", envTeardownStrayDirector + "=mgmt"}; !slices.Equal(got, want) {
		t.Fatalf("passedEnv = %q, want %q", got, want)
	}
}

func TestTeardownStrayDeletesAMgmtStrayAndUnblocksTheUnwind(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownSweepDirectors)
	f.write(t, "deps-mgmt", lines(append(f.deps(t, "mgmt"), "hand-made")...))

	if logs := f.planLogs(t); !strings.Contains(logs, "teardown.stray: would delete hand-made on the mgmt director") {
		t.Fatalf("the plan does not offer the stray:\n%s", logs)
	}

	code, got := runTD(t, f, teardownDeploy.sweepDirectors)
	if code == 0 || refusedWith(got) != codeTeardownOrder {
		t.Fatalf("sweep-directors with a stray = %d, %q, want %s", code, got.steps(), codeTeardownOrder)
	}

	f.strayed("hand-made", tdStrayMgmt)

	code, got = runTD(t, f, teardownDeploy.strayVerb)
	if code != 0 {
		t.Fatalf("stray = %d, %q, %q", code, got.steps(), got.logs)
	}

	if want := []string{"render", "preflight", tdStepDeleteStray, tdStepVerify}; !slices.Equal(stepNames(got), want) {
		t.Errorf("steps = %q, want %q", stepNames(got), want)
	}

	if slices.Contains(f.deps(t, "mgmt"), "hand-made") {
		t.Error("the mgmt director still lists the stray")
	}

	if got := f.strayDeletes(t); !slices.Equal(got, []string{tdMgmt + " bosh -n --deployment=hand-made delete-deployment @bosh"}) {
		t.Errorf("deletes = %q", got)
	}

	if logs := f.planLogs(t); strings.Contains(logs, "hand-made") {
		t.Errorf("the plan still names the stray:\n%s", logs)
	}

	code, got = runTD(t, f, teardownDeploy.sweepDirectors)
	if code != 0 {
		t.Fatalf("sweep-directors after the stray went = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
	}
}

func TestTeardownStrayDeletesAnOCFStrayBlacksmithDoesNotIndex(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownBlacksmith)
	f.write(t, "deps-ocf", lines(append(f.deps(t, "ocf"), "hand-made")...))

	logs := f.planLogs(t)
	if !strings.Contains(logs, "teardown.stray: would delete hand-made on the OCF director") {
		t.Fatalf("the plan does not offer the stray:\n%s", logs)
	}

	if strings.Contains(logs, "teardown.stray: would delete "+tdBrokerDep) {
		t.Errorf("the plan offers a deployment Blacksmith's index names:\n%s", logs)
	}

	code, got := runTD(t, f, teardownDeploy.blacksmith)
	if code == 0 || refusedWith(got) != codeTeardownInstanceDeleteFailed {
		t.Fatalf("blacksmith with a stray = %d, %q, want %s", code, got.steps(), codeTeardownInstanceDeleteFailed)
	}

	if msg := got.finished(tdStepDeleteInstances).Message; !strings.Contains(msg, verbTeardownStray) {
		t.Errorf("the refusal does not name %s: %q", verbTeardownStray, msg)
	}

	f.strayed("hand-made", tdStrayOCF)

	code, got = runTD(t, f, teardownDeploy.strayVerb)
	if code != 0 {
		t.Fatalf("stray = %d, %q, %q", code, got.steps(), got.logs)
	}

	if got := f.strayDeletes(t); !slices.Equal(got, []string{tdOCF + " bosh --self -n --deployment=hand-made delete-deployment @bosh"}) {
		t.Errorf("deletes = %q", got)
	}

	code, got = runTD(t, f, teardownDeploy.blacksmith)
	if code != 0 {
		t.Fatalf("blacksmith after the stray went = %d, %q, %q", code, got.steps(), got.logs)
	}
}

func TestTeardownStrayRefusesAnythingThePlanDoesNotNameAStray(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name, dep, director, code string
	}{
		{"no deployment", "", tdStrayMgmt, codeTeardownStrayInvalid},
		{"a bad name", "hand made;rm", tdStrayMgmt, codeTeardownStrayInvalid},
		{"a bad director", "hand-made", "vault", codeTeardownStrayInvalid},
		{"no director", "hand-made", "", codeTeardownStrayInvalid},
		{"absent", "absent", tdStrayMgmt, codeTeardownStrayNotListed},
		{"on the other director", "hand-made-ocf", tdStrayMgmt, codeTeardownStrayNotListed},
		{"the mgmt vault", tdOpenbao, tdStrayMgmt, codeTeardownStrayOwned},
		{"a mgmt service", tdMgmt + "-shield", tdStrayMgmt, codeTeardownStrayOwned},
		{"CF", tdOCF + "-cf", tdStrayOCF, codeTeardownStrayOwned},
		{"Blacksmith", tdOCF + "-blacksmith", tdStrayOCF, codeTeardownStrayOwned},
		{"a Blacksmith instance", tdBrokerDep, tdStrayOCF, codeTeardownStrayOwned},
		{"the OCF director", tdOCFBosh, tdStrayMgmt, codeTeardownStrayDirector},
		{"the mgmt env", tdMgmt, tdStrayMgmt, codeTeardownStrayDirector},
		{"another director", "other-bosh", tdStrayMgmt, codeTeardownStrayDirector},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := tdFakeWith(t)
			f.write(t, "deps-mgmt", lines(append(f.deps(t, "mgmt"), "other-bosh", tdMgmt)...))
			f.write(t, "deps-ocf", lines(append(f.deps(t, "ocf"), "hand-made-ocf")...))
			f.write(t, "directors-mgmt", lines("other-bosh"))
			f.strayed(c.dep, c.director)

			mgmt, ocf := f.deps(t, "mgmt"), f.deps(t, "ocf")

			code, got := runTD(t, f, teardownDeploy.strayVerb)
			if code == 0 || refusedWith(got) != c.code {
				t.Fatalf("stray %q on %q = %d, %q, want %s", c.dep, c.director, code, got.steps(), c.code)
			}

			if d := f.strayDeletes(t); len(d) != 0 {
				t.Errorf("the refused run deleted %q", d)
			}

			if !slices.Equal(f.deps(t, "mgmt"), mgmt) || !slices.Equal(f.deps(t, "ocf"), ocf) {
				t.Error("a director lists something else after the refused run")
			}
		})
	}
}

func TestTeardownStrayPlanOffersNoDirector(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.write(t, "deps-mgmt", lines(append(f.deps(t, "mgmt"), "other-bosh", "hand-made")...))
	f.write(t, "directors-mgmt", lines("other-bosh"))

	logs := f.planLogs(t)
	if !strings.Contains(logs, "teardown.stray: would delete hand-made on the mgmt director") {
		t.Errorf("the plan does not offer the stray:\n%s", logs)
	}

	if strings.Contains(logs, "teardown.stray: would delete other-bosh") {
		t.Errorf("the plan offers a director:\n%s", logs)
	}
}

func TestTeardownStrayDryRunChangesNothing(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.write(t, "deps-mgmt", lines(append(f.deps(t, "mgmt"), "hand-made")...))
	f.strayed("hand-made", tdStrayMgmt)
	f.dry = true

	code, got := runTD(t, f, teardownDeploy.strayVerb)
	if code != 0 {
		t.Fatalf("stray = %d, %q, %q", code, got.steps(), got.logs)
	}

	if msg := got.finished(tdStepDeleteStray).Message; !strings.Contains(msg, "dry run: would delete hand-made on the mgmt director") {
		t.Errorf("the delete says %q", msg)
	}

	if !slices.Contains(f.deps(t, "mgmt"), "hand-made") || len(f.strayDeletes(t)) != 0 {
		t.Error("the dry run deleted the stray")
	}
}

func TestTeardownStrayTakesTheLockAndChecksTheDelete(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.write(t, "deps-mgmt", lines(append(f.deps(t, "mgmt"), "hand-made")...))
	f.strayed("hand-made", tdStrayMgmt)

	dir := filepath.Join(f.state, tdState, testBlocBloc)
	must(t, os.MkdirAll(dir, 0o700))

	held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own lock
	must(t, err)
	must(t, lockOut(held))

	code, got := runTD(t, f, teardownDeploy.strayVerb)
	if code == 0 || refusedWith(got) != codeTeardownBusy {
		t.Fatalf("stray under a held lock = %d, %q, want %s", code, got.steps(), codeTeardownBusy)
	}

	must(t, held.Close())

	g := tdFakeWith(t)
	g.write(t, "deps-mgmt", lines(append(g.deps(t, "mgmt"), "hand-made")...))
	g.write(t, "stuck-hand-made", "")
	g.strayed("hand-made", tdStrayMgmt)

	code, got = runTD(t, g, teardownDeploy.strayVerb)
	if code == 0 || refusedWith(got) != codeTeardownStrayDeleteFailed {
		t.Fatalf("a stray that stays = %d, %q, want %s", code, got.steps(), codeTeardownStrayDeleteFailed)
	}
}

func TestTeardownStrayReachesTheMgmtDirectorThroughTheRescue(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.write(t, "deps-mgmt", lines(append(f.deps(t, "mgmt"), "hand-made")...))
	f.write(t, "down-ocf", "")
	f.strayed("hand-made", tdStrayMgmt)

	code, got := runTD(t, f.tdFake, teardownDeploy.strayVerb)
	if code != 0 {
		t.Fatalf("stray = %d, %q, %q", code, got.steps(), got.logs)
	}

	if !slices.Contains(f.boshCalls(t), "-n --deployment=hand-made delete-deployment @"+testBlocBloc+" creds=set") {
		t.Errorf("bosh calls = %q", f.boshCalls(t))
	}

	if slices.Contains(f.deps(t, "mgmt"), "hand-made") {
		t.Error("the mgmt director still lists the stray")
	}
}

// stepNames are the steps of r that started, in order.
func stepNames(r mgmtRecords) []string {
	var out []string

	for _, s := range r.steps() {
		if kind, rest, ok := strings.Cut(s, " "); ok && strings.HasSuffix(kind, "started") {
			out = append(out, rest)
		}
	}

	return out
}
