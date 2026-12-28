//go:build unix

package jobexec

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/version"
)

// genesisVerbProc is this test binary started as a verb process, the way a
// wrapper starts the binary it is, running one of the Genesis verbs against
// the fake genesis.
type genesisVerbProc struct {
	proc *verbProc
	out  string

	mu   sync.Mutex
	logs []progress.LogBody
	done chan struct{}
}

// startGenesisVerb starts the verb name in a verb process of its own, with
// the request env reqEnv, a deployments directory that holds repos, and the
// fake genesis first on its PATH, and sends it the start line. It reads the
// verb's log records until the verb closes its stdout.
func startGenesisVerb(t *testing.T, name string, reqEnv map[string]string, repos map[string][]string) *genesisVerbProc {
	t.Helper()

	return startGenesisVerbAt(t, t.TempDir(), name, reqEnv, repos)
}

// startGenesisVerbAt is startGenesisVerb with stateHome as the state home
// of the verb's process, which holds the environments' locks.
func startGenesisVerbAt(t *testing.T, stateHome, name string, reqEnv map[string]string, repos map[string][]string) *genesisVerbProc {
	t.Helper()

	bin := fakeGenesisPath(t)
	out := t.TempDir()

	proc, err := reexec{env: []string{
		envDeploymentsDir + "=" + deploymentsDir(t, repos),
		"PATH=" + filepath.Dir(bin) + string(os.PathListSeparator) + os.Getenv("PATH"),
		fakeOutEnv + "=" + out,
		"OCFP_HOME=" + stateHome,
		envBloc + "=lab",
	}}.start(verbStart{jobID: "job-0001", verb: verbs[name], env: reqEnv})
	must(t, err)

	// A test that fails part way leaves nothing behind: the kill ends the
	// verb's whole group, fake genesis and bosh among it.
	t.Cleanup(func() {
		_ = proc.kill()
		_ = proc.stdin.Close()
		_, _ = proc.reap()
	})

	g := &genesisVerbProc{proc: proc, out: out, done: make(chan struct{})}

	go func() { _, _ = io.Copy(io.Discard, proc.stderr) }()
	go g.read(t)

	must(t, writeControl(proc.stdin, control{
		Type:           controlStart,
		Protocol:       verbProtocol,
		Version:        version.Get().Version,
		JobID:          "job-0001",
		Verb:           name,
		CancelBudgetMs: verbs[name].cancelBudget.Milliseconds(),
	}))

	return g
}

// read collects the verb's log records until its stdout ends.
func (g *genesisVerbProc) read(t *testing.T) {
	defer close(g.done)

	sc := bufio.NewScanner(g.proc.stdout)
	sc.Buffer(make([]byte, 0, 64*1024), maxRecordLine)

	for sc.Scan() {
		var e envelope

		err := json.Unmarshal(sc.Bytes(), &e)
		if err != nil {
			t.Errorf("verb line %q: %v", sc.Bytes(), err)

			continue
		}

		if e.Type != envelopeRecord || e.Kind != progress.KindLog {
			continue
		}

		var l progress.LogBody

		err = json.Unmarshal(e.Body, &l)
		if err != nil {
			t.Errorf("log body %q: %v", e.Body, err)

			continue
		}

		g.mu.Lock()
		g.logs = append(g.logs, l)
		g.mu.Unlock()
	}
}

// wait waits for the verb to exit and returns its exit code and its log
// lines, as "stream: line".
func (g *genesisVerbProc) wait(t *testing.T) (int, []string) {
	t.Helper()

	select {
	case <-g.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the verb process did not close its stdout")
	}

	code, err := g.proc.reap()
	must(t, err)

	g.mu.Lock()
	defer g.mu.Unlock()

	lines := make([]string, len(g.logs))
	for i, l := range g.logs {
		lines[i] = l.Stream + ": " + l.Line
	}

	return code, lines
}

// recorded returns the lines of a file the fake genesis wrote.
func (g *genesisVerbProc) recorded(t *testing.T, name string) []string {
	t.Helper()

	return genesisFake{out: g.out}.recorded(t, name)
}

func TestGenesisDeployIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbGenesisDeploy]
	if !ok {
		t.Fatalf("the verb table lacks %s", verbGenesisDeploy)
	}

	if v.cancelBudget != 60*time.Second || v.run == nil {
		t.Errorf("%s has the cancel budget %s, want 60s, and a run function", verbGenesisDeploy, v.cancelBudget)
	}

	if len(verbErrs) != 0 {
		t.Errorf("the table refused registrations: %v", verbErrs)
	}
}

func TestGenesisDeployRunsTheExactCommand(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "lab-a", map[string][]string{"ocf": {"lab-a"}})
	j, _ := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	if got, want := f.recorded(t, "args"), []string{"lab-a", "deploy", "--yes", "--redact"}; !slices.Equal(got, want) {
		t.Fatalf("genesis ran with %q, want %q", got, want)
	}
}

// A request for genesis.deploy runs in a verb process of its own, which
// finds genesis on its PATH and the repository under DEPLOYMENTS_DIR, and
// gives genesis nothing of the request but the environment's name.
func TestGenesisDeployRunsThroughTheVerbProcess(t *testing.T) {
	t.Parallel()

	g := startGenesisVerb(t, verbGenesisDeploy, map[string]string{
		envGenesisEnv:  "lab-a",
		"PATH":         "/evil",
		"LD_PRELOAD":   "/evil.so",
		envFixOnDeploy: "always",
	}, map[string][]string{"ocf": {"lab-a", "lab-b"}, "mgmt": {"lab-m"}})

	code, lines := g.wait(t)
	if code != 0 {
		t.Fatalf("the verb exited %d:\n%q", code, lines)
	}

	slices.Sort(lines)

	if want := []string{"stderr: note for lab-a", "stdout: lab-a deploy in ocf"}; !slices.Equal(lines, want) {
		t.Errorf("the verb logged %q, want %q", lines, want)
	}

	if got, want := g.recorded(t, "args"), []string{"lab-a", "deploy", "--yes", "--redact"}; !slices.Equal(got, want) {
		t.Errorf("genesis ran with %q, want %q", got, want)
	}

	for _, kv := range g.recorded(t, "env") {
		switch {
		case kv == "PATH=/evil", strings.HasPrefix(kv, "LD_PRELOAD="), strings.HasPrefix(kv, envGenesisEnv+"="):
			t.Errorf("genesis was given %s", kv)
		case strings.HasPrefix(kv, envFixOnDeploy+"=") && kv != envFixOnDeploy+"=never":
			t.Errorf("genesis was given %s", kv)
		}
	}
}

// A job command that somebody runs by hand, in a shell with the debug
// settings on, still starts genesis without them.
func TestGenesisDeployDropsTheShellsDebugSettings(t *testing.T) {
	setDebugSettings(t)

	g := startGenesisVerb(t, verbGenesisDeploy, map[string]string{envGenesisEnv: "lab-a"}, map[string][]string{"ocf": {"lab-a"}})

	code, lines := g.wait(t)
	if code != 0 {
		t.Fatalf("the verb exited %d:\n%q", code, lines)
	}

	wantNoDebugSettings(t, g.recorded(t, "env"))
}

// A cancel of a running genesis.deploy interrupts the whole group that
// genesis runs in, so the bosh process that genesis started hears it as
// well, the way both would hear a Ctrl-C at a terminal.
func TestGenesisDeployCancelInterruptsTheGroup(t *testing.T) {
	t.Parallel()

	g := startGenesisVerb(t, verbGenesisDeploy, map[string]string{envGenesisEnv: "tree"}, map[string][]string{"ocf": {"tree"}})

	genesisFake{out: g.out}.waitFor(t, "started")

	start := time.Now()
	remaining := int64(20000)

	must(t, writeControl(g.proc.stdin, control{Type: controlCancel, RemainingMs: &remaining}))

	code, lines := g.wait(t)
	if code != exitVerbFailed {
		t.Errorf("the verb exited %d, want %d for a stop after a cancel", code, exitVerbFailed)
	}

	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the cancel took %s", took)
	}

	for _, mark := range []string{"genesis-interrupted", "bosh-interrupted"} {
		if got := g.recorded(t, mark); !slices.Equal(got, []string{"interrupted"}) {
			t.Errorf("%s holds %q, want the interrupt", mark, got)
		}
	}

	if !slices.ContainsFunc(lines, func(l string) bool {
		return strings.HasPrefix(l, "stderr: ") && strings.Contains(l, "may still be running") && strings.Contains(l, "genesis tree b tasks")
	}) {
		t.Errorf("the verb logged %q, with no line about the director's task", lines)
	}

	g.wantGone(t, "genesis-pid", "bosh-pid")
}

// A cancel never leaves genesis or the bosh process it started running,
// even when both ignore the interrupt: the verb kills genesis once the
// grace passes, and the wrapper's last sweep of the verb's group ends bosh.
func TestGenesisDeployCancelLeavesNothingRunning(t *testing.T) {
	t.Parallel()

	g := startGenesisVerb(t, verbGenesisDeploy, map[string]string{envGenesisEnv: "stubborn-tree"}, map[string][]string{"ocf": {"stubborn-tree"}})

	genesisFake{out: g.out}.waitFor(t, "started")

	// What is left of the budget past the margin is the grace that
	// genesis gets after the interrupt.
	remaining := (genesisStopMargin + 300*time.Millisecond).Milliseconds()

	must(t, writeControl(g.proc.stdin, control{Type: controlCancel, RemainingMs: &remaining}))

	code, lines := g.wait(t)
	if code != exitVerbFailed {
		t.Errorf("the verb exited %d, want %d", code, exitVerbFailed)
	}

	// Genesis waits for bosh before its own trap runs, and is killed
	// first, so only bosh can record the interrupt.
	genesisFake{out: g.out}.waitFor(t, "bosh-interrupted")

	if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "stderr: ") && strings.Contains(l, "killed") }) {
		t.Errorf("the verb logged %q, with no line about the kill", lines)
	}

	g.wantGone(t, "genesis-pid", "bosh-pid")
}

// wantGone checks that each process whose pid the fake recorded in one of
// the files named has ended. An ended process whose parent has not reaped
// it yet still answers a signal, so the check waits a little for that, and
// on Linux counts a zombie as ended.
func (g *genesisVerbProc) wantGone(t *testing.T, files ...string) {
	t.Helper()

	for _, f := range files {
		pid, err := strconv.Atoi(g.recorded(t, f)[0])
		must(t, err)

		deadline := time.Now().Add(3 * time.Second)

		for !processEnded(pid) {
			if time.Now().After(deadline) {
				t.Errorf("the process in %s, pid %d, is still running", f, pid)

				break
			}

			time.Sleep(20 * time.Millisecond)
		}
	}
}
