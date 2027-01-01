//go:build unix

package jobexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

const (
	testInstall      = "11111111-2222-3333-4444-555555555555"
	testOtherInstall = "99999999-8888-7777-6666-555555555555"
	testHidden       = "not-for-a-message"
)

// createEnvProc is bosh running verb from the state file of env.
func createEnvProc(pid int, verb, env string) mgmtProc {
	return mgmtProc{pid: pid, args: []string{
		"/usr/local/bin/bosh", "-n", verb, "--state", "/d/bosh/.genesis/deploy-cache/" + env + "/" + env + "-state.json",
		"-v", "password=" + testHidden, "/tmp/m.yml",
	}}
}

// cpiProc is the CPI of the installation named id.
func cpiProc(pid int, id string) mgmtProc {
	base := "/home/ocfp/.bosh/installations/" + id

	return mgmtProc{pid: pid, args: []string{base + "/packages/pve_cpi/bin/cpi", "--config", base + "/jobs/cpi/config/cpi.json"}}
}

// wantBoshRunning fails unless err is the refusal with code that names kind
// and pid, and nothing of the command line.
func wantBoshRunning(t *testing.T, err error, code, kind, pid string) {
	t.Helper()

	var r *mgmtenv.Refusal
	if !errors.As(err, &r) || r.Code != code {
		t.Fatalf("err = %v, want a refusal %s", err, code)
	}

	for _, part := range []string{kind, "process " + pid, "wait until it has ended"} {
		if !strings.Contains(r.Reason, part) {
			t.Errorf("the refusal %q lacks %q", r.Reason, part)
		}
	}

	for _, part := range []string{testHidden, "--state", "cpi.json"} {
		if strings.Contains(r.Reason, part) {
			t.Errorf("the refusal %q holds part of a command line", r.Reason)
		}
	}
}

func TestPreflightRefusesWhileACreateEnvOfTheEnvRuns(t *testing.T) {
	t.Parallel()

	for verb, kind := range map[string]string{"create-env": "bosh create-env", "delete-env": "bosh delete-env"} {
		p, probed := preflightAt(t)
		p.boshProcs = func() ([]mgmtProc, error) { return []mgmtProc{createEnvProc(4242, verb, testMgmtEnv)}, nil }

		_, err := p.plan(t.Context())
		wantBoshRunning(t, err, mgmtenv.CodeEnvBusy, kind, "4242")

		if len(*probed) != 0 {
			t.Errorf("the run went on to dial %q", *probed)
		}
	}
}

func TestPreflightRefusesWhileTheCPIOfTheEnvRuns(t *testing.T) {
	t.Parallel()

	state := `{"installation_id":"` + testInstall + `"}`

	for name, file := range map[string]func(p mgmtPreflight) string{
		"the deploy cache": func(p mgmtPreflight) string { return filepath.Join(p.paths.cache(), p.paths.stateName()) },
		"the manifests":    func(p mgmtPreflight) string { return p.paths.manifestStates()[0] },
		"an attempt":       func(p mgmtPreflight) string { return filepath.Join(p.paths.state, "attempt-1", p.paths.stateName()) },
	} {
		p, _ := preflightAt(t)
		put(t, file(p), state, 0)
		p.boshProcs = func() ([]mgmtProc, error) { return []mgmtProc{cpiProc(4343, testInstall)}, nil }

		t.Log(name)

		_, err := p.plan(t.Context())
		wantBoshRunning(t, err, mgmtenv.CodeEnvBusy, "CPI", "4343")
	}
}

func TestPreflightPassesWhatIsNotThisEnvs(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	put(t, filepath.Join(p.paths.state, "attempt-1", p.paths.stateName()), `{"installation_id":"`+testInstall+`"}`, 0)

	own := createEnvProc(p.self, "create-env", testMgmtEnv)
	procs := []mgmtProc{
		own,
		createEnvProc(4242, "create-env", "other-"+testMgmtEnv),
		createEnvProc(4243, "delete-env", "other-mgmt"),
		cpiProc(4343, testOtherInstall),
		{pid: 4444, args: []string{"vim", "/d/" + testMgmtEnv + "-state.json"}},
		{pid: 4545, args: []string{"sh", "-c", "bosh create-env --state " + testMgmtEnv + "-state.json"}},
		createEnvProc(4646, "create-env", testMgmtEnv),
	}
	p.aside = func(pid int) bool { return pid == 4646 }
	p.boshProcs = func() ([]mgmtProc, error) { return procs, nil }

	_, err := p.plan(t.Context())
	if err != nil {
		t.Fatalf("plan = %v, want it to pass over %d processes that are not the env's", err, len(procs))
	}
}

// wantUnchecked fails unless err says that the check could not be made, as a
// plain error, since a busy code would tell people to wait for nothing.
func wantUnchecked(t *testing.T, err error, parts ...string) {
	t.Helper()

	var r *mgmtenv.Refusal
	if err == nil || errors.As(err, &r) {
		t.Fatalf("err = %v, want a plain error that it could not check", err)
	}

	for _, part := range append([]string{"could not check"}, parts...) {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the error %q lacks %q", err, part)
		}
	}
}

func TestPreflightFailsWhenItCannotCheck(t *testing.T) {
	t.Parallel()

	for name, list := range map[string]func() ([]mgmtProc, error){
		"a list that fails": func() ([]mgmtProc, error) { return nil, os.ErrPermission },
		"no list":           nil,
	} {
		p, probed := preflightAt(t)
		p.boshProcs = list

		t.Log(name)

		_, err := p.plan(t.Context())
		wantUnchecked(t, err)

		if len(*probed) != 0 {
			t.Errorf("the run went on to dial %q", *probed)
		}
	}
}

// brokenStates are the ways a state file that is there can fail to say which
// installation it records.
var brokenStates = map[string]func(t *testing.T, file string){
	"cut short": func(t *testing.T, file string) { put(t, file, `{"installation_id":"`+testInstall, 0) },
	"empty":     func(t *testing.T, file string) { put(t, file, "", 0) },
	"a directory": func(t *testing.T, file string) {
		t.Helper()
		must(t, os.MkdirAll(file, 0o700))
	},
}

func TestPreflightFailsOnACPIThatABrokenStateMayName(t *testing.T) {
	t.Parallel()

	for name, breakIt := range brokenStates {
		p, _ := preflightAt(t)
		file := filepath.Join(p.paths.state, "attempt-1", p.paths.stateName())
		breakIt(t, file)
		p.boshProcs = func() ([]mgmtProc, error) { return []mgmtProc{cpiProc(4343, testInstall)}, nil }

		t.Log(name)

		_, err := p.plan(t.Context())
		wantUnchecked(t, err, "process 4343", file)
	}
}

func TestPreflightPassesABrokenStateWithNoCPIRunning(t *testing.T) {
	t.Parallel()

	for name, breakIt := range brokenStates {
		p, _ := preflightAt(t)
		breakIt(t, filepath.Join(p.paths.state, "attempt-1", p.paths.stateName()))

		_, err := p.plan(t.Context())
		if err != nil {
			t.Errorf("%s: plan = %v, want an old broken attempt to pass", name, err)
		}
	}
}

// bosh saves the installation's id before it runs any CPI, so a state without
// one names no CPI, and it is not broken.
func TestPreflightPassesAStateWithNoInstallation(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	put(t, filepath.Join(p.paths.state, "attempt-1", p.paths.stateName()), `{"director_id":"d"}`, 0)
	p.boshProcs = func() ([]mgmtProc, error) { return []mgmtProc{cpiProc(4343, testOtherInstall)}, nil }

	_, err := p.plan(t.Context())
	if err != nil {
		t.Errorf("plan = %v, want it to pass over a CPI that no state can name", err)
	}
}

// A CPI that a readable state names is busy, whatever else is broken.
func TestPreflightRefusesAKnownCPIBesideABrokenState(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	put(t, filepath.Join(p.paths.state, "attempt-1", p.paths.stateName()), "", 0)
	put(t, filepath.Join(p.paths.cache(), p.paths.stateName()), `{"installation_id":"`+testInstall+`"}`, 0)
	p.boshProcs = func() ([]mgmtProc, error) {
		return []mgmtProc{cpiProc(4242, testOtherInstall), cpiProc(4343, testInstall)}, nil
	}

	_, err := p.plan(t.Context())
	wantBoshRunning(t, err, mgmtenv.CodeEnvBusy, "CPI", "4343")
}

// fakeProc makes a proc file system in which this process and each of
// cmdlines can be read.
func fakeProc(t *testing.T, cmdlines map[string]string) string {
	t.Helper()

	root := t.TempDir()
	put(t, filepath.Join(root, "self", "cmdline"), "me\x00", 0)

	for pid, cmdline := range cmdlines {
		put(t, filepath.Join(root, pid, "cmdline"), cmdline, 0)
	}

	return root
}

func TestStrictProcsPassesOverAProcessThatEnded(t *testing.T) {
	t.Parallel()

	root := fakeProc(t, map[string]string{"12": "bosh\x00create-env\x00", "14": ""})
	must(t, os.Mkdir(filepath.Join(root, "13"), 0o700))

	procs, err := strictProcs(root)
	if err != nil || len(procs) != 1 || procs[0].pid != 12 || !slices.Equal(procs[0].args, []string{"bosh", "create-env"}) {
		t.Errorf("strictProcs = %+v, %v; want process 12 alone", procs, err)
	}
}

func TestStrictProcsFailsRatherThanListLess(t *testing.T) {
	t.Parallel()

	// A directory in the place of a command line cannot be read, even by
	// root.
	unreadable := fakeProc(t, map[string]string{"12": "bosh\x00"})
	must(t, os.MkdirAll(filepath.Join(unreadable, "13", "cmdline"), 0o700))

	for name, root := range map[string]string{
		"no proc file system":   filepath.Join(t.TempDir(), "absent"),
		"an unmounted one":      t.TempDir(),
		"an unreadable process": unreadable,
	} {
		procs, err := strictProcs(root)
		if err == nil {
			t.Errorf("%s: strictProcs = %+v, want an error", name, procs)
		}
	}
}

func TestHostBoshProcsListsThisProcess(t *testing.T) {
	t.Parallel()

	procs, err := hostBoshProcs()
	if err != nil {
		t.Fatal(err)
	}

	if !slices.ContainsFunc(procs, func(p mgmtProc) bool { return p.pid == os.Getpid() }) {
		t.Errorf("hostBoshProcs lists %d processes and not this one", len(procs))
	}
}

func TestMgmtCreateRefusesWhileACreateEnvRuns(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.running = []mgmtProc{createEnvProc(4242, "create-env", testMgmtBloc+"-mgmt")}

	code, got := runMgmt(t, f)
	if code == 0 || refusedWith(got) != mgmtenv.CodeEnvBusy {
		t.Fatalf("mgmt create = %d, %q, want %s", code, got.steps(), mgmtenv.CodeEnvBusy)
	}
}

func TestMgmtCreateStartsNothingWhenItCannotCheck(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.m.boshProcs = func() ([]mgmtProc, error) { return nil, os.ErrPermission }

	code, got := runMgmt(t, f)

	last := "step_finished preflight failed"
	if code == 0 || !slices.Contains(got.steps(), last) || refusedWith(got) == mgmtenv.CodeEnvBusy {
		t.Fatalf("mgmt create = %d, %q, %q", code, got.steps(), refusedWith(got))
	}

	if msg := got.finished("preflight").Message; !strings.Contains(msg, "could not check") {
		t.Errorf("the failed step says %q", msg)
	}

	if slices.Contains(got.steps(), "step_started deploy") {
		t.Errorf("the run went on: %q", got.steps())
	}
}

func TestWriteMgmtEnvRefusesWhileACreateEnvRuns(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.running = []mgmtProc{createEnvProc(4242, "create-env", testMgmtBloc+"-mgmt")}

	_, err := f.m.writeEnv(t.Context(), testMgmtBloc, false)
	wantBoshRunning(t, err, mgmtenv.CodeEnvBusy, "bosh create-env", "4242")
}

// wantNoDeleteEnv fails when bosh deleted a director.
func wantNoDeleteEnv(t *testing.T, calls []string) {
	t.Helper()

	for _, c := range calls {
		if strings.HasPrefix(c, "delete-env") {
			t.Errorf("bosh ran beside another run: %q", c)
		}
	}
}

func TestTeardownRefusesWhileACreateEnvRuns(t *testing.T) {
	t.Parallel()

	for name, verb := range map[string]func(teardownDeploy, context.Context, Job) (int, error){
		"mgmt-bosh":           teardownDeploy.mgmtBosh,
		"mgmt-vault":          teardownDeploy.mgmtVault,
		"sweep-mgmt-director": teardownDeploy.sweepMgmtDirector,
	} {
		f := tdMgmtFakeWith(t, verbTeardownRescue)
		f.rescued(t)
		f.running = []mgmtProc{createEnvProc(4242, "delete-env", tdMgmt)}

		code, got := runTD(t, f.tdFake, verb)
		if code == 0 || refusedWith(got) != codeTeardownBusy {
			t.Errorf("%s = %d, %q, %q, want %s", name, code, got.steps(), refusedWith(got), codeTeardownBusy)
		}

		wantNoDeleteEnv(t, f.boshCalls(t))
	}
}

// A dry run changes nothing, and the plan takes no claim, so both go on
// beside another run.
func TestTeardownDryRunAndPlanPassARunningCreateEnv(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.marker(t)
	f.running = []mgmtProc{createEnvProc(4242, "delete-env", tdMgmt)}
	f.dry = true

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 {
		t.Errorf("a dry mgmt-bosh = %d, %q", code, got.steps())
	}

	f.dry = false

	code, got = runTD(t, f.tdFake, teardownDeploy.plan)
	if code != 0 {
		t.Errorf("the plan = %d, %q", code, got.steps())
	}
}

// The delete-env that the verb itself runs is listed only once the verb has
// begun it, and the verb is not held up by it.
func TestTeardownMgmtBoshNeverMatchesItsOwnDeleteEnv(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.marker(t)

	asked := 0
	f.t.boshProcs = func() ([]mgmtProc, error) {
		asked++

		for _, c := range f.boshCalls(t) {
			if strings.HasPrefix(c, "delete-env") {
				return []mgmtProc{createEnvProc(4242, "delete-env", tdMgmt)}, nil
			}
		}

		return nil, nil
	}

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 || asked != 1 {
		t.Fatalf("mgmt-bosh = %d, %q, with %d looks at the processes, want one before it starts", code, got.steps(), asked)
	}
}

func TestTeardownFailsWhenItCannotCheck(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.marker(t)
	f.t.boshProcs = func() ([]mgmtProc, error) { return nil, os.ErrPermission }

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code == 0 || refusedWith(got) != codeTeardownPreflightFailed {
		t.Fatalf("mgmt-bosh = %d, %q, %q, want %s", code, got.steps(), refusedWith(got), codeTeardownPreflightFailed)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "could not check") {
		t.Errorf("the refusal says %q", msg)
	}

	wantNoDeleteEnv(t, f.boshCalls(t))
}

func TestHostTeardownChecksForARunningCreateEnv(t *testing.T) {
	t.Parallel()

	if hostTeardown().boshProcs == nil {
		t.Error("the teardown verbs on a host have no process list")
	}
}
