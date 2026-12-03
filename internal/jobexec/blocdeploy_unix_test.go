//go:build unix

package jobexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// blocFakeGenesis is a stand-in for genesis in the tests of the vault and
// OCF verbs. It records each call's arguments after the env's name, and
// its directory, and answers bosh's list commands from files under
// GENESIS_FAKE_OUT. A deploy writes the files that list the deployment
// that deploy-lists names, and a file fail-<command> makes that command
// fail.
const blocFakeGenesis = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
env="$1"
shift
printf '%s\n' "$*" >> "$out/calls"
pwd >> "$out/pwd"
cmd="$1"
if [ -f "$out/fail-$cmd" ]; then
	echo "genesis $cmd failed" >&2
	exit 4
fi
case "$cmd" in
deploy)
	[ -f "$out/deploy-lists" ] && cp "$out/deploy-lists" "$out/deployments.json"
	[ -f "$out/deploy-vms" ] && cp "$out/deploy-vms" "$out/vms.json"
	echo "deployed $env"
	;;
bosh)
	shift
	[ "$1" = "--self" ] && shift
	sub="$1"
	case "$sub" in
	deployments|vms|stemcells|env)
		if [ -f "$out/$sub.json" ]; then cat "$out/$sub.json"; else echo '{"Tables":[{"Rows":[]}]}'; fi
		;;
	upload-stemcell)
		[ -f "$out/after-upload.json" ] && cp "$out/after-upload.json" "$out/stemcells.json"
		echo uploaded
		;;
	esac
	;;
*)
	echo "$cmd for $env"
	;;
esac
`

const testBlocBloc = "ocfp-lab-y"

// testVaultSecrets is where Genesis keeps the mgmt vault env's secrets in
// the bloc's vault, and testVaultCA the vault's CA certificate there.
const (
	testVaultSecrets = "secret/ocfp/lab/y/mgmt/openbao"
	testVaultCA      = "-----BEGIN CERTIFICATE-----\ntest vault CA\n-----END CERTIFICATE-----\n"
)

// testBlocVault is a bloc vault that holds what both env files need.
type testBlocVault struct{}

func (testBlocVault) GetAll(p string) (map[string]any, error) {
	cpi := map[string]any{
		"node": "pve-0", "network_bridge": "ocfp", "vm_storage": "local-lvm",
		"disk_storage": "local-lvm", "stemcell_storage": "local", "iso_storage": "local",
		"vmid_range_start": "3200",
	}

	if p == testVaultSecrets+"/certs/ca" {
		return map[string]any{"certificate": testVaultCA}, nil
	}

	switch strings.TrimPrefix(p, "secret/config/"+testBlocBloc+"/") {
	case "mgmt/net/subnets/infra/reserved-ips":
		return map[string]any{"bosh_ip": "192.0.2.4"}, nil
	case "mgmt/cpi/pve", "ocf/cpi/pve":
		return cpi, nil
	case "ocf/net/subnets/ocfp-0":
		return map[string]any{"gateway": "192.0.2.1", "cidr_block": "192.0.2.0/24", "dns": "192.0.2.1"}, nil
	case "ocf/net/subnets/ocfp-0/reserved-ips":
		return map[string]any{"bosh_ip": "192.0.2.64"}, nil
	}

	return nil, fmt.Errorf("%w at path %s", vault.ErrSecretNotFound, p)
}

// blocFake is either verb against a deployments directory, state home, and
// fake genesis of the test's own.
type blocFake struct {
	d     blocDeploy
	out   string
	repos string
	state string

	commits []string

	mu        sync.Mutex
	answering []string
	procs     []mgmtProc
}

func blocFakeWith(t *testing.T, repo string) *blocFake {
	t.Helper()

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin", "genesis")
	deployments := filepath.Join(dir, "deployments")
	out := filepath.Join(dir, "out")

	must(t, os.MkdirAll(filepath.Dir(bin), 0o700))
	must(t, os.WriteFile(bin, []byte(blocFakeGenesis), 0o700)) //nolint:gosec // the fake must run
	must(t, os.MkdirAll(out, 0o700))

	// The mgmt director's own repository holds an env of the same name as
	// the mgmt vault's, which the verbs must tell apart.
	for _, r := range []string{repo, mgmtRepo} {
		must(t, os.MkdirAll(filepath.Join(deployments, r, ".genesis"), 0o700))
	}

	must(t, os.WriteFile(filepath.Join(deployments, mgmtRepo, testBlocBloc+"-mgmt.yml"), []byte("---\n"), 0o600))

	f := &blocFake{out: out, repos: deployments, state: filepath.Join(dir, "state"), answering: []string{"192.0.2.4"}}

	f.d = blocDeploy{
		genesis: genesisRun{
			budget:      5 * time.Second,
			margin:      time.Second,
			lookPath:    func(string) (string, error) { return bin, nil },
			deployments: deployments,
			environ:     []string{"PATH=" + os.Getenv("PATH"), fakeOutEnv + "=" + out, VerbChildEnv + "=1"},
			interrupter: interruptGenesisAlone,
		},
		stateHome: f.state,
		bloc:      func() (string, error) { return testBlocBloc, nil },
		inputs: func(bloc string) (blocenv.Inputs, error) {
			return blocenv.Inputs{Bloc: bloc, Kit: repo, Repo: repo, Vault: testBlocVault{}, Pins: mgmtenv.PVEPins()}, nil
		},
		probe: func(_ context.Context, addr string) bool {
			f.mu.Lock()
			defer f.mu.Unlock()

			return slices.Contains(f.answering, addr[:strings.LastIndex(addr, ":")])
		},
		procs: func() ([]mgmtProc, error) { return f.procs, nil },
		commit: func(_ context.Context, repo, file string) error {
			f.commits = append(f.commits, filepath.Base(repo)+"/"+file)

			return nil
		},
		self: os.Getpid(),
	}

	return f
}

func (f *blocFake) write(t *testing.T, name, body string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(f.out, name), []byte(body), 0o600))
}

func (f *blocFake) calls(t *testing.T) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.out, "calls")) //nolint:gosec // the test's own file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	must(t, err)

	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// rows is bosh's --json output with one table of rows.
func rows(r ...string) string {
	return `{"Tables":[{"Rows":[` + strings.Join(r, ",") + `]}]}`
}

const testVaultDeployment = testBlocBloc + "-mgmt-openbao"

// vaultFake is the vault verb on a blocFake, with each node's seal state.
type vaultFake struct {
	*blocFake

	v     vaultCreate
	seals map[string]sealState
	asked []string
}

func vaultFakeWith(t *testing.T) *vaultFake {
	t.Helper()

	f := &vaultFake{blocFake: blocFakeWith(t, "openbao"), seals: map[string]sealState{}}
	f.v = vaultCreate{blocDeploy: f.d, seal: func(_ context.Context, caPEM []byte, addr string) (sealState, error) {
		f.mu.Lock()
		defer f.mu.Unlock()

		ip, port, err := net.SplitHostPort(addr)
		if err != nil || port != "443" || string(caPEM) != testVaultCA {
			return sealState{}, fmt.Errorf("asked %s with CA %q", addr, caPEM)
		}

		f.asked = append(f.asked, ip)

		s, ok := f.seals[ip]
		if !ok {
			return sealState{}, errors.New("connection refused")
		}

		return s, nil
	}}

	f.write(t, "deploy-lists", rows(`{"name":"`+testVaultDeployment+`"}`))
	f.write(t, "deploy-vms", rows(
		`{"instance":"openbao/0","ips":"192.0.2.10"}`,
		`{"instance":"openbao/1","ips":"192.0.2.11"}`,
		`{"instance":"openbao/2","ips":"192.0.2.12"}`))

	for _, ip := range []string{"192.0.2.10", "192.0.2.11", "192.0.2.12"} {
		f.seals[ip] = sealState{Sealed: true}
	}

	return f
}

func runVault(t *testing.T, f *vaultFake) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.v.create(t.Context(), j)
	if err != nil {
		t.Fatalf("create = %d, %v", code, err)
	}

	return code, mgmtRecordsOf(t, buf)
}

func TestVaultCreateIsRegistered(t *testing.T) {
	t.Parallel()

	for _, name := range []string{verbVaultMgmtCreate, verbOCFCreate} {
		v, ok := verbs[name]
		if !ok || v.cancelBudget != 90*time.Second || v.run == nil {
			t.Errorf("%s is registered %v with %+v", name, ok, v)
		}
	}

	if hostVaultCreate().seal == nil || hostOCFCreate().inputs == nil {
		t.Error("the host verbs lack a part")
	}
}

func TestVaultCreateDeploysAndLeavesTheVaultUninitialized(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repos, "openbao", ".git"), 0o700))

	code, got := runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	want := []string{
		"step_started render", "step_finished render succeeded",
		"step_started preflight", "step_finished preflight succeeded",
		"step_started secrets", "step_finished secrets succeeded",
		"step_started deploy", "step_finished deploy succeeded",
		"step_started gate", "step_finished gate succeeded",
	}
	if !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q", got.steps())
	}

	calls := f.calls(t)
	if !slices.Equal(calls, []string{
		"bosh deployments --json", "add-secrets", "deploy --yes --redact", "bosh deployments --json", "bosh vms --json",
	}) {
		t.Errorf("genesis calls %q", calls)
	}

	pwd, err := os.ReadFile(filepath.Join(f.out, "pwd")) //nolint:gosec // the test's own file
	must(t, err)

	for _, dir := range strings.Fields(string(pwd)) {
		if filepath.Base(dir) != "openbao" {
			t.Errorf("genesis ran in %s, not the openbao repository", dir)
		}
	}

	data, err := os.ReadFile(filepath.Join(f.repos, "openbao", testBlocBloc+"-mgmt.yml")) //nolint:gosec // the test's own file
	must(t, err)

	if mgmtenv.Check("env", data) != nil || !bytes.Contains(data, []byte("ocfp_vault_config_slug: "+testBlocBloc+"/mgmt")) {
		t.Errorf("env file %s", data)
	}

	if !slices.Equal(f.commits, []string{"openbao/" + testBlocBloc + "-mgmt.yml"}) {
		t.Errorf("commits %q", f.commits)
	}

	var gateProgress []string

	for _, e := range got.events {
		if e.Step == blocStepGate && e.Kind == progress.EventStepProgress {
			gateProgress = append(gateProgress, e.Message)
		}
	}

	if !slices.Equal(gateProgress, []string{"nodes=3", "initialized=0", "sealed=3"}) {
		t.Errorf("gate progress %q", gateProgress)
	}
}

func TestVaultCreateRefusesAnInitializedVault(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "deployments.json", rows(`{"name":"other"}`, `{"name":"`+testVaultDeployment+`"}`))
	f.write(t, "vms.json", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`, `{"instance":"openbao/1","ips":"192.0.2.11"}`))
	f.seals["192.0.2.11"] = sealState{Initialized: true}

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultInitialized)

	if calls := f.calls(t); slices.Contains(calls, "deploy --yes --redact") || slices.Contains(calls, "add-secrets") {
		t.Errorf("genesis calls %q", calls)
	}
}

func TestVaultCreateRedeploysAnUninitializedVault(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "deployments.json", rows(`{"name":"`+testVaultDeployment+`"}`))
	f.write(t, "vms.json", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`, `{"instance":"openbao/1","ips":"-"}`))
	delete(f.seals, "192.0.2.10")

	code, got := runVault(t, f)
	if code != 1 {
		t.Fatalf("exit code %d, want the gate to fail on the node that does not answer", code)
	}

	if len(got.warnings()) == 0 || !strings.Contains(got.warnings()[0], "openbao/0 does not report its seal status") {
		t.Errorf("warnings %q", got.warnings())
	}

	if !slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("genesis calls %q", f.calls(t))
	}

	wantRefused(t, code, got, blocStepGate, blocenv.CodeVaultGateFailed)
}

func TestVaultCreateRefusesWhileTheMgmtDirectorIsDown(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.answering = nil

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultMgmtDown)

	if calls := f.calls(t); len(calls) != 0 {
		t.Errorf("genesis calls %q", calls)
	}

	if _, err := os.Stat(filepath.Join(f.repos, "openbao", testBlocBloc+"-mgmt.yml")); err == nil {
		t.Error("the env file was written")
	}
}

func TestVaultCreateRefusesABusyEnv(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.procs = []mgmtProc{{pid: 4242, args: []string{"/usr/local/bin/genesis", testBlocBloc + "-mgmt", "deploy"}}}

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultEnvBusy)
}

func TestVaultCreateRefusesWhileAnotherRunHoldsTheLock(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	dir := filepath.Join(f.state, "vault", testBlocBloc+"-mgmt")
	must(t, os.MkdirAll(dir, 0o700))

	held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own file
	must(t, err)

	defer func() { _ = held.Close() }()

	must(t, lockOut(held))

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultEnvBusy)
}

func TestVaultCreateRefusesAHandEditedEnvFile(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.WriteFile(filepath.Join(f.repos, "openbao", testBlocBloc+"-mgmt.yml"), []byte("---\nkit: {}\n"), 0o600))

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultEnvHandEdited)
}

func TestVaultCreateStopsAtAFailedDeploy(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "fail-deploy", "")

	code, got := runVault(t, f)
	if code != 4 || got.finished(blocStepDeploy).Outcome != outcomeFailed {
		t.Errorf("exit code %d, steps %q", code, got.steps())
	}

	if slices.Contains(got.steps(), "step_started gate") {
		t.Error("the gate ran after a failed deploy")
	}
}

func TestVaultCreateRefusesABlocItCannotRead(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.v.bloc = func() (string, error) { return "", errors.New("no bloc file") }

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeVaultConfigMissing)
}

// ocfFake is the OCF verb on a blocFake.
type ocfFake struct {
	*blocFake

	o ocfCreate
}

const testOCFStemcells = `{"os":"ubuntu-noble","version":"1.647*","name":"bosh-openstack-kvm-ubuntu-noble"}`

func ocfFakeWith(t *testing.T) *ocfFake {
	t.Helper()

	f := &ocfFake{blocFake: blocFakeWith(t, "bosh")}
	f.o = ocfCreate{blocDeploy: f.d}

	f.write(t, "after-upload.json", rows(testOCFStemcells))
	f.write(t, "env.json", rows(`{"name":"`+testBlocBloc+`-ocf","uuid":"5e1f-uuid","version":"282.0.3"}`))

	return f
}

func runOCF(t *testing.T, f *ocfFake) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.o.create(t.Context(), j)
	if err != nil {
		t.Fatalf("create = %d, %v", code, err)
	}

	return code, mgmtRecordsOf(t, buf)
}

func TestOCFCreateDeploysUploadsAndChecks(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repos, "bosh", ".git"), 0o700))

	code, got := runOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	pins := mgmtenv.PVEPins()
	if calls := f.calls(t); !slices.Equal(calls, []string{
		"add-secrets", "deploy --yes --redact",
		"bosh --self stemcells --json",
		"bosh --self upload-stemcell --sha1 " + pins.StemcellSHA1 + " " + pins.StemcellURL,
		"bosh --self env --json", "bosh --self stemcells --json", "info",
	}) {
		t.Errorf("genesis calls %q", calls)
	}

	if !slices.Equal(f.commits, []string{"bosh/" + testBlocBloc + "-ocf.yml"}) {
		t.Errorf("commits %q", f.commits)
	}

	if !slices.ContainsFunc(got.events, func(e progress.Event) bool { return e.Message == "director_uuid=5e1f-uuid" }) {
		t.Error("the gate did not record the director's uuid")
	}

	if _, err := os.Stat(filepath.Join(f.state, "ocf", testBlocBloc+"-ocf", "gate-passed")); err != nil {
		t.Errorf("no gate marker: %v", err)
	}

	// A second run finds the director built and answering.
	f.answering = append(f.answering, "192.0.2.64")

	code, got = runOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFDirectorExists)
}

func TestOCFCreateSkipsAStemcellTheDirectorHas(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "stemcells.json", rows(testOCFStemcells))

	code, got := runOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if slices.ContainsFunc(f.calls(t), func(c string) bool { return strings.Contains(c, "upload-stemcell") }) {
		t.Errorf("genesis calls %q", f.calls(t))
	}

	if msg := got.finished(ocfStepStemcell).Message; !strings.Contains(msg, "already has stemcell ubuntu-noble/1.647") {
		t.Errorf("stemcell step %q", msg)
	}
}

func TestOCFCreateGateRefusesAMissingStemcell(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	must(t, os.Remove(filepath.Join(f.out, "after-upload.json")))

	code, got := runOCF(t, f)
	wantRefused(t, code, got, blocStepGate, blocenv.CodeOCFGateFailed)
}

func TestOCFCreateGateRefusesADirectorWithNoUUID(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "env.json", rows(`{"name":"x"}`))

	code, got := runOCF(t, f)
	wantRefused(t, code, got, blocStepGate, blocenv.CodeOCFGateFailed)
}

func TestOCFCreateRefusesWhileTheMgmtDirectorIsDown(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.answering = nil

	code, got := runOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFMgmtDown)
}

func TestOCFCreateFailsAFailedUpload(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "fail-bosh", "")

	code, got := runOCF(t, f)
	if code != 4 || got.finished(ocfStepStemcell).Outcome != outcomeFailed {
		t.Errorf("exit code %d, steps %q", code, got.steps())
	}
}

// The public CLI never names the closed product, and none of these verbs'
// files does either. The name is spelled out of its letters here, so that
// this file does not hold it.
func TestBlocVerbFilesNeverNameTheClosedProduct(t *testing.T) {
	t.Parallel()

	name := []byte{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73}

	var files []string

	for _, glob := range []string{"bloc*.go", "vaultmgmt*.go", "ocfcreate*.go"} {
		m, err := filepath.Glob(glob)
		must(t, err)

		files = append(files, m...)
	}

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

// noCAVault is the bloc's vault without the mgmt vault's CA certificate.
type noCAVault struct{ testBlocVault }

func (v noCAVault) GetAll(p string) (map[string]any, error) {
	if strings.HasSuffix(p, "/certs/ca") {
		return nil, fmt.Errorf("%w at path %s", vault.ErrSecretNotFound, p)
	}

	return v.testBlocVault.GetAll(p)
}

func TestVaultCreateReadsNoSealStatusWithoutTheVaultCA(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.v.inputs = func(bloc string) (blocenv.Inputs, error) {
		return blocenv.Inputs{Bloc: bloc, Kit: "openbao", Repo: "openbao", Vault: noCAVault{}, Pins: mgmtenv.PVEPins()}, nil
	}

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepGate, blocenv.CodeVaultGateFailed)

	if len(f.asked) != 0 {
		t.Errorf("seal status was read from %q without the vault's CA", f.asked)
	}
}
