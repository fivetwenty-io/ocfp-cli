//go:build unix

package jobexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/version"
)

const testMgmtBloc = "ocfp-lab-x"

// mgmtFakeGenesis is a stand-in for genesis in the tests of the mgmt
// director verb. It records each call's arguments after the env's name in
// calls, and its environment and directory, and acts on the deploy cache
// and manifest store the way genesis does. A file fail-<command> under
// GENESIS_FAKE_OUT makes that command fail, and slow-deploy makes the
// deploy wait for an interrupt in a child process that it runs in the
// foreground, as genesis runs bosh.
const mgmtFakeGenesis = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
env="$1"
shift
printf '%s\n' "$*" >> "$out/calls"
env > "$out/env"
pwd > "$out/pwd"
cmd="$1"
case "$cmd" in
deploy)
	cache=".genesis/deploy-cache/$env"
	mkdir -p "$cache"
	from=""
	prev=""
	for a in "$@"; do
		[ "$prev" = "--STATE-FILE-PATH" ] && from="$a"
		prev="$a"
	done
	[ -n "$from" ] && cp "$from" "$out/started-from"
	echo '{"deploying":true}' > "$cache/$env-state.json"
	echo manifest > "$cache/$env.yml"
	if [ -f "$out/slow-deploy" ]; then
		echo $$ > "$out/genesis-pid"
		trap 'echo interrupted > "$out/genesis-interrupted"; exit 130' INT
		sh -c 'echo $$ > "$1/child-pid"; trap "echo interrupted > \"$1/child-interrupted\"; exit 130" INT; echo started > "$1/started"; while :; do sleep 0.05; done' sh "$out"
		exit $?
	fi
	if [ -f "$out/fail-deploy" ]; then
		mkdir -p .genesis/manifests
		cp "$cache/$env-state.json" ".genesis/manifests/$env-state.json"
		echo "create-env failed" >&2
		exit 4
	fi
	mkdir -p .genesis/manifests
	echo '{"deployed":true}' > ".genesis/manifests/$env-state.json"
	echo manifest > ".genesis/manifests/$env.yml"
	rm -rf "$cache"
	echo "deployed $env"
	;;
bosh)
	sub="$2"
	if [ -f "$out/fail-bosh-$sub" ]; then
		echo "bosh $sub failed" >&2
		exit 5
	fi
	case "$sub" in
	stemcells)
		if [ -f "$out/stemcells.json" ]; then
			cat "$out/stemcells.json"
		else
			echo '{"Tables":[{"Rows":[]}]}'
		fi
		;;
	upload-stemcell)
		for a in "$@"; do last="$a"; done
		[ -f "$last" ] && cp "$last" "$out/uploaded.tgz"
		[ -f "$out/after-upload.json" ] && cp "$out/after-upload.json" "$out/stemcells.json"
		echo "uploaded"
		;;
	env)
		if [ -f "$out/director.json" ]; then
			cat "$out/director.json"
		else
			echo '{"Tables":[{"Rows":[{"name":"lab-x-mgmt","uuid":"0f6e8f7a-uuid","version":"282.0.3 (00000000)","user":"admin"}]}]}'
		fi
		;;
	*)
		echo "bosh $sub for $env"
		;;
	esac
	;;
*)
	if [ -f "$out/fail-$cmd" ]; then
		echo "genesis $cmd failed" >&2
		exit 4
	fi
	if [ "$cmd" = info ]; then
		` + testInfoCredentials + `
	fi
	echo "$cmd for $env"
	;;
esac
`

// testMgmtVault is a bloc vault that holds what the env file needs.
type testMgmtVault struct{ bloc string }

func (v testMgmtVault) GetAll(p string) (map[string]any, error) {
	base := "secret/config/" + v.bloc + "/mgmt/"

	switch strings.TrimPrefix(p, base) {
	case "net/subnets/infra":
		return map[string]any{"gateway": "192.0.2.1"}, nil
	case "net/subnets/infra/reserved-ips":
		return map[string]any{"bosh_ip": "192.0.2.4"}, nil
	case "cpi/pve":
		return map[string]any{
			"node": "pve-0", "network_bridge": "ocfp", "vm_storage": "local-lvm",
			"disk_storage": "local-lvm", "stemcell_storage": "local", "iso_storage": "local",
			"vmid_range_start": "3200", "api_token": "u@pve!t=s",
		}, nil
	}

	return nil, fmt.Errorf("%w at path %s", vault.ErrSecretNotFound, p)
}

// List finds no deploy records, as for an env Genesis never deployed.
func (testMgmtVault) List(string) ([]string, error) { return nil, nil }

func testMgmtInputs(bloc string) (mgmtenv.Inputs, error) {
	return mgmtenv.Inputs{Bloc: bloc, Kit: "bosh", Vault: testMgmtVault{bloc: bloc}, Pins: mgmtenv.PVEPins(), Pools: testPools}, nil
}

// testPools lists a node whose local directory pool can hold stemcells.
func testPools(pvepool.Conn, string) ([]pvepool.Pool, error) {
	return []pvepool.Pool{{Name: "local", Type: "dir", Content: []string{"import", "iso"}, Active: true, Enabled: true}}, nil
}

// nfsPools lists a node whose local directory pool cannot hold
// stemcells, and whose NFS pool can.
func nfsPools(pvepool.Conn, string) ([]pvepool.Pool, error) {
	return []pvepool.Pool{
		{Name: "local", Type: "dir", Content: []string{"iso"}, Active: true, Enabled: true},
		{Name: "nfs-images", Type: "nfs", Content: []string{"images", "import"}, Shared: true, Active: true, Enabled: true},
	}, nil
}

func TestMgmtCreateNamesTheStemcellPoolItPicked(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repo, ".git"), 0o700))
	f.m.inputs = func(bloc string) (mgmtenv.Inputs, error) {
		in, err := testMgmtInputs(bloc)
		in.Pools = nfsPools

		return in, err
	}

	_, got := runMgmt(t, f)

	if msg := got.finished("render").Message; !strings.Contains(msg, "stemcell pool nfs-images") {
		t.Errorf("render finished %q, want it to name the picked pool", msg)
	}
}

func TestMgmtCreateNamesNoPoolItKept(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repo, ".git"), 0o700))

	_, got := runMgmt(t, f)

	if msg := got.finished("render").Message; msg != "rendered ocfp-lab-x-mgmt.yml from the bloc config and vault" {
		t.Errorf("render finished %q", msg)
	}
}

// writeMgmtFake writes the fake genesis into dir and returns its path.
func writeMgmtFake(t *testing.T, dir string) string {
	t.Helper()

	bin := filepath.Join(dir, "genesis")
	must(t, os.MkdirAll(dir, 0o700))
	writeFake(t, bin, mgmtFakeGenesis)

	return bin
}

// mgmtFake is the verb against a deployments directory, state home, and
// fake genesis of the test's own.
type mgmtFake struct {
	m mgmtCreate

	// running is what the check for a running create-env finds.
	running []mgmtProc

	pins mgmtenv.Pins

	// tarball is what the stemcell's URL serves, and fetches counts the
	// downloads.
	tarball []byte
	fetches int

	out    string
	repo   string
	state  string
	commit []string

	mu        sync.Mutex
	answering []string
}

func mgmtCreateWith(t *testing.T) *mgmtFake {
	t.Helper()

	dir := t.TempDir()
	bin := writeMgmtFake(t, filepath.Join(dir, "bin"))
	deployments := filepath.Join(dir, "deployments")
	out := filepath.Join(dir, "out")

	must(t, os.MkdirAll(filepath.Join(deployments, mgmtRepo, ".genesis"), 0o700))
	must(t, os.MkdirAll(out, 0o700))

	f := &mgmtFake{out: out, repo: filepath.Join(deployments, mgmtRepo), state: filepath.Join(dir, "state", "mgmt", testMgmtBloc+"-mgmt")}

	f.m = mgmtCreate{
		genesis: genesisRun{
			budget:      5 * time.Second,
			margin:      time.Second,
			lookPath:    func(string) (string, error) { return bin, nil },
			deployments: deployments,
			environ: []string{
				"PATH=" + os.Getenv("PATH"),
				fakeOutEnv + "=" + out,
				envFixOnDeploy + "=ask",
				envGenesisEnv + "=other",
				VerbChildEnv + "=1",
			},
			interrupter: interruptGenesisAlone,
		},
		stateHome: filepath.Join(dir, "state"),
		bloc:      func() (string, error) { return testMgmtBloc, nil },
		inputs: func(bloc string) (mgmtenv.Inputs, error) {
			in, err := testMgmtInputs(bloc)
			in.Pins = f.pins

			return in, err
		},
		pve: func(pvepool.Conn) (leftover.Getter, error) { return noVMs(), nil },
		fetch: func(_ context.Context, _ string, w io.Writer) error {
			f.fetches++
			_, err := w.Write(f.tarball)

			return err
		},
		probe: func(_ context.Context, addr string) bool {
			f.mu.Lock()
			defer f.mu.Unlock()

			return slices.Contains(f.answering, addr[strings.LastIndex(addr, ":")+1:])
		},
		procs:     func() ([]mgmtProc, error) { return nil, nil },
		boshProcs: func() ([]mgmtProc, error) { return f.running, nil },
		commit: func(_ context.Context, repo, file string) error {
			f.commit = append(f.commit, filepath.Base(repo)+"/"+file)

			return nil
		},
		self: os.Getpid(),
	}

	var sum string

	f.tarball, sum = stemcellTarball(t, testStemcellMF)
	f.pins = mgmtenv.Pins{StemcellURL: "https://stemcells.example.org/noble.tgz", StemcellSHA1: sum}
	f.listStemcell(t, "after-upload.json")

	return f
}

// answer makes the ports named answer.
func (f *mgmtFake) answer(ports ...string) {
	f.mu.Lock()
	f.answering = ports
	f.mu.Unlock()
}

// calls returns the genesis calls the fake recorded, or none.
func (f *mgmtFake) calls(t *testing.T) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.out, "calls")) //nolint:gosec // the test's own file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	must(t, err)

	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func (f *mgmtFake) touch(t *testing.T, name string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(f.out, name), nil, 0o600))
}

func (f *mgmtFake) envFile() string {
	return filepath.Join(f.repo, testMgmtBloc+"-mgmt.yml")
}

// mgmtRecords are the events and log lines of a test job.
type mgmtRecords struct {
	events []progress.Event
	logs   []string
}

func mgmtRecordsOf(t *testing.T, buf *bytes.Buffer) mgmtRecords {
	t.Helper()

	var out mgmtRecords

	for _, r := range records(t, append(headerLine(t), buf.Bytes()...))[1:] {
		switch r.Kind { //nolint:exhaustive // a test reads two kinds
		case progress.KindLog:
			l := bodyOf[progress.LogBody](t, r)
			out.logs = append(out.logs, l.Stream+": "+l.Line)
		case progress.KindEvent:
			out.events = append(out.events, bodyOf[progress.Event](t, r))
		}
	}

	return out
}

// steps returns each step record as "kind step outcome".
func (r mgmtRecords) steps() []string {
	var out []string

	for _, e := range r.events {
		if e.Kind == progress.EventStepStarted || e.Kind == progress.EventStepFinished {
			out = append(out, strings.TrimSpace(string(e.Kind)+" "+e.Step+" "+e.Outcome))
		}
	}

	return out
}

// finished returns the step_finished record of step.
func (r mgmtRecords) finished(step string) progress.Event {
	for _, e := range r.events {
		if e.Kind == progress.EventStepFinished && e.Step == step {
			return e
		}
	}

	return progress.Event{}
}

func (r mgmtRecords) warnings() []string {
	var out []string

	for _, e := range r.events {
		if e.Kind == progress.EventWarning {
			out = append(out, e.Message)
		}
	}

	return out
}

func runMgmt(t *testing.T, f *mgmtFake) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.m.create(t.Context(), j)
	if err != nil {
		t.Fatalf("create = %d, %v", code, err)
	}

	return code, mgmtRecordsOf(t, buf)
}

// wantRefused checks that the run refused at step with code, the way R2
// carries a refusal: a warning, a line on stderr, and the failed step's
// message, each reading "CODE: reason", and exit code 1.
func wantRefused(t *testing.T, code int, got mgmtRecords, step, refusal string) {
	t.Helper()

	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}

	fin := got.finished(step)
	if fin.Outcome != outcomeFailed || !strings.HasPrefix(fin.Message, refusal+": ") {
		t.Errorf("step %s finished %q %q, want failed with %s", step, fin.Outcome, fin.Message, refusal)
	}

	if !slices.Contains(got.warnings(), fin.Message) {
		t.Errorf("warnings %q lack %q", got.warnings(), fin.Message)
	}

	if !slices.Contains(got.logs, "stderr: "+fin.Message) {
		t.Errorf("logs %q lack the refusal on stderr", got.logs)
	}

	if strings.Contains(fin.Message, "192.0.2.") {
		t.Errorf("the refusal %q names an address from vault", fin.Message)
	}
}

func TestMgmtCreateRunsSecretsBeforeTheDeploy(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repo, ".git"), 0o700))

	code, got := runMgmt(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantSteps := []string{
		"step_started render", "step_finished render succeeded",
		"step_started preflight", "step_finished preflight succeeded",
		"step_started secrets", "step_finished secrets succeeded",
		"step_started deploy", "step_finished deploy succeeded",
	}
	if !slices.Equal(got.steps()[:len(wantSteps)], wantSteps) {
		t.Errorf("steps %q", got.steps())
	}

	if calls := f.calls(t); !slices.Equal(calls[:2], []string{"add-secrets", "deploy --yes --redact"}) {
		t.Errorf("genesis calls %q", calls)
	}

	data, err := os.ReadFile(f.envFile())
	must(t, err)

	if err := mgmtenv.Check("env", data); err != nil || !bytes.Contains(data, []byte("pve_vmid_range_start: 3200")) {
		t.Errorf("env file %q, %v", data, err)
	}

	if !slices.Equal(f.commit, []string{"bosh/ocfp-lab-x-mgmt.yml"}) {
		t.Errorf("commits %q", f.commit)
	}
}

// Genesis never runs with fix_on_deploy other than never, and no argument
// ever asks it to fix checks.
func TestMgmtCreateRunsGenesisWithoutFixing(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)

	if code, got := runMgmt(t, f); code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	env := (genesisFake{out: f.out}).recorded(t, "env")
	if !slices.Contains(env, envFixOnDeploy+"=never") || slices.Contains(env, envFixOnDeploy+"=ask") {
		t.Errorf("genesis ran with %q", env)
	}

	for _, kv := range env {
		if strings.HasPrefix(kv, envGenesisEnv+"=") || strings.HasPrefix(kv, VerbChildEnv+"=") {
			t.Errorf("genesis inherited %s", kv)
		}
	}

	for _, call := range f.calls(t) {
		for _, a := range strings.Fields(call) {
			if a == "-F" || a == "--fix-checks" || a == "--fix" {
				t.Errorf("genesis ran with %s in %q", a, call)
			}
		}
	}

	if pwd := (genesisFake{out: f.out}).recorded(t, "pwd"); len(pwd) != 1 || filepath.Base(pwd[0]) != mgmtRepo {
		t.Errorf("genesis ran in %q", pwd)
	}
}

func TestMgmtCreateRefusesAHandEditedEnvFile(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	must(t, os.WriteFile(f.envFile(), []byte("---\nmine: true\n"), 0o600))

	code, got := runMgmt(t, f)
	wantRefused(t, code, got, mgmtStepPreflight, mgmtenv.CodeEnvHandEdited)

	if calls := f.calls(t); len(calls) != 0 {
		t.Errorf("genesis ran %q", calls)
	}

	if data, _ := os.ReadFile(f.envFile()); string(data) != "---\nmine: true\n" {
		t.Errorf("the hand-edited file now holds %q", data)
	}
}

func TestMgmtCreateRefusesAMissingVaultKey(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.m.inputs = func(bloc string) (mgmtenv.Inputs, error) {
		in, err := testMgmtInputs(bloc)
		in.Vault = testMgmtVault{bloc: "other"}

		return in, err
	}

	code, got := runMgmt(t, f)
	wantRefused(t, code, got, mgmtStepRender, mgmtenv.CodeConfigMissing)

	if _, err := os.Stat(f.envFile()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an env file was written: %v", err)
	}
}

// The preflight reads Genesis's deploy records from the bloc's vault, so a
// vault it cannot list them in stops the run before anything is written.
func TestMgmtCreateFailsOnAVaultWithoutDeployRecords(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.m.inputs = func(bloc string) (mgmtenv.Inputs, error) {
		in, err := testMgmtInputs(bloc)
		in.Vault = struct{ mgmtenv.VaultReader }{in.Vault}

		return in, err
	}

	code, got := runMgmt(t, f)
	if fin := got.finished(mgmtStepRender); code != 1 || fin.Outcome != outcomeFailed || !strings.Contains(fin.Message, "cannot list deploy records") {
		t.Errorf("exit code %d, render finished %q %q", code, fin.Outcome, fin.Message)
	}

	if _, err := os.Stat(f.envFile()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an env file was written: %v", err)
	}
}

func TestMgmtCreateRefusesABlocItCannotRead(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.m.bloc = func() (string, error) { return "", errors.New("/etc/bloc-worker/bloc: no such file") }

	code, got := runMgmt(t, f)
	wantRefused(t, code, got, mgmtStepRender, mgmtenv.CodeConfigMissing)
}

func TestMgmtCreateStopsWhenSecretsFail(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.touch(t, "fail-add-secrets")

	code, got := runMgmt(t, f)
	if code != 4 || got.finished(mgmtStepSecrets).Outcome != outcomeFailed {
		t.Errorf("exit code %d, steps %q, want 4 at a failed secrets step", code, got.steps())
	}

	if calls := f.calls(t); !slices.Equal(calls, []string{"add-secrets"}) {
		t.Errorf("genesis calls %q", calls)
	}
}

// A failed create-env leaves its state, which the run copies out, and the
// next run starts from Genesis's kept copy of it with the cache cleared.
func TestMgmtCreateKeepsTheStateOfAFailedDeploy(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.touch(t, "fail-deploy")

	// The refusal's code and the deploy's exit code are the operator's
	// reason, and the deploy's own output stays in the job's log.
	code, got := runMgmt(t, f)
	wantRefused(t, code, got, mgmtStepDeploy, mgmtenv.CodeDeployFailed)

	if msg := got.finished(mgmtStepDeploy).Message; !strings.HasPrefix(msg, mgmtenv.CodeDeployFailed+": genesis deploy exited 4 for "+testMgmtBloc+"-mgmt") {
		t.Errorf("deploy finished %q", msg)
	}

	if !slices.Contains(got.logs, "stderr: create-env failed") {
		t.Errorf("logs %q lack the deploy's own output", got.logs)
	}

	rescues, err := filepath.Glob(filepath.Join(f.state, mgmtAttemptPrefix+"*", testMgmtBloc+"-mgmt-state.json"))
	must(t, err)

	if len(rescues) != 1 {
		t.Fatalf("rescue copies %q", rescues)
	}

	if ok, _ := fileExists(filepath.Join(f.state, "deployed")); ok {
		t.Error("a failed deploy left the deployed marker")
	}

	must(t, os.Remove(filepath.Join(f.out, "fail-deploy")))
	f.answer(mgmtAgentPort)

	code, got = runMgmt(t, f)
	if code != 0 {
		t.Fatalf("second run exit code %d: %q", code, got.logs)
	}

	calls := f.calls(t)
	deploys := slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return !strings.HasPrefix(c, "deploy") })
	if last := deploys[len(deploys)-1]; len(deploys) != 2 || !strings.HasPrefix(last, "deploy --yes --redact --clear --STATE-FILE-PATH "+f.state+"/"+mgmtAttemptPrefix) {
		t.Errorf("second deploy %q", last)
	}

	if from := (genesisFake{out: f.out}).recorded(t, "started-from"); !slices.Equal(from, []string{`{"deploying":true}`}) {
		t.Errorf("the deploy started from %q", from)
	}
}

// R4: a run after a deploy that succeeded, but whose stemcell upload
// failed, goes on at the stemcell step and leaves the env file as it is.
// Once its gate passes, a further run refuses to build the director again.
func TestMgmtCreateResumesADeployedDirector(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.touch(t, "fail-bosh-upload-stemcell")

	if code, got := runMgmt(t, f); code != 5 || got.finished(mgmtStepDeploy).Outcome != outcomeSucceeded {
		t.Fatalf("first run exit code %d: %q", code, got.steps())
	}

	if ok, _ := fileExists(filepath.Join(f.state, "deployed")); !ok {
		t.Error("a deploy that succeeded left no deployed marker")
	}

	before := len(f.calls(t))

	f.answer(mgmtDirectorPort)
	must(t, os.Remove(filepath.Join(f.out, "fail-bosh-upload-stemcell")))
	must(t, os.WriteFile(f.envFile(), []byte("---\nmine: true\n"), 0o600))

	code, got := runMgmt(t, f)
	if code != 0 {
		t.Fatalf("resume exit code %d: %q", code, got.logs)
	}

	for _, step := range []string{mgmtStepSecrets, mgmtStepDeploy} {
		if fin := got.finished(step); fin.Outcome != outcomeSucceeded || !strings.Contains(fin.Message, "skipped") {
			t.Errorf("step %s finished %q %q, want skipped", step, fin.Outcome, fin.Message)
		}
	}

	if calls := f.calls(t)[before:]; slices.ContainsFunc(calls, func(c string) bool {
		return c == "add-secrets" || strings.HasPrefix(c, "deploy")
	}) {
		t.Errorf("the resume ran %q", calls)
	}

	if data, _ := os.ReadFile(f.envFile()); string(data) != "---\nmine: true\n" {
		t.Errorf("the resume rewrote the env file: %q", data)
	}

	code, got = runMgmt(t, f)
	wantRefused(t, code, got, mgmtStepPreflight, mgmtenv.CodeDirectorExists)
}

func TestMgmtCreateWarnsWhenTheCommitFails(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repo, ".git"), 0o700))
	f.m.commit = func(context.Context, string, string) error { return errors.New("git commit: exit status 1") }

	code, got := runMgmt(t, f)
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}

	if w := got.warnings(); len(w) != 1 || !strings.Contains(w[0], "not committed") {
		t.Errorf("warnings %q", w)
	}
}

// The job asks the Proxmox VE that vault names, with vault's token, and
// runs no Genesis once a VM of an earlier director is found there.
func TestMgmtCreateRefusesASecondDirector(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)

	var asked pvepool.Conn

	f.m.pve = func(c pvepool.Conn) (leftover.Getter, error) {
		asked = c

		return oldDirector(testMgmtBloc + "-mgmt"), nil
	}

	code, got := runMgmt(t, f)
	wantRefused(t, code, got, mgmtStepPreflight, mgmtenv.CodeVMExists)

	if asked.APIToken != "u@pve!t=s" || asked.Host == "" || asked.Port == 0 {
		t.Errorf("asked %+v, want vault's token and an address", asked.Redacted())
	}

	if calls := f.calls(t); len(calls) != 0 {
		t.Errorf("genesis ran %q", calls)
	}

	if _, err := os.Stat(f.envFile()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused run wrote the env file: %v", err)
	}
}

func TestMgmtCreateWarnsOfAnUncheckedDirector(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repo, ".git"), 0o700))
	f.m.pve = func(pvepool.Conn) (leftover.Getter, error) {
		return pveAnswers{pveVMs: `[]`, pveRights: `{}`}, nil
	}

	code, got := runMgmt(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if w := got.warnings(); len(w) != 1 || !strings.Contains(w[0], "VM.Audit") {
		t.Errorf("warnings %q", w)
	}
}

// listStemcell makes the fake director list the test's stemcell, now or
// once it is uploaded.
func (f *mgmtFake) listStemcell(t *testing.T, name string) {
	t.Helper()

	data := `{"Tables":[{"Rows":[{"name":"bosh-openstack-kvm-ubuntu-noble","version":"1.647*","cid":"sc-1"}]}]}`
	must(t, os.WriteFile(filepath.Join(f.out, name), []byte(data), 0o600))
}

func TestMgmtCreateUploadsThePinnedStemcell(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)

	code, got := runMgmt(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	calls := f.calls(t)
	upload := calls[slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "bosh upload-stemcell") })]
	prefix := "bosh upload-stemcell -n --sha1=" + f.pins.StemcellSHA1 + " " + f.state + "/" + mgmtAttemptPrefix

	if !slices.Contains(calls, "bosh stemcells --json") || !strings.HasPrefix(upload, prefix) || !strings.HasSuffix(upload, "/"+mgmtTarball) {
		t.Errorf("genesis calls %q", calls)
	}

	if up, _ := os.ReadFile(filepath.Join(f.out, "uploaded.tgz")); !bytes.Equal(up, f.tarball) { //nolint:gosec // the test's own file
		t.Error("genesis did not get the downloaded tarball")
	}

	if _, err := os.Stat(strings.Fields(upload)[4]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the tarball is still there: %v", err)
	}

	if fin := got.finished(mgmtStepStemcell); fin.Message != "uploaded stemcell bosh-openstack-kvm-ubuntu-noble/1.647" {
		t.Errorf("stemcell step finished %q", fin.Message)
	}

	if rec, err := readStemcellRecord(filepath.Join(f.state, "stemcell-"+f.pins.StemcellSHA1+".json")); err != nil || rec == nil {
		t.Errorf("no stemcell record: %v", err)
	}
}

// The director lists no sha1, so a director that lists the stemcell is
// trusted once a run has read the stemcell's name and version for its sha1.
func TestMgmtCreateSkipsAStemcellTheDirectorHas(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.touch(t, "fail-info")

	if code, got := runMgmt(t, f); code != 1 || f.fetches != 1 {
		t.Fatalf("first run exit code %d, %d downloads: %q", code, f.fetches, got.logs)
	}

	f.answer(mgmtDirectorPort)
	must(t, os.Remove(filepath.Join(f.out, "fail-info")))

	code, got := runMgmt(t, f)
	if code != 0 {
		t.Fatalf("second run exit code %d: %q", code, got.logs)
	}

	if f.fetches != 1 {
		t.Errorf("the second run downloaded the stemcell again")
	}

	if n := len(slices.DeleteFunc(f.calls(t), func(c string) bool { return !strings.HasPrefix(c, "bosh upload-stemcell") })); n != 1 {
		t.Errorf("%d uploads, want 1", n)
	}

	if fin := got.finished(mgmtStepStemcell); fin.Message != "the director already has stemcell bosh-openstack-kvm-ubuntu-noble/1.647" {
		t.Errorf("stemcell step finished %q", fin.Message)
	}
}

// With no record of the stemcell, the run downloads it to learn its name
// and version, and then leaves out an upload the director does not need.
func TestMgmtCreateChecksTheTarballBeforeSkippingTheUpload(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.listStemcell(t, "stemcells.json")

	if code, got := runMgmt(t, f); code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if f.fetches != 1 || slices.ContainsFunc(f.calls(t), func(c string) bool { return strings.HasPrefix(c, "bosh upload-stemcell") }) {
		t.Errorf("%d downloads, calls %q", f.fetches, f.calls(t))
	}
}

func TestMgmtCreateRefusesAStemcellWithTheWrongDigest(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.tarball = []byte("not the pinned stemcell")

	code, got := runMgmt(t, f)
	wantRefused(t, code, got, mgmtStepStemcell, mgmtenv.CodeStemcellDigest)

	if strings.Contains(got.finished(mgmtStepStemcell).Message, f.pins.StemcellSHA1) {
		t.Error("the refusal names the pin's value")
	}

	tarballs, err := filepath.Glob(filepath.Join(f.state, mgmtAttemptPrefix+"*", mgmtTarball))
	must(t, err)

	if len(tarballs) != 0 {
		t.Errorf("tarballs left %q", tarballs)
	}

	if slices.ContainsFunc(f.calls(t), func(c string) bool { return strings.HasPrefix(c, "bosh upload-stemcell") }) {
		t.Error("the run uploaded a stemcell it refused")
	}
}

func TestMgmtCreateFailsWhenTheStemcellListFails(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.touch(t, "fail-bosh-stemcells")

	code, got := runMgmt(t, f)
	if code != 5 || got.finished(mgmtStepStemcell).Outcome != outcomeFailed || f.fetches != 0 {
		t.Errorf("exit code %d, steps %q, %d downloads", code, got.steps(), f.fetches)
	}
}

// progressOf returns the step_progress messages of step.
func (r mgmtRecords) progressOf(step string) []string {
	var out []string

	for _, e := range r.events {
		if e.Kind == progress.EventStepProgress && e.Step == step {
			out = append(out, e.Message)
		}
	}

	return out
}

func TestMgmtCreateGateRecordsTheDirector(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)

	code, got := runMgmt(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	want := []string{"director_name=lab-x-mgmt", "director_uuid=0f6e8f7a-uuid", "director_version=282.0.3 (00000000)"}
	if !slices.Equal(got.progressOf(mgmtStepGate), want) {
		t.Errorf("gate progress %q", got.progressOf(mgmtStepGate))
	}

	if fin := got.finished(mgmtStepGate); fin.Outcome != outcomeSucceeded {
		t.Errorf("gate finished %q %q", fin.Outcome, fin.Message)
	}

	calls := f.calls(t)
	if !slices.Equal(calls[len(calls)-3:], []string{"bosh env --json", "bosh stemcells --json", "info"}) {
		t.Errorf("gate calls %q", calls)
	}

	if ok, _ := fileExists(filepath.Join(f.state, "gate-passed")); !ok {
		t.Error("no gate marker")
	}
}

func TestMgmtCreateGateRefusesAnUnfitDirector(t *testing.T) {
	t.Parallel()

	for name, setup := range map[string]func(*testing.T, *mgmtFake){
		"no uuid": func(t *testing.T, f *mgmtFake) {
			t.Helper()
			must(t, os.WriteFile(filepath.Join(f.out, "director.json"), []byte(`{"Tables":[{"Rows":[{"name":"lab-x-mgmt","uuid":""}]}]}`), 0o600))
		},
		"no answer": func(t *testing.T, f *mgmtFake) {
			t.Helper()
			f.touch(t, "fail-bosh-env")
		},
		"stemcell not listed": func(t *testing.T, f *mgmtFake) {
			t.Helper()
			must(t, os.Remove(filepath.Join(f.out, "after-upload.json")))
		},
		"info fails": func(t *testing.T, f *mgmtFake) {
			t.Helper()
			f.touch(t, "fail-info")
		},
	} {
		f := mgmtCreateWith(t)
		setup(t, f)

		code, got := runMgmt(t, f)
		t.Run(name, func(t *testing.T) { wantRefused(t, code, got, mgmtStepGate, mgmtenv.CodeGateFailed) })

		if ok, _ := fileExists(filepath.Join(f.state, "gate-passed")); ok {
			t.Errorf("%s: a failed gate wrote the marker", name)
		}
	}
}

// The mgmt verb in a verb process of its own, with the fake genesis and an
// interrupt that reaches genesis's whole group, as on a host.
//
//nolint:gochecknoglobals // a test registration
var _ = registerMgmtHelper()

// mgmtHelperStateEnv names the state home of the mgmt helper verb.
const mgmtHelperStateEnv = "OCFP_JOBEXEC_MGMT_STATE"

func registerMgmtHelper() bool {
	helperVerbs["mgmt"] = func(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
		run := hostGenesisRun("", nil, mgmtCreateBudget)

		return mgmtCreate{
			genesis:   run,
			stateHome: os.Getenv(mgmtHelperStateEnv),
			bloc:      func() (string, error) { return testMgmtBloc, nil },
			inputs:    testMgmtInputs,
			probe:     func(context.Context, string) bool { return false },
			procs:     func() ([]mgmtProc, error) { return nil, nil },
			boshProcs: func() ([]mgmtProc, error) { return nil, nil },
			fetch:     func(context.Context, string, io.Writer) error { return errors.New("no stemcell in this test") },
			pve:       func(pvepool.Conn) (leftover.Getter, error) { return noVMs(), nil },
			self:      os.Getpid(),
		}.create(ctx, j)
	}

	return true
}

// A cancel during the deploy interrupts genesis's whole group, and the
// create-env state that the deploy left is copied out of the cache.
func TestMgmtCreateCancelInterruptsTheGroupAndKeepsTheState(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	bin := writeMgmtFake(t, filepath.Join(dir, "bin"))
	deployments := filepath.Join(dir, "deployments")
	out := filepath.Join(dir, "out")
	state := filepath.Join(dir, "state")

	must(t, os.MkdirAll(filepath.Join(deployments, mgmtRepo, ".genesis"), 0o700))
	must(t, os.MkdirAll(out, 0o700))
	must(t, os.WriteFile(filepath.Join(out, "slow-deploy"), nil, 0o600))

	proc, err := reexec{env: []string{
		helperVerbEnv + "=mgmt",
		mgmtHelperStateEnv + "=" + state,
		envDeploymentsDir + "=" + deployments,
		"PATH=" + filepath.Dir(bin) + string(os.PathListSeparator) + os.Getenv("PATH"),
		fakeOutEnv + "=" + out,
	}}.start(verbStart{jobID: "job-0001", verb: verbs[verbNoop]})
	must(t, err)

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
		Verb:           verbNoop,
		CancelBudgetMs: verbs[verbNoop].cancelBudget.Milliseconds(),
	}))

	// The verb process renders, plans, and runs add-secrets before the
	// deploy starts, so it gets longer than the fake's usual wait.
	waitForFile(t, filepath.Join(out, "started"), 30*time.Second)

	remaining := int64(20000)
	must(t, writeControl(proc.stdin, control{Type: controlCancel, RemainingMs: &remaining}))

	code, lines := g.wait(t)
	if code != exitVerbFailed {
		t.Errorf("the verb exited %d, want %d: %q", code, exitVerbFailed, lines)
	}

	for _, mark := range []string{"genesis-interrupted", "child-interrupted"} {
		if got := g.recorded(t, mark); !slices.Equal(got, []string{"interrupted"}) {
			t.Errorf("%s holds %q, want the interrupt", mark, got)
		}
	}

	g.wantGone(t, "genesis-pid", "child-pid")

	rescues, err := filepath.Glob(filepath.Join(state, "mgmt", testMgmtBloc+"-mgmt", mgmtAttemptPrefix+"*", testMgmtBloc+"-mgmt-state.json"))
	must(t, err)

	if len(rescues) != 1 {
		t.Fatalf("rescue copies %q, want one", rescues)
	}

	if data, _ := os.ReadFile(rescues[0]); strings.TrimSpace(string(data)) != `{"deploying":true}` { //nolint:gosec // the test's own file
		t.Errorf("the rescue copy holds %q", data)
	}
}

// The public CLI never names the closed product, and none of the mgmt
// verb's files does either. The name is spelled out of its letters here, so
// that this file does not hold it.
func TestMgmtFilesNeverNameTheClosedProduct(t *testing.T) {
	t.Parallel()

	name := []byte{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73}

	files, err := filepath.Glob("mgmt*.go")
	must(t, err)

	if len(files) < 4 {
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

// waitForFile waits up to limit for path to exist.
func waitForFile(t *testing.T, path string, limit time.Duration) {
	t.Helper()

	deadline := time.Now().Add(limit)

	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("%s never appeared", filepath.Base(path))
}
