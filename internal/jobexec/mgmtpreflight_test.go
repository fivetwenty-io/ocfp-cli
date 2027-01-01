package jobexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

const testMgmtEnv = "lab-x-mgmt"

// preflightAt is a preflight against a repository and state directory of
// the test's own, where the ports named answer and no process runs genesis.
func preflightAt(t *testing.T, answering ...string) (mgmtPreflight, *[]string) {
	t.Helper()

	root := t.TempDir()
	repo := filepath.Join(root, "deployments", "bosh")
	must(t, os.MkdirAll(filepath.Join(repo, ".genesis"), 0o700))

	var probed []string

	return mgmtPreflight{
		paths:      mgmtPaths{env: testMgmtEnv, repo: repo, state: filepath.Join(root, "state", "mgmt", testMgmtEnv)},
		directorIP: "192.0.2.4",
		probe: func(_ context.Context, addr string) bool {
			probed = append(probed, addr)

			return slices.Contains(answering, addr[strings.LastIndex(addr, ":")+1:])
		},
		procs: func() ([]mgmtProc, error) { return nil, nil },
		self:  os.Getpid(),
		pve:   noVMs().open,

		boshProcs: func() ([]mgmtProc, error) { return nil, nil },
	}, &probed
}

// put writes data to path, making its directory, with the given age.
func put(t *testing.T, path, data string, age time.Duration) {
	t.Helper()

	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte(data), 0o600))

	when := time.Now().Add(-age)
	must(t, os.Chtimes(path, when, when))
}

func wantMgmtRefusal(t *testing.T, err error, code string) {
	t.Helper()

	var r *mgmtenv.Refusal
	if !errors.As(err, &r) || r.Code != code {
		t.Fatalf("err = %v, want a refusal %s", err, code)
	}

	if strings.Contains(r.Reason, "192.0.2.4") {
		t.Errorf("the refusal %q names the director's address", r.Reason)
	}
}

func TestPreflightPlansAFreshDeploy(t *testing.T) {
	t.Parallel()

	p, probed := preflightAt(t)

	plan, err := p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if plan.resume || len(plan.deployArgs) != 0 {
		t.Errorf("plan = %+v, want a plain deploy", plan)
	}

	if filepath.Dir(plan.attempt) != p.paths.state || !strings.HasPrefix(filepath.Base(plan.attempt), mgmtAttemptPrefix) {
		t.Errorf("attempt directory %s, want one under %s", plan.attempt, p.paths.state)
	}

	if !slices.Equal(*probed, []string{"192.0.2.4:25555", "192.0.2.4:6868"}) {
		t.Errorf("probed %q", *probed)
	}
}

// An interrupted deploy left its state in the deploy cache. The run copies
// it out first, so that --clear cannot lose it, and starts from the copy.
func TestPreflightRescuesTheStateAnInterruptedDeployLeft(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t, mgmtAgentPort)
	put(t, filepath.Join(p.paths.cache(), testMgmtEnv+"-state.json"), `{"current_vm_cid":"vm-1"}`, time.Minute)
	put(t, filepath.Join(p.paths.cache(), testMgmtEnv+"-store.yml"), "store", time.Minute)
	put(t, filepath.Join(p.paths.cache(), testMgmtEnv+".yml"), "manifest", time.Minute)
	put(t, p.paths.manifestStates()[0], `{"current_vm_cid":"vm-0"}`, time.Hour)

	plan, err := p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	rescue := filepath.Join(plan.attempt, testMgmtEnv+"-state.json")
	if !slices.Equal(plan.deployArgs, []string{"--clear", "--STATE-FILE-PATH", rescue}) {
		t.Errorf("deploy args %q", plan.deployArgs)
	}

	for name, want := range map[string]string{"-state.json": `{"current_vm_cid":"vm-1"}`, "-store.yml": "store"} {
		got, err := os.ReadFile(filepath.Join(plan.attempt, testMgmtEnv+name)) //nolint:gosec // the test's own file
		if err != nil || string(got) != want {
			t.Errorf("rescued %s = %q, %v", name, got, err)
		}
	}

	src, err := os.Stat(filepath.Join(p.paths.cache(), testMgmtEnv+"-state.json"))
	must(t, err)

	dst, err := os.Stat(rescue)
	must(t, err)

	if !dst.ModTime().Equal(src.ModTime()) || dst.Mode().Perm() != 0o600 {
		t.Errorf("rescue copy %v %v, want the cache's time at 0600", dst.ModTime(), dst.Mode())
	}
}

// Genesis's cache was cleared, but an earlier attempt rescued a state that
// is newer than the one Genesis kept, so the run starts from that.
func TestPreflightStartsFromTheNewestEarlierRescue(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t, mgmtAgentPort)
	put(t, p.paths.manifestStates()[0], "kept", time.Hour)
	put(t, filepath.Join(p.paths.state, "attempt-1", testMgmtEnv+"-state.json"), "older", 2*time.Hour)
	put(t, filepath.Join(p.paths.state, "attempt-2", testMgmtEnv+"-state.json"), "newer", time.Minute)

	plan, err := p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(p.paths.state, "attempt-2", testMgmtEnv+"-state.json")
	if !slices.Equal(plan.deployArgs, []string{"--STATE-FILE-PATH", want}) {
		t.Errorf("deploy args %q, want the newer rescue", plan.deployArgs)
	}

	// Once Genesis keeps a newer state of its own, the run leaves the choice
	// to Genesis.
	put(t, p.paths.manifestStates()[0], "kept", 0)

	plan, err = p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if len(plan.deployArgs) != 0 {
		t.Errorf("deploy args %q, want none", plan.deployArgs)
	}
}

// A cache with no state in it still needs --clear under --yes.
func TestPreflightClearsACacheWithoutState(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	put(t, filepath.Join(p.paths.cache(), testMgmtEnv+".yml"), "manifest", 0)

	plan, err := p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(plan.deployArgs, []string{"--clear"}) {
		t.Errorf("deploy args %q", plan.deployArgs)
	}
}

func TestPreflightRefusesADirectorWithNoState(t *testing.T) {
	t.Parallel()

	for _, port := range []string{mgmtAgentPort, mgmtDirectorPort} {
		p, _ := preflightAt(t, port)

		_, err := p.plan(t.Context())
		wantMgmtRefusal(t, err, mgmtenv.CodeStateLost)

		entries, _ := os.ReadDir(p.paths.state)
		if len(entries) != 0 {
			t.Errorf("port %s: a refused run left %d files in its state directory", port, len(entries))
		}
	}
}

// R4: a deploy that succeeded before its stemcell or gate step failed is
// resumed, not deployed again.
func TestPreflightResumesADeployedDirector(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t, mgmtDirectorPort)
	put(t, p.paths.deployed(), "", 0)
	put(t, p.paths.manifestStates()[0], "kept", 0)

	plan, err := p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if !plan.resume || plan.attempt != "" || len(plan.deployArgs) != 0 {
		t.Errorf("plan = %+v, want a resume", plan)
	}
}

// A deploy whose create-env built the director but whose genesis failed
// after it, as when a post-deploy hook failed, never reached the verb's
// marker. Genesis kept the manifest and the state, and the run deploys
// again, so that create-env converges and the hook runs again, rather than
// going on at the stemcell step without what the hook does.
func TestPreflightDeploysAgainAfterGenesisFailed(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t, mgmtDirectorPort)
	put(t, p.paths.manifest(), "manifest", 0)
	put(t, p.paths.manifestStates()[0], "kept", 0)

	plan, err := p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if plan.resume || plan.attempt == "" || len(plan.deployArgs) != 0 {
		t.Errorf("plan = %+v, want a deploy from the state Genesis kept", plan)
	}
}

func TestPreflightRefusesADirectorItAlreadyBuilt(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t, mgmtDirectorPort)
	put(t, p.paths.deployed(), "", 0)
	put(t, p.paths.gatePassed(), "", 0)

	_, err := p.plan(t.Context())
	wantMgmtRefusal(t, err, mgmtenv.CodeDirectorExists)
}

// A gate marker whose director no longer answers is stale, and the run
// builds the director again from its state.
func TestPreflightDropsAStaleGateMarker(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	put(t, p.paths.deployed(), "", 0)
	put(t, p.paths.manifestStates()[0], "kept", 0)
	put(t, p.paths.gatePassed(), "", 0)

	plan, err := p.plan(t.Context())
	if err != nil || plan.resume {
		t.Fatalf("plan = %+v, %v, want a deploy", plan, err)
	}

	for _, marker := range []string{p.paths.gatePassed(), p.paths.deployed()} {
		if ok, _ := fileExists(marker); ok {
			t.Errorf("the stale marker %s is still there", filepath.Base(marker))
		}
	}
}

func TestPreflightRefusesWhileGenesisActsOnTheEnv(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"/usr/bin/perl", "/usr/local/bin/genesis", testMgmtEnv, "deploy"},
		{"genesis", "deploy", testMgmtEnv + ".yml"},
	} {
		p, _ := preflightAt(t)
		p.procs = func() ([]mgmtProc, error) {
			return []mgmtProc{{pid: 4242, args: args}, {pid: p.self, args: []string{"genesis", testMgmtEnv}}}, nil
		}

		_, err := p.plan(t.Context())
		wantMgmtRefusal(t, err, mgmtenv.CodeEnvBusy)

		if !strings.Contains(err.Error(), "4242") {
			t.Errorf("the refusal %q does not name the process", err)
		}
	}

	p, _ := preflightAt(t)
	p.procs = func() ([]mgmtProc, error) {
		return []mgmtProc{
			{pid: 1, args: []string{"genesis", "lab-x-ocf", "deploy"}},
			{pid: 2, args: []string{"vim", testMgmtEnv + ".yml"}},
		}, nil
	}

	_, err := p.plan(t.Context())
	if err != nil {
		t.Errorf("plan = %v, want no refusal for other processes", err)
	}
}

// TestPreflightTellsDeploymentDirsApart checks that a genesis process counts
// as busy only in the deployment directory that holds the env. The same env
// file name exists in several directories, and a process in another one must
// not block this run.
func TestPreflightTellsDeploymentDirsApart(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		proc func(repo, other string) mgmtProc
		busy bool
	}{
		{"cwd in the repo", func(repo, _ string) mgmtProc {
			return mgmtProc{pid: 4242, cwd: repo, args: []string{"genesis", "deploy", testMgmtEnv}}
		}, true},
		{"cwd below the repo", func(repo, _ string) mgmtProc {
			return mgmtProc{pid: 4242, cwd: filepath.Join(repo, "sub"), args: []string{"genesis", "deploy", testMgmtEnv}}
		}, true},
		{"cwd in another dir", func(_, other string) mgmtProc {
			return mgmtProc{pid: 4242, cwd: other, args: []string{"genesis", "deploy", testMgmtEnv}}
		}, false},
		{"-C names the repo", func(repo, other string) mgmtProc {
			return mgmtProc{pid: 4242, cwd: other, args: []string{"genesis", "-C", repo, "deploy", testMgmtEnv}}
		}, true},
		{"--cwd names another dir", func(repo, other string) mgmtProc {
			return mgmtProc{pid: 4242, cwd: repo, args: []string{"genesis", "--cwd=" + other, "deploy", testMgmtEnv}}
		}, false},
		{"env path in the repo", func(repo, other string) mgmtProc {
			return mgmtProc{pid: 4242, cwd: other, args: []string{"genesis", "deploy", filepath.Join(repo, testMgmtEnv+".yml")}}
		}, true},
		{"env path in another dir", func(repo, other string) mgmtProc {
			return mgmtProc{pid: 4242, cwd: repo, args: []string{"genesis", "deploy", filepath.Join(other, testMgmtEnv+".yml")}}
		}, false},
		{"directory unknown", func(_, _ string) mgmtProc {
			return mgmtProc{pid: 4242, args: []string{"genesis", "deploy", testMgmtEnv}}
		}, true},
	}

	for _, c := range cases {
		p, _ := preflightAt(t)
		proc := c.proc(p.paths.repo, filepath.Join(filepath.Dir(p.paths.repo), "elsewhere"))
		p.procs = func() ([]mgmtProc, error) { return []mgmtProc{proc}, nil }

		_, err := p.plan(t.Context())
		if c.busy {
			wantMgmtRefusal(t, err, mgmtenv.CodeEnvBusy)

			continue
		}

		if err != nil {
			t.Errorf("%s: plan = %v, want no refusal", c.name, err)
		}
	}
}

// TestPreflightLetsAReadOnlyGenesisRunBeside checks that the busy check
// tells two genesis processes apart by what they carry and not by their
// arguments. The one that carries the read-only marker never counts as
// busy, and the same command without it still does.
func TestPreflightLetsAReadOnlyGenesisRunBeside(t *testing.T) {
	t.Parallel()

	read := []string{"/usr/bin/perl", "/usr/local/bin/genesis", testMgmtEnv, "bosh", "--self", "env", "--json"}

	p, _ := preflightAt(t)
	p.procs = func() ([]mgmtProc, error) {
		return []mgmtProc{{pid: 4242, args: read}, {pid: 4343, args: read}}, nil
	}
	p.aside = func(pid int) bool { return pid == 4242 }

	_, err := p.plan(t.Context())
	wantMgmtRefusal(t, err, mgmtenv.CodeEnvBusy)

	if !strings.Contains(err.Error(), "4343") {
		t.Errorf("the refusal %q does not name the unmarked process", err)
	}

	p, _ = preflightAt(t)
	p.procs = func() ([]mgmtProc, error) { return []mgmtProc{{pid: 4242, args: read}}, nil }
	p.aside = func(pid int) bool { return pid == 4242 }

	_, err = p.plan(t.Context())
	if err != nil {
		t.Errorf("plan = %v, want no refusal for a read-only genesis", err)
	}
}

// TestPreflightLockWaitsOutABriefHold checks that a run waits a moment
// for the env's lock, so a check that holds it only to look, such as the
// inventory's, never turns a build away.
func TestPreflightLockWaitsOutABriefHold(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)

	release, err := p.lockEnv()
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		release()
	}()

	again, err := p.lockEnv()
	if err != nil {
		t.Fatalf("lockEnv = %v, want the lock once the brief hold ends", err)
	}

	again()
}

// TestMgmtPendingLeavesOutAnEnvNotReadyToRead checks which envs the
// inventory leaves out: a mgmt env with no deploy that Genesis kept, and
// one whose lock a run holds. An env this verb never acted on, and a
// deployed one that no run holds, are read.
func TestMgmtPendingLeavesOutAnEnvNotReadyToRead(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	home := filepath.Dir(filepath.Dir(p.paths.state))
	pending := MgmtPending(home)

	if pending(p.paths.repo, testMgmtEnv) {
		t.Error("an env this verb never acted on is pending")
	}

	must(t, os.MkdirAll(p.paths.state, 0o700))

	if !pending(p.paths.repo, testMgmtEnv) {
		t.Error("a mgmt env with no deploy is not pending")
	}

	// Genesis keeps a manifest of a deploy whose create-env succeeded even
	// when genesis failed after it, and keeps none at all of an env whose
	// manifests it stores in vault, so the manifest is no sign of a deploy.
	put(t, p.paths.manifest(), "name: x\n", 0)

	if !pending(p.paths.repo, testMgmtEnv) {
		t.Error("a mgmt env whose deploy step never succeeded is not pending")
	}

	put(t, p.paths.deployed(), "", 0)

	if pending(p.paths.repo, testMgmtEnv) {
		t.Error("a deployed mgmt env with no lock file is pending")
	}

	release, err := p.lockEnv()
	if err != nil {
		t.Fatal(err)
	}

	if !pending(p.paths.repo, testMgmtEnv) {
		t.Error("a mgmt env whose lock a run holds is not pending")
	}

	release()

	// A parallel test that forks while the lock is open shares it until
	// its child execs, so the lock can stay held for a moment.
	for deadline := time.Now().Add(5 * time.Second); pending(p.paths.repo, testMgmtEnv); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a deployed mgmt env stays pending after its lock was given back")
		}
	}
}

// TestAsideReadsWhatTheProcessCarries checks the read of a process's
// environment: only the exact marker entry stands a process aside, a
// process whose environment cannot be read still counts, and one that has
// exited acts on nothing.
func TestAsideReadsWhatTheProcessCarries(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	name, _, _ := strings.Cut(boshinventory.ReadOnlyGenesis, "=")

	put(t, filepath.Join(root, "10", "environ"), "PATH=/bin\x00"+boshinventory.ReadOnlyGenesis+"\x00HOME=/h\x00", 0)
	put(t, filepath.Join(root, "11", "environ"), "PATH=/bin\x00"+name+"=0\x00", 0)
	put(t, filepath.Join(root, "12", "environ"), "X"+boshinventory.ReadOnlyGenesis+"\x00", 0)
	put(t, filepath.Join(root, "14", "environ"), boshinventory.ReadOnlyGenesis, 0)
	must(t, os.MkdirAll(filepath.Join(root, "13"), 0o700))

	for pid, want := range map[int]bool{10: true, 11: false, 12: false, 13: false, 14: true, 15: true} {
		if got := asideIn(root, pid); got != want {
			t.Errorf("asideIn(%d) = %v, want %v", pid, got, want)
		}
	}
}

// The lock says nothing of its holder, which may be a create, a write of the
// env file, a job that changes the mgmt director, or a teardown.
func TestPreflightLockDoesNotNameAJobItCannotSee(t *testing.T) {
	t.Parallel()

	for name, lock := range map[string]func(*os.File) error{"a job that holds it alone": lockOut, "a job that shares it": lockShared} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, _ := preflightAt(t)
			if err := os.MkdirAll(p.paths.state, 0o700); err != nil {
				t.Fatal(err)
			}

			held, err := os.OpenFile(p.paths.lock(), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { _ = held.Close() })

			if err := lock(held); err != nil {
				t.Fatal(err)
			}

			_, err = p.lockEnv()
			wantMgmtRefusal(t, err, mgmtenv.CodeEnvBusy)

			want := "another job on this host holds the lock of " + testMgmtEnv + ", and this run can't tell which job"
			if err == nil || !strings.HasSuffix(err.Error(), want) {
				t.Errorf("the refusal %q, want it to end %q", err, want)
			}
		})
	}
}

func TestPreflightLockKeepsASecondRunOut(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)

	release, err := p.lockEnv()
	if err != nil {
		t.Fatal(err)
	}

	_, err = p.lockEnv()
	wantMgmtRefusal(t, err, mgmtenv.CodeEnvBusy)

	release()

	// A parallel test that forks between our open and close shares the
	// lock's open file until its child execs, so the lock can stay held
	// for a moment after release.
	deadline := time.Now().Add(5 * time.Second)

	for {
		again, err := p.lockEnv()
		if err == nil {
			again()

			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("lock after release = %v", err)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func TestParseProcsReadsPidAndArgs(t *testing.T) {
	t.Parallel()

	got := parseProcs([]byte("  1 /sbin/init\n 42 /usr/bin/perl /usr/local/bin/genesis x-mgmt deploy\nbad line\n\n"))
	if len(got) != 2 || got[1].pid != 42 || !slices.Equal(got[1].args, []string{"/usr/bin/perl", "/usr/local/bin/genesis", "x-mgmt", "deploy"}) {
		t.Errorf("parseProcs = %+v", got)
	}
}

func TestParseCmdlineKeepsAQuotedArgumentWhole(t *testing.T) {
	t.Parallel()

	got := parseCmdline([]byte("wrapper\x00--cmd\x00genesis x-mgmt deploy\x00"))
	if !slices.Equal(got, []string{"wrapper", "--cmd", "genesis x-mgmt deploy"}) {
		t.Errorf("parseCmdline = %q", got)
	}

	if got := parseCmdline(nil); got != nil {
		t.Errorf("parseCmdline(empty) = %q, want none", got)
	}
}

// TestProcsAtReadsArgvAndDirectory checks that a process listing from the
// proc file system carries each process's own argv and working directory.
func TestProcsAtReadsArgvAndDirectory(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	add := func(pid, cmdline, cwd string) {
		must(t, os.MkdirAll(filepath.Join(root, pid), 0o700))
		must(t, os.WriteFile(filepath.Join(root, pid, "cmdline"), []byte(cmdline), 0o600))

		if cwd != "" {
			must(t, os.Symlink(cwd, filepath.Join(root, pid, "cwd")))
		}
	}

	add("41", "/usr/bin/perl\x00/usr/local/bin/genesis\x00"+testMgmtEnv+"\x00deploy\x00", "/srv/deployments/bosh")
	add("42", "runner\x00--cmd\x00genesis "+testMgmtEnv+" deploy\x00", "")
	add("43", "", "")
	must(t, os.MkdirAll(filepath.Join(root, "self"), 0o700))

	procs, err := procsAt(root)
	if err != nil {
		t.Fatalf("procsAt: %v", err)
	}

	if len(procs) != 2 {
		t.Fatalf("procs = %+v, want the two with a command line", procs)
	}

	byPid := map[int]mgmtProc{}
	for _, p := range procs {
		byPid[p.pid] = p
	}

	if p := byPid[41]; p.cwd != "/srv/deployments/bosh" || len(p.args) != 4 {
		t.Errorf("process 41 = %+v", p)
	}

	if p := byPid[42]; len(p.args) != 3 || p.args[2] != "genesis "+testMgmtEnv+" deploy" {
		t.Errorf("process 42 = %+v", p)
	}

	// The quoted command is no genesis process, and the real one is.
	if actsOnEnv(byPid[42], testMgmtEnv, "/srv/deployments/bosh") {
		t.Error("a wrapper's quoted genesis command counted as a genesis process")
	}

	if !actsOnEnv(byPid[41], testMgmtEnv, "/srv/deployments/bosh") {
		t.Error("a real genesis process did not count")
	}
}
