//go:build unix

package jobexec

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// fakeGenesisDir holds the fake genesis and bosh that the tests run.
const fakeGenesisDir = "testdata/genesis-deploy"

// fakeOutEnv names the directory where the fake genesis records how it ran.
const fakeOutEnv = "GENESIS_FAKE_OUT"

// genesisFake is a genesisRun against a deployments directory of the test's
// own and the fake genesis, and the directory the fake records into.
type genesisFake struct {
	r   genesisRun
	out string
}

// fakeGenesisPath is the absolute path of the fake genesis.
func fakeGenesisPath(t *testing.T) string {
	t.Helper()

	bin, err := filepath.Abs(filepath.Join(fakeGenesisDir, "genesis"))
	must(t, err)

	return bin
}

// deploymentsDir builds a deployments directory with the repositories and
// environment files named, as repo to env names, along with things that are
// not environments, and returns its path.
func deploymentsDir(t *testing.T, repos map[string][]string) string {
	t.Helper()

	deployments := filepath.Join(t.TempDir(), "deployments")
	must(t, os.MkdirAll(deployments, 0o700))

	for repo, envs := range repos {
		must(t, os.MkdirAll(filepath.Join(deployments, repo, ".genesis"), 0o700))
		must(t, os.WriteFile(filepath.Join(deployments, repo, ".genesis", "config"), []byte("deployment_type: "+repo+"\n"), 0o600))

		for _, e := range envs {
			must(t, os.WriteFile(filepath.Join(deployments, repo, e+".yml"), []byte("---\n"), 0o600))
		}
	}

	must(t, os.MkdirAll(filepath.Join(deployments, "not-a-repo"), 0o700))
	must(t, os.WriteFile(filepath.Join(deployments, "not-a-repo", "lab-a.yml"), nil, 0o600))
	must(t, os.WriteFile(filepath.Join(deployments, "lab-a.yml"), nil, 0o600))

	return deployments
}

// genesisRunWith returns a run of the given step and arguments for env,
// against the repositories named and the fake genesis. Its environment holds
// entries that the child must not see, and an interrupt reaches the fake
// genesis alone, since a test must never signal its own process group.
func genesisRunWith(t *testing.T, step string, args []string, env string, repos map[string][]string) genesisFake {
	t.Helper()

	bin := fakeGenesisPath(t)
	out := t.TempDir()

	return genesisFake{
		out: out,
		r: genesisRun{
			step:        step,
			args:        args,
			budget:      5 * time.Second,
			margin:      time.Second,
			lookPath:    func(string) (string, error) { return bin, nil },
			deployments: deploymentsDir(t, repos),
			env:         env,
			environ: []string{
				"PATH=" + os.Getenv("PATH"),
				fakeOutEnv + "=" + out,
				envFixOnDeploy + "=ask",
				envGenesisEnv + "=" + env,
				VerbChildEnv + "=1",
			},
			interrupter: interruptGenesisAlone,
		},
	}
}

// ran reports whether the fake genesis ran, by the arguments it records.
func (f genesisFake) ran(t *testing.T) bool {
	t.Helper()

	_, err := os.Stat(filepath.Join(f.out, "args"))
	if err == nil {
		return true
	}

	if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	return false
}

// recorded returns the lines of a file the fake genesis wrote.
func (f genesisFake) recorded(t *testing.T, name string) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.out, name)) //nolint:gosec // a file in the test's own directory
	must(t, err)

	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// waitFor waits for the fake genesis to write the file name.
func (f genesisFake) waitFor(t *testing.T, name string) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for time.Now().Before(deadline) {
		_, err := os.Stat(filepath.Join(f.out, name))
		if err == nil {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Errorf("the fake genesis never wrote %s", name)
}

// streamLines returns the log lines of one stream, in order.
func streamLines(got []string, stream string) []string {
	var out []string

	for _, l := range got {
		if line, ok := strings.CutPrefix(l, stream+": "); ok {
			out = append(out, line)
		}
	}

	return out
}

func TestGenesisRunRefusesABadEnvironment(t *testing.T) {
	t.Parallel()

	repos := map[string][]string{"ocf": {"lab-a", "twice"}, "mgmt": {"twice"}}

	for _, env := range []string{"", "-x", "--help", "../ocf/lab-a", "ocf/lab-a", "lab-a;ls", "lab a", "lab-a\n", "$(id)", "nope", "twice"} {
		f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), env, repos)
		j, buf := newTestJob(t)

		code, err := f.r.run(t.Context(), j)
		if err != nil || code != 1 {
			t.Fatalf("env %q: run = %d, %v, want 1 and no error", env, code, err)
		}

		got := outputOf(t, buf)
		if len(got) != 3 || !strings.HasPrefix(got[1], "stderr: ") {
			t.Errorf("env %q: output %q, want one stderr line between the step's records", env, got)
		}

		if got[len(got)-1] != "step_finished genesis.deploy failed" {
			t.Errorf("env %q: last record %q, want a failed step", env, got[len(got)-1])
		}

		if f.ran(t) {
			t.Errorf("env %q: genesis ran", env)
		}
	}
}

func TestGenesisRunNamesBothRepositoriesOfAnAmbiguousEnvironment(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "twice", map[string][]string{"ocf": {"twice"}, "mgmt": {"twice"}})
	j, buf := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 1 {
		t.Fatalf("run = %d, %v, want 1", code, err)
	}

	line := outputOf(t, buf)[1]
	if !strings.Contains(line, `"mgmt"`) || !strings.Contains(line, `"ocf"`) {
		t.Errorf("refusal %q does not name both repositories", line)
	}
}

func TestGenesisRunRefusesWithoutGenesis(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDiff, genesisDiffArgs(), "lab-a", map[string][]string{"ocf": {"lab-a"}})
	f.r.lookPath = func(string) (string, error) { return "", exec.ErrNotFound }

	j, buf := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 1 {
		t.Fatalf("run = %d, %v, want 1", code, err)
	}

	got := outputOf(t, buf)
	if len(got) != 3 || !strings.HasPrefix(got[1], "stderr: genesis is not on this host's PATH") {
		t.Fatalf("output %q does not refuse for a missing genesis", got)
	}
}

func TestGenesisRunRefusesAMissingDeploymentsDirectory(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "lab-a", nil)
	f.r.deployments = filepath.Join(t.TempDir(), "missing")

	j, buf := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 1 {
		t.Fatalf("run = %d, %v, want 1", code, err)
	}

	if got := outputOf(t, buf); !strings.HasPrefix(got[1], "stderr: read the deployments directory") {
		t.Errorf("output %q does not refuse for the missing directory", got)
	}

	if f.ran(t) {
		t.Error("genesis ran")
	}
}

func TestGenesisRunGivesGenesisOnlyWhatItNeeds(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "lab-a", map[string][]string{"ocf": {"lab-a"}})
	j, _ := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	env := f.recorded(t, "env")

	var fix []string

	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")

		switch name {
		case envFixOnDeploy:
			fix = append(fix, kv)
		case envGenesisEnv, VerbChildEnv:
			t.Errorf("genesis was given %s", kv)
		}
	}

	if want := []string{envFixOnDeploy + "=never"}; !slices.Equal(fix, want) {
		t.Errorf("genesis was given %q, want %q", fix, want)
	}

	if !slices.Contains(env, fakeOutEnv+"="+f.out) {
		t.Error("genesis lost an entry of the host's own environment")
	}

	if pwd := f.recorded(t, "pwd"); len(pwd) != 1 || filepath.Base(pwd[0]) != "ocf" {
		t.Errorf("genesis ran in %q, want the ocf repository", pwd)
	}
}

func TestGenesisChildEnvironment(t *testing.T) {
	t.Parallel()

	got := genesisChildEnv([]string{
		"HOME=/home/x",
		envFixOnDeploy + "=always",
		envGenesisEnv + "=lab-a",
		VerbChildEnv + "=1",
		envFixOnDeploy + "=ask",
		"DEBUG=1",
		"GENESIS_HOOK_XTRACE=stderr",
		"GENESIS_TRACE_SECRETS=y",
		"TRACE=1",
		"PATH=/bin",
	})

	want := []string{"HOME=/home/x", "PATH=/bin", envFixOnDeploy + "=never"}
	if !slices.Equal(got, want) {
		t.Fatalf("genesisChildEnv = %q, want %q", got, want)
	}
}

func TestGenesisRunRelaysLinesInOrder(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "lines", map[string][]string{"ocf": {"lines"}})
	j, buf := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	got := outputOf(t, buf)

	want := make([]string, 0, 201)
	for i := 1; i <= 200; i++ {
		want = append(want, "line "+strconv.Itoa(i))
	}

	want = append(want, "tail without a newline")

	if out := streamLines(got, "stdout"); !slices.Equal(out, want) {
		t.Errorf("stdout lines\n%q\nwant\n%q", out, want)
	}

	if errs := streamLines(got, "stderr"); !slices.Equal(errs, []string{"warning"}) {
		t.Errorf("stderr lines %q, want the one warning", errs)
	}

	if got[0] != "step_started genesis.deploy " || got[len(got)-1] != "step_finished genesis.deploy succeeded" {
		t.Errorf("records %q do not open and close the step", []string{got[0], got[len(got)-1]})
	}
}

func TestGenesisRunCutsALongLine(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDiff, genesisDiffArgs(), "long", map[string][]string{"ocf": {"long"}})
	f.r.environ = append(f.r.environ, "GENESIS_FAKE_LONG="+strconv.Itoa(maxGenesisLine+10))

	j, buf := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	got := outputOf(t, buf)

	out := streamLines(got, "stdout")
	if len(out) != 2 || out[0] != strings.Repeat("x", maxGenesisLine) || out[1] != "after" {
		lens := make([]int, len(out))
		for i, l := range out {
			lens[i] = len(l)
		}

		t.Fatalf("stdout lines of lengths %v, want the line cut at %d and then %q", lens, maxGenesisLine, "after")
	}

	if errs := streamLines(got, "stderr"); len(errs) != 0 {
		t.Errorf("stderr lines %q, want none", errs)
	}

	want := GenesisLineCut + ": genesis wrote a line of " + strconv.Itoa(maxGenesisLine+10) + " bytes on stdout, and the log keeps at most its first " + strconv.Itoa(maxGenesisLine) + " bytes"
	if warnings := warningsOf(t, buf); !slices.Equal(warnings, []string{want}) {
		t.Errorf("warnings %q, want %q", warnings, want)
	}
}

// A line that ends where the bound falls is kept whole, and a line cut in
// the middle of a character keeps only whole characters.
func TestGenesisStreamCutsAtTheBound(t *testing.T) {
	t.Parallel()

	j, buf := newTestJob(t)
	o := &genesisOutput{j: j, step: verbGenesisDeploy}
	s := o.stream("stdout")

	exact := strings.Repeat("a", maxGenesisLine)
	// The line's length counts its carriage return.
	split := strings.Repeat("b", maxGenesisLine-1) + "\u00e9" + "rest"

	for _, chunk := range []string{exact[:10], exact[10:] + "\n", split[:7], split[7:] + "\r\n", "last"} {
		if n, err := s.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}

	o.flush()
	must(t, o.failed())

	got := streamLines(outputOf(t, buf), "stdout")
	if len(got) != 3 || got[0] != exact || got[1] != strings.Repeat("b", maxGenesisLine-1) || got[2] != "last" {
		lens := make([]int, len(got))
		for i, l := range got {
			lens[i] = len(l)
		}

		t.Errorf("lines of lengths %v, want %d, %d, and the last line", lens, maxGenesisLine, maxGenesisLine-1)
	}

	if warnings := warningsOf(t, buf); len(warnings) != 1 || !strings.Contains(warnings[0], "of "+strconv.Itoa(len(split)+1)+" bytes") {
		t.Errorf("warnings %q, want one for the split line", warnings)
	}
}

// warningsOf returns the messages of the warning events in a test job's
// stream.
func warningsOf(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()

	var out []string

	for _, r := range records(t, append(headerLine(t), buf.Bytes()...))[1:] {
		if r.Kind != progress.KindEvent {
			continue
		}

		if e := bodyOf[progress.Event](t, r); e.Kind == progress.EventWarning {
			out = append(out, e.Message)
		}
	}

	return out
}

func TestGenesisRunReturnsGenesisExitCode(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "broken", map[string][]string{"ocf": {"broken"}})
	j, buf := newTestJob(t)

	code, err := f.r.run(t.Context(), j)
	if err != nil || code != 3 {
		t.Fatalf("run = %d, %v, want 3 and no error", code, err)
	}

	got := outputOf(t, buf)
	if !slices.Contains(got, "stderr: genesis: cannot deploy broken") || !slices.Contains(got, "stdout: partial") {
		t.Errorf("output %q lacks Genesis's own lines", got)
	}

	if last := got[len(got)-1]; last != "step_finished genesis.deploy failed" {
		t.Errorf("last record %q, want a failed step", last)
	}
}

func TestGenesisRunStopsBeforeGenesisStartsOnCancel(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "lab-a", map[string][]string{"ocf": {"lab-a"}})
	j, _ := newTestJob(t)
	j.cancel()

	if _, err := f.r.run(t.Context(), j); !errors.Is(err, ErrCanceled) {
		t.Fatalf("run = %v, want ErrCanceled", err)
	}

	if f.ran(t) {
		t.Error("genesis ran after the cancel")
	}
}

func TestGenesisRunInterruptsGenesisOnCancel(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "slow", map[string][]string{"ocf": {"slow"}})
	j, buf := newTestJob(t)

	go func() {
		f.waitFor(t, "started")
		j.cancelWithin(f.r.budget)
	}()

	start := time.Now()

	_, err := f.r.run(t.Context(), j)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("run = %v, want ErrCanceled", err)
	}

	if took := time.Since(start); took > f.r.budget {
		t.Errorf("the cancel took %s, longer than the %s budget", took, f.r.budget)
	}

	if got := f.recorded(t, "interrupted"); !slices.Equal(got, []string{"interrupted"}) {
		t.Errorf("the fake genesis recorded %q, want the interrupt", got)
	}

	errs := streamLines(outputOf(t, buf), "stderr")
	if !slices.ContainsFunc(errs, func(l string) bool { return strings.Contains(l, "may still be running") }) {
		t.Errorf("stderr lines %q do not say the director's task may still be running", errs)
	}

	if slices.ContainsFunc(errs, func(l string) bool { return strings.Contains(l, "killed") }) {
		t.Errorf("stderr lines %q say genesis was killed, but it stopped on the interrupt", errs)
	}
}

func TestGenesisRunKillsGenesisThatIgnoresTheInterrupt(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "stubborn", map[string][]string{"ocf": {"stubborn"}})
	f.r.margin = 0

	j, buf := newTestJob(t)

	go func() {
		f.waitFor(t, "started")
		j.cancelWithin(300 * time.Millisecond)
	}()

	start := time.Now()

	_, err := f.r.run(t.Context(), j)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("run = %v, want ErrCanceled", err)
	}

	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the kill took %s", took)
	}

	f.waitFor(t, "interrupted")

	errs := streamLines(outputOf(t, buf), "stderr")
	if !slices.ContainsFunc(errs, func(l string) bool { return strings.Contains(l, "killed") }) {
		t.Errorf("stderr lines %q do not say genesis was killed", errs)
	}

	if !slices.ContainsFunc(errs, func(l string) bool { return strings.Contains(l, "may still be running") }) {
		t.Errorf("stderr lines %q do not say the director's task may still be running", errs)
	}
}

// The public CLI never names the closed product, and no file this verb's
// code, tests, or fixtures live in does either. The name is spelled out of
// its letters here, so that this file does not hold it.
func TestGenesisVerbFilesNeverNameTheClosedProduct(t *testing.T) {
	t.Parallel()

	name := []byte{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73}

	files, err := filepath.Glob("genesis*.go")
	must(t, err)

	fixtures, err := filepath.Glob(filepath.Join(fakeGenesisDir, "*"))
	must(t, err)

	files = slices.DeleteFunc(append(files, fixtures...), func(p string) bool {
		return strings.HasPrefix(filepath.Base(p), "genesisinfo")
	})

	if len(files) < 8 {
		t.Fatalf("found only %q", files)
	}

	for _, p := range files {
		data, err := os.ReadFile(p) //nolint:gosec // a file of this package
		must(t, err)

		if bytes.Contains(bytes.ToLower(data), name) {
			t.Errorf("%s names the closed product", p)
		}
	}
}

// The token that opens a cut line's warning is part of the stream's
// contract, so a reader can match it, and it never changes once it ships.
func TestGenesisLineCutTokenIsStable(t *testing.T) {
	t.Parallel()

	if GenesisLineCut != "GENESIS_LINE_CUT" {
		t.Fatalf("GenesisLineCut = %q, want GENESIS_LINE_CUT", GenesisLineCut)
	}
}

// setRepoType gives the repository repo under deployments the deployment
// type kind, in place of its own name.
func setRepoType(t *testing.T, deployments, repo, kind string) {
	t.Helper()

	must(t, os.WriteFile(filepath.Join(deployments, repo, ".genesis", "config"), []byte("deployment_type: "+kind+"\n"), 0o600))
}
