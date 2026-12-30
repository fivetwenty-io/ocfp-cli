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
	"syscall"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// fakeGenesis is a stand-in for the genesis executable. It reports on the
// environment it is given and the repository it runs in, fails for the
// environment "broken", waits for a signal for the environment "slow", and
// prints a kit's credentials for the environment "creds".
const fakeGenesis = `#!/bin/sh
case "$1" in
broken) echo "partial report for $1" ; echo "[FATAL] cannot read $1" >&2 ; exit 3 ;;
slow) echo started > "$0.started" ; exec sleep 30 ;;
leftover) sleep 20 & echo "$!" > "$(dirname "$0")/leftover-pid" ; seq -f '[FATAL] report %g' 1 3000 ; exit 0 ;;
leftover-slow) sleep 20 & echo "$!" > "$(dirname "$0")/leftover-pid" ; echo started > "$0.started" ; exec sleep 30 ;;
flood) yes "[FATAL] $(head -c 1000 /dev/zero | tr '\0' c)" & echo "$!" > "$(dirname "$0")/leftover-pid" ; echo started > "$0.started" ; exit 0 ;;
huge) head -c 1100000 /dev/zero | tr '\0' a ; echo ; seq -f '[FATAL] report %g' 1 3000 ; exit 0 ;;
creds)
	echo "BOSH Director credentials"
	echo "       url: https://192.0.2.64:25555"
	echo "  username: admin"
	echo "  password: ` + testInfoPassword + `"
	echo "` + testInfoPassword + `"
	echo "-----BEGIN RSA PRIVATE KEY-----"
	echo "MIIEpAIBAAKCAQEAu1SU1LfVLPHCozMxH2Mo4lgOEePzNm0tRgeLezV6ffAt0gun"
	echo "-----END RSA PRIVATE KEY-----"
	echo "   version: 282.0.3"
	printf '\033[32mpassword: %s\033[0m\n' "` + testInfoPassword + `"
	echo "url: https://admin:` + testInfoPassword + `@192.0.2.64/"
	echo "` + testInfoPassword + ` is the admin password"
	echo "Access to the director:"
	echo ""
	echo "credhub password: ` + testInfoPassword + `" >&2
	exit 0
	;;
esac
echo "$1 $2 in $(basename "$PWD")"
echo "note for $1" >&2
`

// deploymentsWith builds a deployments directory with the repositories and
// environment files named, as repo to env names, and a fake genesis, and
// returns the genesisInfo that uses them.
func deploymentsWith(t *testing.T, repos map[string][]string) genesisInfo {
	t.Helper()

	root := t.TempDir()
	bin := filepath.Join(root, "genesis")
	deployments := filepath.Join(root, "deployments")

	writeFake(t, bin, fakeGenesis)

	for repo, envs := range repos {
		must(t, os.MkdirAll(filepath.Join(deployments, repo, ".genesis"), 0o700))

		for _, e := range envs {
			must(t, os.WriteFile(filepath.Join(deployments, repo, e+".yml"), []byte("---\n"), 0o600))
		}
	}

	// Things that are not environments.
	must(t, os.MkdirAll(filepath.Join(deployments, "not-a-repo"), 0o700))
	must(t, os.WriteFile(filepath.Join(deployments, "not-a-repo", "x.yml"), nil, 0o600))
	must(t, os.WriteFile(filepath.Join(deployments, "stray.yml"), nil, 0o600))

	return genesisInfo{
		lookPath:    func(string) (string, error) { return bin, nil },
		deployments: deployments,
	}
}

// outputOf returns the records of a test job after its header, as "stream:
// line" for a log and the step and outcome for an event.
func outputOf(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()

	var out []string

	for _, r := range records(t, append(headerLine(t), buf.Bytes()...))[1:] {
		switch r.Kind { //nolint:exhaustive // a test reads two kinds
		case progress.KindLog:
			l := bodyOf[progress.LogBody](t, r)
			out = append(out, l.Stream+": "+l.Line)
		case progress.KindEvent:
			e := bodyOf[progress.Event](t, r)
			out = append(out, string(e.Kind)+" "+e.Step+" "+e.Outcome)
		}
	}

	return out
}

func TestGenesisInfoReportsOneEnvironment(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"ocf": {"lab-a", "lab-b"}})
	g.env = "lab-b"

	j, buf := newTestJob(t)

	code, err := g.run(t.Context(), j)
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	// Genesis's two streams are read side by side, so their order between
	// them is not fixed.
	want := []string{
		"stderr: note for lab-b",
		"stdout: == lab-b ==",
		"stdout: lab-b info in ocf",
		"step_finished genesis.info succeeded",
		"step_started genesis.info ",
	}

	got := outputOf(t, buf)
	slices.Sort(got)

	if !slices.Equal(got, want) {
		t.Fatalf("output\n%q\nwant\n%q", got, want)
	}
}

// setDebugSettings turns on, in the test's own environment, every setting
// that makes genesis or a tool it starts write out the values they handle.
func setDebugSettings(t *testing.T) {
	t.Helper()

	t.Setenv("DEBUG", "1")
	t.Setenv("GENESIS_HOOK_XTRACE", "stderr")
	t.Setenv("GENESIS_TRACE_SECRETS", "y")
	t.Setenv("TRACE", "1")
}

// wantNoDebugSettings fails the test for each of those settings in env, the
// environment that genesis was given.
func wantNoDebugSettings(t *testing.T, env []string) {
	t.Helper()

	if !slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") }) {
		t.Errorf("genesis was given no PATH, so its environment was not recorded: %q", env)
	}

	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")

		switch name {
		case "DEBUG", "GENESIS_HOOK_XTRACE", "GENESIS_TRACE_SECRETS", "TRACE":
			t.Errorf("genesis was given %s", kv)
		}
	}
}

// genesis.info starts genesis in the repository, with the host's own
// environment less the debug settings.
func TestGenesisInfoDropsTheHostsDebugSettings(t *testing.T) {
	setDebugSettings(t)
	t.Setenv("PWD", "/stale")

	g := deploymentsWith(t, map[string][]string{"ocf": {"lab-a"}})
	bin, _ := g.lookPath("genesis")
	writeFake(t, bin, "#!/usr/bin/env perl\nopen my $f, '>', \"$0.env\" or die; print $f \"$_=$ENV{$_}\\n\" for keys %ENV;\n")

	j, _ := newTestJob(t)

	code, err := g.run(t.Context(), j)
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	data, err := os.ReadFile(bin + ".env") //nolint:gosec // a file in the test's own directory
	must(t, err)

	env := strings.Split(strings.TrimSpace(string(data)), "\n")
	wantNoDebugSettings(t, env)

	if want := "PWD=" + filepath.Join(g.deployments, "ocf"); !slices.Contains(env, want) {
		t.Errorf("genesis was not given %s", want)
	}
}

func TestGenesisInfoReportsEveryEnvironment(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"mgmt": {"b-mgmt"}, "ocf": {"a-ocf"}})

	j, buf := newTestJob(t)

	code, err := g.run(t.Context(), j)
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	var headers []string

	for _, l := range outputOf(t, buf) {
		if strings.HasPrefix(l, "stdout: == ") {
			headers = append(headers, l)
		}
	}

	if want := []string{"stdout: == b-mgmt ==", "stdout: == a-ocf =="}; !slices.Equal(headers, want) {
		t.Fatalf("environments reported %q, want %q in repository order", headers, want)
	}
}

func TestGenesisInfoReturnsGenesisExitCode(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"ocf": {"broken"}})
	g.env = "broken"

	j, buf := newTestJob(t)

	code, err := g.run(t.Context(), j)
	if err != nil || code != 3 {
		t.Fatalf("run = %d, %v, want 3 and no error", code, err)
	}

	got := outputOf(t, buf)
	if !slices.Contains(got, "stderr: [FATAL] cannot read broken") || !slices.Contains(got, "stdout: partial report for broken") {
		t.Errorf("output %q lacks Genesis's own lines", got)
	}

	if last := got[len(got)-1]; last != "step_finished genesis.info failed" {
		t.Errorf("last record %q, want a failed step", last)
	}
}

func TestGenesisInfoKeepsGoingAfterAFailure(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"ocf": {"broken", "fine"}})

	j, buf := newTestJob(t)

	code, err := g.run(t.Context(), j)
	if err != nil || code != 3 {
		t.Fatalf("run = %d, %v, want the first failure, 3", code, err)
	}

	if !slices.Contains(outputOf(t, buf), "stdout: fine info in ocf") {
		t.Errorf("the environment after the failure was not reported:\n%s", buf)
	}
}

func TestGenesisInfoStopsRunningGenesisOnCancel(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"ocf": {"slow"}})
	g.env = "slow"

	j, _ := newTestJob(t)

	go func() {
		// The fake leaves a file beside itself and then waits, so a cancel
		// after that file appears reaches a Genesis that is running.
		bin, _ := g.lookPath("genesis")

		for {
			_, err := os.Stat(bin + ".started")
			if err == nil {
				break
			}

			time.Sleep(10 * time.Millisecond)
		}

		j.cancel()
	}()

	start := time.Now()

	_, err := g.run(t.Context(), j)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("run = %v, want ErrCanceled", err)
	}

	if took := time.Since(start); took > verbs[verbGenesisInfo].cancelBudget {
		t.Fatalf("the cancel took %s, longer than the %s budget", took, verbs[verbGenesisInfo].cancelBudget)
	}
}

// A process that genesis left running, however long it holds the output,
// takes nothing from the report.
func TestGenesisInfoIsCompleteBesideALeftover(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"ocf": {"leftover"}})
	g.env = "leftover"

	bin, _ := g.lookPath("genesis")
	killLeftover(t, filepath.Dir(bin))

	j, buf := newTestJob(t)
	start := time.Now()

	code, err := g.run(t.Context(), &stallingJob{Job: j, at: "[FATAL] report ", stall: genesisPipeGrace + time.Second})
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("the run took %s, as long as the leftover lived", took)
	}

	if err := syscall.Kill(leftoverPID(t, filepath.Dir(bin)), 0); err != nil {
		t.Errorf("the leftover is gone: %v", err)
	}

	got := outputOf(t, buf)
	if n := len(streamLines(got, "stdout")); n != 3001 {
		t.Errorf("%d stdout lines, want the heading and 3000", n)
	}

	held := "a process that genesis left running held its output open, which was closed 2s after genesis exited"
	if errs := streamLines(got, "stderr"); !slices.Equal(errs, []string{held}) {
		t.Errorf("stderr lines %q, want %q", errs, held)
	}
}

// A cancel ends the wait for output that a leftover holds, well inside the
// verb's cancel budget, whether genesis has exited or not.
func TestGenesisInfoACancelEndsTheWaitOnALeftover(t *testing.T) {
	t.Parallel()

	for _, env := range []string{"leftover-slow", "flood"} {
		t.Run(env, func(t *testing.T) {
			t.Parallel()

			g := deploymentsWith(t, map[string][]string{"ocf": {env}})
			g.env = env

			bin, _ := g.lookPath("genesis")
			dir := filepath.Dir(bin)
			killLeftover(t, dir)

			j, _ := newTestJob(t)
			done := make(chan error, 1)

			go func() {
				_, err := g.run(t.Context(), slowJob{jobRuntime: j, each: 20 * time.Millisecond})
				done <- err
			}()

			for range 500 {
				if _, err := os.Stat(bin + ".started"); err == nil {
					break
				}

				time.Sleep(10 * time.Millisecond)
			}

			time.Sleep(300 * time.Millisecond)

			canceled := time.Now()

			j.cancelWithin(verbs[verbGenesisInfo].cancelBudget)

			select {
			case err := <-done:
				t.Logf("the run ended %s after the cancel", time.Since(canceled))

				if !errors.Is(err, ErrCanceled) {
					t.Errorf("run = %v, want ErrCanceled", err)
				}
			case <-time.After(verbs[verbGenesisInfo].cancelBudget / 2):
				t.Errorf("the run had not ended %s after the cancel", verbs[verbGenesisInfo].cancelBudget/2)
				_ = syscall.Kill(leftoverPID(t, dir), syscall.SIGKILL)
				<-done
			}
		})
	}
}

// A line too long to hold ends the reading of a stream, and the run still
// ends, with the rest of the output read and dropped.
func TestGenesisInfoEndsAfterALineTooLong(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"ocf": {"huge"}})
	g.env = "huge"

	j, buf := newTestJob(t)

	code, err := g.run(t.Context(), j)
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	if last := outputOf(t, buf); last[len(last)-1] != "step_finished genesis.info succeeded" {
		t.Errorf("last record %q, want a step that succeeded", last[len(last)-1])
	}
}

// leftoverPID is the process id that a fake wrote in dir.
func leftoverPID(t *testing.T, dir string) int {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(dir, "leftover-pid")) //nolint:gosec // the test's own file
	must(t, err)

	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	must(t, err)

	return pid
}

func TestGenesisInfoRefusesWithoutGenesis(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"ocf": {"lab-a"}})
	g.lookPath = func(string) (string, error) { return "", exec.ErrNotFound }

	j, buf := newTestJob(t)

	code, err := g.run(t.Context(), j)
	if err != nil || code != 1 {
		t.Fatalf("run = %d, %v, want 1 and no error", code, err)
	}

	got := outputOf(t, buf)
	if len(got) != 3 || !strings.HasPrefix(got[1], "stderr: genesis is not on this host's PATH") {
		t.Fatalf("output %q does not refuse for a missing genesis", got)
	}

	if got[2] != "step_finished genesis.info failed" {
		t.Errorf("last record %q, want a failed step", got[2])
	}
}

func TestGenesisInfoRefusesAnUnknownEnvironment(t *testing.T) {
	t.Parallel()

	for _, env := range []string{"nope", "-x", "../ocf/lab-a", "lab-a;ls"} {
		g := deploymentsWith(t, map[string][]string{"ocf": {"lab-a"}})
		g.env = env

		j, buf := newTestJob(t)

		code, err := g.run(t.Context(), j)
		if err != nil || code != 1 {
			t.Fatalf("env %q: run = %d, %v, want 1", env, code, err)
		}

		for _, l := range outputOf(t, buf) {
			if strings.HasPrefix(l, "stdout: ") {
				t.Errorf("env %q: Genesis ran: %s", env, l)
			}
		}
	}
}

func TestGenesisInfoRefusesAnEmptyDeployments(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, nil)

	j, _ := newTestJob(t)

	if code, err := g.run(t.Context(), j); err != nil || code != 1 {
		t.Fatalf("run = %d, %v, want 1", code, err)
	}

	g.deployments = filepath.Join(t.TempDir(), "missing")

	if code, err := g.run(t.Context(), j); err != nil || code != 1 {
		t.Fatalf("run with no directory = %d, %v, want 1", code, err)
	}
}

func TestOnlyTheGenesisEnvironmentPasses(t *testing.T) {
	t.Parallel()

	got := passedEnv(map[string]string{"PATH": "/evil", "LD_PRELOAD": "x", envGenesisEnv: "lab-a"})
	if want := []string{envGenesisEnv + "=lab-a"}; !slices.Equal(got, want) {
		t.Fatalf("passedEnv = %q, want %q", got, want)
	}

	if got := passedEnv(nil); len(got) != 0 {
		t.Fatalf("passedEnv of nothing = %q", got)
	}
}

// A signed request for genesis.info runs through the wrapper, into a verb
// process, and out as the stream, with the environment the request names.
func TestGenesisInfoRunsThroughTheWrapper(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"ocf": {"lab-a", "lab-b"}})
	bin, _ := g.lookPath("genesis")

	req := goodRequest()
	req.Verb = verbGenesisInfo
	req.Env = map[string]string{envGenesisEnv: "lab-a", "PATH": "/evil"}

	rc := newRun(t, storeWith(t, liveRecord()), spoolRoot(t), signedRequest(t, req))
	rc.opts.start = reexec{env: []string{
		envDeploymentsDir + "=" + g.deployments,
		"PATH=" + filepath.Dir(bin) + ":" + os.Getenv("PATH"),
	}}.start

	if err := rc.run(t); err != nil {
		t.Fatalf("Run = %v:\n%s", err, rc.stdout)
	}

	var lines []string

	for _, r := range records(t, rc.stdout.Bytes()) {
		if r.Kind == progress.KindLog {
			lines = append(lines, bodyOf[progress.LogBody](t, r).Line)
		}
	}

	// Genesis's two streams are read side by side, so their order between
	// them is not fixed.
	slices.Sort(lines)

	if want := []string{"== lab-a ==", "lab-a info in ocf", "note for lab-a"}; !slices.Equal(lines, want) {
		t.Fatalf("the job logged %q, want %q", lines, want)
	}
}

// A kit's info hook prints the director's credentials, and the job's log
// is a log file, so the verb keeps each key but withholds its value, and
// withholds every line that is not a key or plain prose.
func TestGenesisInfoWithholdsCredentials(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"bosh": {"creds"}})
	g.env = "creds"

	j, buf := newTestJob(t)

	code, err := g.run(t.Context(), j)
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	got := outputOf(t, buf)

	for _, l := range got {
		if strings.Contains(l, testInfoPassword) || strings.Contains(l, "MIIEpAIBAAKCAQEA") {
			t.Errorf("the job's log holds a credential: %q", l)
		}
	}

	var stdout, stderr []string

	for _, l := range got {
		if line, ok := strings.CutPrefix(l, "stdout: "); ok {
			stdout = append(stdout, line)
		}

		if line, ok := strings.CutPrefix(l, "stderr: "); ok {
			stderr = append(stderr, line)
		}
	}

	if want := []string{
		"== creds ==",
		"BOSH Director credentials",
		"       url: https://192.0.2.64:25555",
		"  username: [withheld]",
		"  password: [withheld]",
		"[4 lines withheld]",
		"   version: 282.0.3",
		"password: [withheld]",
		"url: [withheld]",
		"[1 line withheld]",
		"Access to the director:",
		"",
	}; !slices.Equal(stdout, want) {
		t.Errorf("stdout\n%q\nwant\n%q", stdout, want)
	}

	if want := []string{"credhub password: [withheld]"}; !slices.Equal(stderr, want) {
		t.Errorf("stderr %q, want %q", stderr, want)
	}
}
