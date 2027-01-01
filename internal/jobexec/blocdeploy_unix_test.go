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
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

// blocFakeGenesis is a stand-in for genesis in the tests of the vault and
// OCF verbs. It records each call's arguments after the env's name, and
// its directory, and answers bosh's list commands from files under
// GENESIS_FAKE_OUT. A deploy writes the files that list the deployment
// that deploy-lists names, and a file fail-<command> makes that command
// fail, printing the file's lines on its standard error, or a line of its
// own when the file is empty. With the file fail-adds, a deploy that fails
// has made its VMs first. A deploy keeps the GENESIS_OUTPUT_COLUMNS it
// ran with in the file columns.
//
// Like the vault's kit, a deploy with the file deploy-inits, and the init
// and unseal addons, print unseal shares and a root token on both streams.
// Init leaves the file did-init and unseal did-unseal, which the fake seal
// status reads, and each addon keeps what it read on its standard input in
// stdin-<addon>. A file fail-do-<addon> makes the addon fail, after it
// prints. Like Genesis's own log, which the kit's info() lines reach, each
// of those runs also writes the shares to the file that
// GENESIS_ACTIVE_LOG_0 names, or else to trace/last-trace. A deploy with
// the file deploy-waits then waits, for up to 30 seconds, until the file
// deploy-go exists.
//
// It answers a question for one deployment by name as fakeAsked does.
const blocFakeGenesis = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
` + fakeAsked + `
env="$1"
shift
if [ "$env" = fetch-kit ]; then
	printf '%s\n' "$*" >> "$out/fetches"
	pwd >> "$out/fetch-pwd"
	[ -f "$out/fetch-burst" ] && seq -f 'zz%g' 1 5500
	if [ -f "$out/fetch-leftover" ]; then sleep 20 & echo "$!" > "$out/leftover-pid"; fi
	if [ -f "$out/fetch-waits" ]; then : > "$out/fetch-started"; exec sleep 30; fi
	if [ -f "$out/fail-fetch" ]; then cat "$out/fail-fetch" >&2; exit 4; fi
	[ -f "$out/fetch-nothing" ] && exit 0
	mkdir -p .genesis/kits && : > ".genesis/kits/$1-1.0.0.tar.gz"
	exit 0
fi
printf '%s\n' "$*" >> "$out/calls"
pwd >> "$out/pwd"
cmd="$1"
case "$cmd" in
do|deploy) ;;
*) [ -n "${GENESIS_ACTIVE_LOG_0:-}" ] && : > "$out/quiet-$cmd" ;;
esac
secrets() {
	echo "Task 4242 | 10:00:00 | Updating instance openbao/0"
	echo "Unseal Key 1: ` + testShareOne + `"
	echo "Initial Root Token: ` + testRootToken + `"
	echo "Unseal Key 2: ` + testShareTwo + `" >&2
	echo "WARNING: Invalid seal key format detected, skipping: ` + testShareHex + `" >&2
	echo "Failed to authenticate with root token: ` + testOldToken + `" >&2
	log="${GENESIS_ACTIVE_LOG_0:-$out/trace/last-trace}"
	mkdir -p "$out/trace"
	echo "Invalid seal key format detected, skipping: ` + testShareOne + `" >> "$log"
	echo "Initial Root Token: ` + testRootToken + `" >> "$log"
}
infoCredentials() {
	` + testInfoCredentials + `
}
[ "$cmd" = deploy ] && printf '%s' "${GENESIS_OUTPUT_COLUMNS:-}" > "$out/columns"
if [ -f "$out/fail-$cmd" ]; then
	if [ "$cmd" = deploy ] && [ -f "$out/fail-adds" ]; then
		cp "$out/deploy-lists" "$out/deployments.json"
		cp "$out/deploy-vms" "$out/vms.json"
	fi
	if [ -s "$out/fail-$cmd" ]; then cat "$out/fail-$cmd" >&2; else echo "genesis $cmd failed" >&2; fi
	exit 4
fi
case "$cmd" in
do)
	addon="$2"
	cat > "$out/stdin-$addon"
	secrets
	[ -f "$out/fail-do-$addon" ] && exit 4
	: > "$out/did-$addon"
	;;
deploy)
	[ -f "$out/deploy-lists" ] && cp "$out/deploy-lists" "$out/deployments.json"
	[ -f "$out/deploy-vms" ] && cp "$out/deploy-vms" "$out/vms.json"
	if [ -f "$out/deploy-inits" ]; then
		secrets
		: > "$out/did-init"
	fi
	if [ -f "$out/deploy-waits" ]; then
		n=0
		while [ ! -f "$out/deploy-go" ] && [ "$n" -lt 1500 ]; do sleep 0.02; n=$((n + 1)); done
	fi
	echo "deployed $env"
	;;
bosh)
	shift
	at=""
	case "$1" in
	--self) shift; [ -f "$out/fail-self-list" ] && { cat "$out/fail-self-list" >&2; exit 4; } ;;
	--parent) at="parent-"; shift ;;
	esac
	asked "$1"
	sub="$1"
	case "$sub" in
	deployments|vms|stemcells|env)
		if [ -f "$out/fail-$at$sub" ]; then cat "$out/fail-$at$sub" >&2; exit 4; fi
		if [ -f "$out/$at$sub.json" ]; then cat "$out/$at$sub.json"; else echo '{"Tables":[{"Rows":[]}]}'; fi
		;;
	upload-stemcell)
		[ -f "$out/fail-${at}upload" ] && exit 4
		[ -f "$out/${at}after-upload.json" ] && cp "$out/${at}after-upload.json" "$out/${at}stemcells.json"
		echo uploaded
		;;
	esac
	;;
info)
	infoCredentials
	;;
*)
	echo "$cmd for $env"
	;;
esac
`

const testBlocBloc = "ocfp-lab-y"

// Unseal shares and root tokens of the shapes the vault's kit prints,
// which the vault verb must never relay.
const (
	testShareOne  = "q8Zr3XlVd0mN5pYt7aKcE2hW9sJf4uBoG1iLx6vRnQ0="
	testShareTwo  = "Wm4pT9vXc2LkQ7rB0zYs5NfH8dJa3GuEo6iKt1Rw2Ps="
	testShareHex  = "9f2c4be81d07a6e35c90b4f1d28e7a6c3b5d0f9e8a7c6b5d4e3f2a1b0c9d8e7f"
	testRootToken = "hvs.CAESIJ8kq2Xw0dNv4MZt7rYpL3sGfHb1uEaQzW9xC5nK"
	testOldToken  = "s.Qz8kLm3NvB7xYt2WpR5cHd9F"
)

// testVaultSecrets is where Genesis keeps the mgmt vault env's secrets in
// the bloc's vault.
const testVaultSecrets = "secret/ocfp/lab/y/mgmt/openbao"

// testVaultCA is the vault's CA certificate there.
var testVaultCA = string(makeTestCA().pem) //nolint:gochecknoglobals // one CA for every test of the package

// testBlocVault is a bloc vault that holds what both env files need.
type testBlocVault struct{}

func (testBlocVault) GetAll(p string) (map[string]any, error) {
	cpi := map[string]any{
		"node": "pve-0", "network_bridge": "ocfp", "vm_storage": "local-lvm",
		"disk_storage": "local-lvm", "stemcell_storage": "local", "iso_storage": "local",
		"vmid_range_start": "3200", "api_token": "u@pve!t=s",
	}

	if p == testVaultSecrets+"/certs/ca" {
		return map[string]any{"certificate": testVaultCA}, nil
	}

	switch strings.TrimPrefix(p, "secret/config/"+testBlocBloc+"/") {
	case "mgmt/net/subnets/infra":
		return map[string]any{"gateway": "192.0.2.1"}, nil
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
	// running is what the check for a running create-env finds.
	running []mgmtProc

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
	writeFake(t, bin, blocFakeGenesis)
	must(t, os.MkdirAll(out, 0o700))

	// The mgmt director's own repository holds an env of the same name as
	// the mgmt vault's, which the verbs must tell apart.
	for _, r := range []string{repo, mgmtRepo} {
		must(t, os.MkdirAll(filepath.Join(deployments, r, ".genesis", "kits"), 0o700))
	}

	// The repository already holds the kit its env file names.
	must(t, os.WriteFile(filepath.Join(deployments, repo, ".genesis", "kits", repo+"-1.0.0.tar.gz"), nil, 0o600))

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
			return blocenv.Inputs{Bloc: bloc, Kit: repo, Repo: repo, Vault: testBlocVault{}, Pins: mgmtenv.PVEPins(), Pools: testPools}, nil
		},
		probe: func(_ context.Context, addr string) bool {
			f.mu.Lock()
			defer f.mu.Unlock()

			return slices.Contains(f.answering, addr[:strings.LastIndex(addr, ":")])
		},
		procs:     func() ([]mgmtProc, error) { return f.procs, nil },
		boshProcs: func() ([]mgmtProc, error) { return f.running, nil },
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

func (f *blocFake) read(t *testing.T, name string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.out, name)) //nolint:gosec // the test's own file
	must(t, err)

	return string(data)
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

// vaultFake is the vault verb on a blocFake, with each node's seal state
// before the kit's init and unseal, and the nodes that unseal leaves
// sealed.
type vaultFake struct {
	*blocFake

	v     vaultCreate
	seals map[string]sealState
	stuck []string
	asked []string

	// notInception is whether the job reads the bloc's secrets from
	// anywhere but the inception vault.
	notInception bool

	// migrated is whether the bloc's vault-migrated marker is recorded, and
	// markerErr fails every read of it.
	migrated  bool
	markerErr error
}

// shareVault is the bloc's vault, which holds the mgmt vault's shares once
// the fake kit has initialized the vault, or the test says it does.
type shareVault struct {
	testBlocVault

	out string
}

func (v shareVault) List(p string) ([]string, error) {
	if p != testVaultSecrets+"/vault/seal" {
		return nil, fmt.Errorf("listed %s", p)
	}

	names := []string{}
	if exists(v.out, "handed-off") {
		names = append(names, "handoff")
	}

	if exists(v.out, "no-backup") || !exists(v.out, "did-init") && !exists(v.out, "shares-held") {
		return names, nil
	}

	return append(names, "keys"), nil
}

func exists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))

	return err == nil
}

func vaultFakeWith(t *testing.T) *vaultFake {
	t.Helper()

	f := &vaultFake{blocFake: blocFakeWith(t, "openbao"), seals: map[string]sealState{}}
	f.d.inputs = func(bloc string) (blocenv.Inputs, error) {
		return blocenv.Inputs{Bloc: bloc, Kit: "openbao", Repo: "openbao", Vault: shareVault{out: f.out}, FromInception: !f.notInception, Pins: mgmtenv.PVEPins()}, nil
	}
	f.v = vaultCreate{blocDeploy: f.d, migrated: func(string) (bool, error) { return f.migrated, f.markerErr }, seal: func(_ context.Context, caPEM []byte, addr string) (sealState, error) {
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

		if exists(f.out, "did-init") {
			s.Initialized = true
		}

		if exists(f.out, "did-unseal") && !slices.Contains(f.stuck, ip) {
			s.Sealed = false
		}

		if s.Initialized {
			s.Threshold, s.Shares = 3, 5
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

	if hostVaultCreate().seal == nil || hostVaultCreate().migrated == nil || hostOCFCreate().inputs == nil {
		t.Error("the host verbs lack a part")
	}
}

// vaultStepsAll are the step records of a vault run that runs every step.
var vaultStepsAll = []string{
	"step_started render", "step_finished render succeeded",
	"step_started preflight", "step_finished preflight succeeded",
	"step_started secrets", "step_finished secrets succeeded",
	"step_started stemcell", "step_finished stemcell succeeded",
	"step_started deploy", "step_finished deploy succeeded",
	"step_started init", "step_finished init succeeded",
	"step_started unseal", "step_finished unseal succeeded",
	"step_started gate", "step_finished gate succeeded",
}

func TestVaultCreateDeploysInitializesAndUnsealsTheVault(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repos, "openbao", ".git"), 0o700))

	code, got := runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if !slices.Equal(got.steps(), vaultStepsAll) {
		t.Errorf("steps %q", got.steps())
	}

	list := []string{"bosh deployments --json", "bosh vms --json"}

	var want []string

	pins := mgmtenv.PVEPins()
	want = append(want, "bosh deployments --json", "bosh --deployment="+testVaultDeployment+" manifest --json", "add-secrets", "bosh stemcells --json",
		"bosh upload-stemcell --sha1="+pins.StemcellSHA1+" "+pins.StemcellURL, "deploy --yes --redact")
	want = append(want, list...)
	want = append(want, "do init")
	want = append(want, list...)
	want = append(want, list...)
	want = append(want, "do unseal")
	want = append(want, list...)
	want = append(want, list...)

	if calls := f.calls(t); !slices.Equal(calls, want) {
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

	if p := got.progressOf(vaultStepInit); !slices.Equal(p, []string{"threshold=3", "shares=5", "shares_path=" + testVaultSecrets + "/vault/seal/keys"}) {
		t.Errorf("init progress %q", p)
	}

	if p := got.progressOf(blocStepGate); !slices.Equal(p, []string{"nodes=3", "initialized=3", "sealed=0"}) {
		t.Errorf("gate progress %q", p)
	}

	// Only the runs whose output is withheld have genesis's logs quieted.
	for _, cmd := range []string{"bosh", "add-secrets"} {
		if exists(f.out, "quiet-"+cmd) {
			t.Errorf("genesis %s ran with its logs quieted", cmd)
		}
	}

	// The addons read an empty standard input, so a kit that asks for a
	// key reads none.
	for _, addon := range []string{"init", "unseal"} {
		in, err := os.ReadFile(filepath.Join(f.out, "stdin-"+addon)) //nolint:gosec // the test's own file
		if err != nil || len(in) != 0 {
			t.Errorf("the %s addon read %q, %v", addon, in, err)
		}
	}
}

// A sealed vault can't give its own CA certificate, so the job leaves a copy on
// the host for ocfp vault unseal while the vault is open.
func TestVaultCreateKeepsTheVaultsCAOnTheHost(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)

	code, got := runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantKeptCA(t, f.state)
}

// wantKeptCA fails unless the host with this state home keeps the CA
// certificate of the test bloc's vault.
func wantKeptCA(t *testing.T, stateHome string) {
	t.Helper()

	ca, err := vaultunseal.KeptCA(stateHome, testBlocBloc+"-mgmt")
	if err != nil || string(ca) != testVaultCA {
		t.Errorf("the host keeps the CA %q, %v", ca, err)
	}
}

// A CA certificate that didn't come from the inception vault may come from the
// very vault that the copy is there to check, so the job leaves the copy to a
// person.
func TestVaultCreateKeepsNoCAFromAnotherVault(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.notInception = true

	code, got := runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantNoKeptCA(t, f.state, got, blocStepGate)
}

// The host's inputs say whether they come from the inception vault. A bloc
// with no migration marker and no inception target falls back to the mgmt
// vault, and its inputs must not pass for the inception vault's.
func TestHostBlocInputsNameTheirVault(t *testing.T) {
	const (
		inception = "  " + testInceptionTarget + ":\n    url: http://127.0.0.1:18889\n    token: inception-token\n"
		mgmt      = "  " + testMgmtTarget + ":\n    url: https://192.0.2.20\n    token: mgmt-token\n"
	)

	for name, c := range map[string]struct {
		targets  string
		migrated bool
		addr     string
		want     bool
	}{
		"both targets":                 {targets: inception + mgmt, want: true},
		"the inception target is gone": {targets: mgmt},
		"the bloc migrated":            {targets: inception + mgmt, migrated: true},
		"the host pins another vault":  {targets: inception + mgmt, addr: "https://192.0.2.30"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("OCFP_HOME", home)

			for _, k := range []string{"VAULT_TOKEN", "VAULT_NAMESPACE", "VAULT_CACERT", "VAULT_SKIP_VERIFY"} {
				t.Setenv(k, "")
			}

			t.Setenv("VAULT_ADDR", c.addr)

			must(t, os.WriteFile(filepath.Join(home, "config.yml"), []byte(holdersBlocConfig), 0o600))
			must(t, os.WriteFile(filepath.Join(home, ".saferc"), []byte("version: 1\nvaults:\n"+c.targets), 0o600))

			if c.migrated {
				must(t, vault.RecordBlocVaultMigrated(testBlocBloc))
			}

			in, err := hostBlocInputs(testBlocBloc, "", "", "", blocenv.CodeVaultConfigMissing)
			must(t, err)

			if in.FromInception != c.want {
				t.Errorf("FromInception = %t, want %t", in.FromInception, c.want)
			}
		})
	}
}

// wantNoKeptCA fails unless the host with this state home keeps no CA
// certificate and the step says so in one warning.
func wantNoKeptCA(t *testing.T, stateHome string, got mgmtRecords, step string) {
	t.Helper()

	_, err := vaultunseal.KeptCA(stateHome, testBlocBloc+"-mgmt")
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("reading the kept CA gave %v, want no copy", err)
	}

	wantWarning(t, got, step, "compare its fingerprint")

	if n := unsealWarnings(got); n != 1 {
		t.Errorf("%d warnings name ocfp vault unseal, want 1", n)
	}
}

// unsealWarnings counts the warnings that send a person to ocfp vault unseal.
func unsealWarnings(got mgmtRecords) int {
	n := 0

	for _, e := range got.events {
		if e.Kind == progress.EventWarning && strings.Contains(e.Message, "ocfp vault unseal") {
			n++
		}
	}

	return n
}

// The vault is open and works without the copy, so a host that can't keep one
// still finishes the job, and the job says what to do about it.
func TestVaultCreateOnlyWarnsWhenItCannotKeepTheCA(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.MkdirAll(filepath.Join(f.state, "vault", testBlocBloc+"-mgmt", "ca.pem", "in-the-way"), 0o700))

	code, got := runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantWarning(t, got, blocStepGate, "ocfp vault unseal")
}

func TestVaultCreateTakesTheInitOfTheKitsPostDeploy(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "deploy-inits", "")

	code, got := runVault(t, f)
	if code != 0 || !slices.Equal(got.steps(), vaultStepsAll) {
		t.Fatalf("exit code %d, steps %q, logs %q", code, got.steps(), got.logs)
	}

	if slices.Contains(f.calls(t), "do init") {
		t.Errorf("init ran on a vault that the deploy initialized: %q", f.calls(t))
	}

	if msg := got.finished(vaultStepInit).Message; !strings.HasPrefix(msg, "found the vault initialized") {
		t.Errorf("init finished %q", msg)
	}
}

func TestVaultCreateNeverRelaysASealShareOrToken(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name  string
		files []string
		code  int
	}{
		{"the deploy and unseal print them", []string{"deploy-inits"}, 0},
		{"init prints them and fails", []string{"fail-do-init"}, 1},
		{"unseal prints them and fails", []string{"fail-do-unseal"}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := vaultFakeWith(t)
			for _, name := range c.files {
				f.write(t, name, "")
			}

			if c.code == 1 && c.files[0] == "fail-do-unseal" {
				f.stuck = []string{"192.0.2.10"}
			}

			j, buf := newTestJob(t)

			code, err := f.v.create(t.Context(), j)
			if err != nil || code != c.code {
				t.Fatalf("create = %d, %v", code, err)
			}

			// Genesis's log takes the kit's info() lines, which can
			// carry a share, so it must have nowhere to write them.
			if trace, err := os.ReadFile(filepath.Join(f.out, "trace", "last-trace")); err == nil { //nolint:gosec // the test's own file
				wantNoSecret(t, "genesis's log", trace, true)
			}

			// The record stream is all a job writes: the wrapper keeps it
			// in the job's spool and the worker publishes it over NATS
			// from there, so what it lacks reaches neither.
			wantNoSecret(t, "the job's records", buf.Bytes(), false)

			for _, dir := range []string{f.state, f.repos} {
				must(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
					if err != nil || d.IsDir() {
						return err
					}

					data, err := os.ReadFile(p) //nolint:gosec // the test's own files
					if err != nil {
						return err
					}

					wantNoSecret(t, p, data, true)

					return nil
				}))
			}

			got := mgmtRecordsOf(t, buf)
			if !slices.ContainsFunc(got.logs, func(l string) bool {
				return strings.Contains(l, "which the job's log leaves out") && strings.HasSuffix(l, "the BOSH tasks it named are 4242")
			}) {
				t.Errorf("logs %q lack the withheld summary", got.logs)
			}
		})
	}
}

func TestVaultCreateSaysEachMinuteThatTheHeldDeployRuns(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "deploy-inits", "")
	f.write(t, "deploy-waits", "")

	ticks := make(chan time.Time)

	var (
		mu      sync.Mutex
		started []int
		stopped int
	)

	f.v.held = func() (<-chan time.Time, func()) {
		mu.Lock()
		defer mu.Unlock()

		started = append(started, len(started))
		stop := func() {
			mu.Lock()
			stopped++
			mu.Unlock()
		}

		// Only the deploy's ticker fires. The unseal run gets one that
		// never does. The deploy's kit initialized the vault, so no init
		// runs.
		if len(started) == 1 {
			return ticks, stop
		}

		return nil, stop
	}

	j, buf := newTestJob(t)
	done := make(chan error, 1)

	go func() {
		code, err := f.v.create(t.Context(), j)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		done <- err
	}()

	for i := range 2 {
		select {
		case ticks <- time.Time{}:
		case err := <-done:
			t.Fatalf("create ended before tick %d: %v", i+1, err)
		case <-time.After(30 * time.Second):
			t.Fatalf("the deploy took no tick %d", i+1)
		}
	}

	f.write(t, "deploy-go", "")

	if err := <-done; err != nil {
		t.Fatalf("create: %v", err)
	}

	mu.Lock()
	if len(started) != 2 || stopped != 2 {
		t.Errorf("tickers started %d and stopped %d, want 2 of each", len(started), stopped)
	}
	mu.Unlock()

	wantNoSecret(t, "the job's records", buf.Bytes(), false)

	got := mgmtRecordsOf(t, buf)
	want := []string{
		"stderr: VAULT_OUTPUT_HELD: The vault deploy is still running (1 minute so far); its output is held back because it prints secrets.",
		"stderr: VAULT_OUTPUT_HELD: The vault deploy is still running (2 minutes so far); its output is held back because it prints secrets.",
	}

	var held []string

	summary := -1

	for i, l := range got.logs {
		switch {
		case strings.Contains(l, "VAULT_OUTPUT_HELD"):
			held = append(held, l)

			if summary >= 0 {
				t.Errorf("notice %q follows the withheld summary", l)
			}
		case strings.HasPrefix(l, "stderr: `genesis deploy` wrote"):
			summary = i
		case strings.Contains(l, "Updating instance"), strings.Contains(l, ": deployed "):
			t.Errorf("logs relay the held line %q", l)
		}
	}

	if !slices.Equal(held, want) {
		t.Errorf("held notices %q, want %q", held, want)
	}

	if summary < 0 {
		t.Errorf("logs %q lack the deploy's withheld summary", got.logs)
	}
}

// shareShaped, hexShaped, and tokenShaped match an unseal share, as base64
// or hex, and a vault token, whatever their values.
var (
	shareShaped = regexp.MustCompile(`[A-Za-z0-9+/]{43}=`)
	hexShaped   = regexp.MustCompile(`\b[0-9a-f]{64}\b`)
	tokenShaped = regexp.MustCompile(`\b(?:hv[sbr]|[sbr])\.[A-Za-z0-9_-]{20,}`)
)

// wantNoSecret fails the test when data carries a planted share or token,
// or a string of their shapes. A file the verb writes is not held to the
// hex shape, since the env file's marker carries its own digest in hex.
func wantNoSecret(t *testing.T, where string, data []byte, file bool) {
	t.Helper()

	for _, v := range []string{testShareOne, testShareTwo, testShareHex, testRootToken, testOldToken} {
		if bytes.Contains(data, []byte(v)) {
			t.Errorf("%s carries the planted value %.8s...", where, v)
		}
	}

	shapes := []*regexp.Regexp{shareShaped, tokenShaped}
	if !file {
		shapes = append(shapes, hexShaped)
	}

	for _, re := range shapes {
		if m := re.Find(data); m != nil {
			t.Errorf("%s carries a share- or token-shaped string %.8s...", where, m)
		}
	}
}

func TestVaultCreateUnsealsAnInitializedVaultWithoutDeploying(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "deployments.json", rows(`{"name":"`+testVaultDeployment+`"}`, `{"name":"zz-other"}`))
	f.write(t, "vms.json", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`, `{"instance":"openbao/1","ips":"192.0.2.11"}`))
	f.write(t, "shares-held", "")
	f.seals["192.0.2.10"] = sealState{Initialized: true, Sealed: true}
	f.seals["192.0.2.11"] = sealState{Initialized: true, Sealed: true}

	code, got := runVault(t, f)
	if code != 0 || !slices.Equal(got.steps(), vaultStepsAll) {
		t.Fatalf("exit code %d, steps %q, logs %q", code, got.steps(), got.logs)
	}

	calls := f.calls(t)
	if slices.Contains(calls, "deploy --yes --redact") || slices.Contains(calls, "add-secrets") || slices.Contains(calls, "do init") {
		t.Errorf("genesis calls %q", calls)
	}

	if !slices.Contains(calls, "do unseal") {
		t.Errorf("the sealed vault was not unsealed: %q", calls)
	}

	for _, step := range []string{blocStepSecrets, blocStepDeploy} {
		if msg := got.finished(step).Message; !strings.HasPrefix(msg, "skipped") {
			t.Errorf("%s finished %q", step, msg)
		}
	}
}

// A migration leaves the plain shares out of the mgmt vault, which then
// holds only the shares sealed to their holders.
func TestVaultCreateTakesTheHandoffForAnInitializedVaultsShares(t *testing.T) {
	t.Parallel()

	for name, handedOff := range map[string]bool{"handed off": true, "neither": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := vaultFakeWith(t)
			f.migrated = true
			f.write(t, "deployments.json", rows(`{"name":"`+testVaultDeployment+`"}`))
			f.write(t, "vms.json", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`))

			f.seals["192.0.2.10"] = sealState{Initialized: true}

			if handedOff {
				f.write(t, "handed-off", "")
			}

			code, got := runVault(t, f)

			if handedOff {
				want := []string{"threshold=3", "shares=5", "shares_path=" + testHandoffPath}
				if p := got.progressOf(vaultStepInit); code != 0 || !slices.Equal(p, want) {
					t.Errorf("exit code %d with progress %q and logs %q", code, p, got.logs)
				}

				return
			}

			wantRefused(t, code, got, vaultStepInit, blocenv.CodeVaultSharesMissing)

			msg := got.finished(vaultStepInit).Message
			for _, s := range []string{
				testVaultSecrets + "/vault/seal/keys", testHandoffPath, verbVaultMgmtMigrate,
				"without sealing its unseal shares to their holders", "not a fault in the vault", "ocfp vault unseal",
			} {
				if !strings.Contains(msg, s) {
					t.Errorf("the refusal %q does not say %q", msg, s)
				}
			}
		})
	}
}

// A marker that cannot be read says neither where the shares belong nor
// whether they moved, so the step does not guess.
func TestVaultCreateRefusesAnUnreadableMarkerAtInit(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.markerErr = errTestMarker

	code, got := runVault(t, f)
	wantRefused(t, code, got, vaultStepInit, blocenv.CodeVaultMarkerUnreadable)
}

// Before the bloc's vault has migrated, only the kit's plain backup counts,
// whichever step initialized the vault.
func TestVaultCreateWantsThePlainBackupBeforeTheMigration(t *testing.T) {
	t.Parallel()

	for name, files := range map[string][]string{
		"the init addon":  {"no-backup", "handed-off"},
		"the post-deploy": {"no-backup", "handed-off", "deploy-inits"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := vaultFakeWith(t)
			for _, n := range files {
				f.write(t, n, "")
			}

			code, got := runVault(t, f)
			wantRefused(t, code, got, vaultStepInit, blocenv.CodeVaultSharesMissing)

			if msg := got.finished(vaultStepInit).Message; strings.Contains(msg, "migrated") {
				t.Errorf("the refusal %q speaks of a migration", msg)
			}
		})
	}
}

func TestVaultCreateRefusesAVaultWhoseSharesAreNotBackedUp(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "no-backup", "")

	code, got := runVault(t, f)
	wantRefused(t, code, got, vaultStepInit, blocenv.CodeVaultSharesMissing)

	if !strings.Contains(got.finished(vaultStepInit).Message, testVaultSecrets+"/vault/seal/keys") {
		t.Errorf("the refusal %q does not name the path", got.finished(vaultStepInit).Message)
	}

	if slices.Contains(f.calls(t), "do unseal") {
		t.Error("unseal ran with no shares backed up")
	}
}

func TestVaultCreateRefusesAFailedInit(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "fail-do-init", "")

	code, got := runVault(t, f)
	wantRefused(t, code, got, vaultStepInit, blocenv.CodeVaultInitFailed)

	if slices.Contains(got.steps(), "step_started unseal") {
		t.Error("unseal ran after a failed init")
	}
}

func TestVaultCreateRefusesANodeThatStaysSealed(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.stuck = []string{"192.0.2.11"}

	code, got := runVault(t, f)
	wantRefused(t, code, got, vaultStepUnseal, blocenv.CodeVaultUnsealFailed)

	if !strings.HasPrefix(got.finished(vaultStepUnseal).Message, blocenv.CodeVaultUnsealFailed+": 1 of the 3 nodes") {
		t.Errorf("unseal finished %q", got.finished(vaultStepUnseal).Message)
	}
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

// The bloc worker reads the BOSH inventory every few minutes through a
// genesis that carries the read-only marker, on the mgmt director's env,
// whose name the mgmt vault's env shares. Such a read must not hold off
// either verb, while a genesis without the marker still does.
func TestBlocVerbsLetAReadOnlyGenesisRunBeside(t *testing.T) {
	t.Parallel()

	read := []string{"/usr/bin/perl", "/usr/local/bin/genesis", testBlocBloc + "-mgmt", "bosh", "--self", "env", "--json"}
	aside := func(pid int) bool { return pid == 4242 }

	v := vaultFakeWith(t)
	v.procs = []mgmtProc{{pid: 4242, args: read}}
	v.v.aside = aside

	code, got := runVault(t, v)
	if code != 0 {
		t.Errorf("the vault run beside a read-only genesis exited %d: %q", code, got.logs)
	}

	o := ocfFakeWith(t)
	o.procs = []mgmtProc{{pid: 4242, args: []string{"/usr/local/bin/genesis", testBlocBloc + "-ocf", "bosh", "env"}}}
	o.o.aside = aside

	code, got = runOCF(t, o)
	if code != 0 {
		t.Errorf("the OCF run beside a read-only genesis exited %d: %q", code, got.logs)
	}

	v = vaultFakeWith(t)
	v.procs = []mgmtProc{{pid: 4242, args: read}, {pid: 4343, args: read}}
	v.v.aside = aside

	code, got = runVault(t, v)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultEnvBusy)

	if !strings.Contains(strings.Join(got.logs, "\n"), "4343") {
		t.Errorf("the refusal does not name the unmarked process: %q", got.logs)
	}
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

	// The deploy's output is withheld, and Genesis did not halt at its
	// preflight, so the refusal's code and its exit code are the
	// operator's reason. No BOSH task ran, and the refusal says so.
	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepDeploy, blocenv.CodeVaultDeployFailed)

	if msg := got.finished(blocStepDeploy).Message; msg != blocenv.CodeVaultDeployFailed+": genesis deploy exited 4 for "+testVaultDeployment+
		" before any BOSH task ran; the job's log leaves its output out" {
		t.Errorf("deploy finished %q", msg)
	}

	if strings.Contains(strings.Join(got.logs, "\n"), "genesis deploy failed") {
		t.Errorf("logs %q relay the deploy's output", got.logs)
	}

	if slices.Contains(got.steps(), "step_started init") || slices.Contains(got.steps(), "step_started gate") {
		t.Error("a later step ran after a failed deploy")
	}
}

func TestVaultCreateShowsWhyGenesisHaltedItsPreflight(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "fail-deploy", "\n"+
		" ERROR ▶ "+testBlocBloc+"-mgmt/openbao required stemcells source unknown - requires manual upload:\n"+
		"         - ubuntu-noble@1.647\n"+
		" ERROR ▶ the kit read Unseal Key 1: "+testShareOne+"\n"+
		"         and the token "+testRootToken+"\n"+
		" ERROR ▶ an old key "+testShareHex+" and "+testOldToken+"\n"+
		"\n"+
		" FATAL ▶ Stemcell check failed: required stemcells source unknown - requires manual upload:\n"+
		"         - ubuntu-noble@1.647\n")

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepDeploy, blocenv.CodeVaultDeployFailed)

	want := blocenv.CodeVaultDeployFailed + ": genesis deploy exited 4 for " + testVaultDeployment +
		" at Genesis's preflight, before any BOSH task ran: Stemcell check failed: required stemcells source unknown - requires manual upload: - ubuntu-noble@1.647"
	if msg := got.finished(blocStepDeploy).Message; msg != want {
		t.Errorf("deploy finished\n%q\nwant\n%q", msg, want)
	}

	logs := strings.Join(got.logs, "\n")
	for _, l := range []string{
		"stderr: ERROR: " + testBlocBloc + "-mgmt/openbao required stemcells source unknown - requires manual upload:",
		"stderr:   - ubuntu-noble@1.647",
		"stderr: FATAL: Stemcell check failed: required stemcells source unknown - requires manual upload:",
		"stderr: and 3 error lines left out, because they looked like they carry a credential or ran past the limit",
	} {
		if !slices.Contains(got.logs, l) {
			t.Errorf("logs lack %q:\n%s", l, logs)
		}
	}

	for _, v := range []string{testShareOne, testShareHex, testRootToken, testOldToken, "Unseal Key"} {
		if strings.Contains(logs, v) || strings.Contains(got.finished(blocStepDeploy).Message, v) {
			t.Errorf("the job relayed %q", v)
		}
	}

	if cols := f.read(t, "columns"); cols != "4000" {
		t.Errorf("genesis deploy ran with GENESIS_OUTPUT_COLUMNS %q, want 4000", cols)
	}
}

func TestVaultCreateRelaysNothingOnceTheDeployBegan(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "fail-deploy", "all systems ok, initiating BOSH deploy...\n"+
		"Task 4242 | 10:00:00 | Updating instance openbao/0\n"+
		" FATAL ▶ Preflight checks failed; deployment operation halted.\n")

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepDeploy, blocenv.CodeVaultDeployFailed)

	if msg := got.finished(blocStepDeploy).Message; !strings.HasSuffix(msg, "; the job's log leaves its output out and names the BOSH tasks it ran") {
		t.Errorf("deploy finished %q", msg)
	}

	if logs := strings.Join(got.logs, "\n"); strings.Contains(logs, "Preflight checks failed") || !strings.Contains(logs, "the BOSH tasks it named are 4242") {
		t.Errorf("logs %q", logs)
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
	f.o = ocfCreate{blocDeploy: f.d, migrated: func(string) (bool, error) { return false, nil }}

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

func TestOCFCreateNamesTheStemcellPoolItPicked(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repos, "bosh", ".git"), 0o700))
	inputs := f.o.inputs
	f.o.inputs = func(bloc string) (blocenv.Inputs, error) {
		in, err := inputs(bloc)
		in.Pools = nfsPools

		return in, err
	}

	_, got := runOCF(t, f)

	if msg := got.finished(blocStepRender).Message; !strings.Contains(msg, "stemcell pool nfs-images") {
		t.Errorf("render finished %q, want it to name the picked pool", msg)
	}
}

func TestOCFCreateStopsAtAFailedDeploy(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "fail-deploy", "")

	code, got := runOCF(t, f)
	wantRefused(t, code, got, blocStepDeploy, blocenv.CodeOCFDeployFailed)

	if msg := got.finished(blocStepDeploy).Message; !strings.HasPrefix(msg, blocenv.CodeOCFDeployFailed+": genesis deploy exited 4 for "+testBlocBloc+"-ocf-bosh") {
		t.Errorf("deploy finished %q", msg)
	}

	if !slices.Contains(got.logs, "stderr: genesis deploy failed") {
		t.Errorf("logs %q lack the deploy's own output", got.logs)
	}

	if slices.Contains(got.steps(), "step_started stemcell") || slices.Contains(got.steps(), "step_started gate") {
		t.Error("a later step ran after a failed deploy")
	}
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
		"bosh --parent deployments --json",
		"bosh --parent --deployment=" + testOCFDeployment + " manifest --json",
		"add-secrets",
		"bosh --parent stemcells --json",
		"bosh-configs upload --type cpi -y",
		"bosh --parent upload-stemcell --sha1=" + pins.StemcellSHA1 + " " + pins.StemcellURL,
		"deploy --yes --redact",
		"bosh --self stemcells --json",
		"bosh --self upload-stemcell --sha1=" + pins.StemcellSHA1 + " " + pins.StemcellURL,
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

// testOCFCPI is the CPI that Genesis names for the OCF env from its own
// cpi config, and testMgmtCPI the mgmt director's own.
const (
	testOCFCPI  = testBlocBloc + "-ocf.pve.bosh"
	testMgmtCPI = testBlocBloc + "-mgmt.pve.bosh"
)

// parentStemcell is a row of the mgmt director's stemcells: the pinned
// stemcell for the CPI cpi.
func parentStemcell(cpi string) string {
	return `{"os":"ubuntu-noble","version":"1.647","name":"bosh-openstack-kvm-ubuntu-noble","cpi":"` + cpi + `"}`
}

func TestOCFCreateGivesTheMgmtDirectorTheStemcellForTheNewCPI(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	// The mgmt director has the stemcell only for its own CPI, which is
	// not the one that creates the OCF director's VM.
	f.write(t, "parent-stemcells.json", rows(parentStemcell(testMgmtCPI)))

	code, got := runOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	calls := f.calls(t)

	upload := slices.Index(calls, "bosh --parent upload-stemcell --sha1="+mgmtenv.PVEPins().StemcellSHA1+" "+mgmtenv.PVEPins().StemcellURL)
	if cpi, deploy := slices.Index(calls, "bosh-configs upload --type cpi -y"), slices.Index(calls, "deploy --yes --redact"); cpi < 0 || upload < cpi || deploy < upload {
		t.Errorf("genesis calls %q", calls)
	}

	if msg := got.finished(ocfStepMgmtStemcell).Message; !strings.Contains(msg, "ubuntu-noble/1.647") || !strings.Contains(msg, testOCFCPI) {
		t.Errorf("mgmt stemcell step %q", msg)
	}
}

func TestOCFCreateSkipsAStemcellTheMgmtDirectorHasForTheCPI(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "parent-stemcells.json", rows(parentStemcell(testMgmtCPI), parentStemcell(testOCFCPI)))

	code, got := runOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if slices.ContainsFunc(f.calls(t), func(c string) bool {
		return strings.HasPrefix(c, "bosh-configs") || strings.HasPrefix(c, "bosh --parent upload-stemcell")
	}) {
		t.Errorf("genesis calls %q", f.calls(t))
	}

	if msg := got.finished(ocfStepMgmtStemcell).Message; !strings.Contains(msg, "already has stemcell ubuntu-noble/1.647") {
		t.Errorf("mgmt stemcell step %q", msg)
	}
}

func TestOCFCreateStopsAtAFailedParentUpload(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "fail-parent-upload", "")

	code, got := runOCF(t, f)
	wantRefused(t, code, got, ocfStepMgmtStemcell, blocenv.CodeOCFStemcellUploadFailed)

	if msg := got.finished(ocfStepMgmtStemcell).Message; !strings.Contains(msg, "genesis bosh upload-stemcell exited 4") {
		t.Errorf("mgmt stemcell step %q", msg)
	}

	if slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("the deploy ran after a failed upload: %q", f.calls(t))
	}
}

func TestOCFCreateStopsAtAFailedCPIConfigUpload(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "fail-bosh-configs", "")

	code, got := runOCF(t, f)
	wantRefused(t, code, got, ocfStepMgmtStemcell, blocenv.CodeOCFStemcellUploadFailed)

	if slices.ContainsFunc(f.calls(t), func(c string) bool { return strings.Contains(c, "upload-stemcell") || strings.HasPrefix(c, "deploy") }) {
		t.Errorf("genesis calls %q", f.calls(t))
	}
}

func TestOCFCreateStopsWhenTheMgmtDirectorsStemcellsCannotBeListed(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "fail-parent-stemcells", "")

	code, got := runOCF(t, f)
	wantRefused(t, code, got, ocfStepMgmtStemcell, blocenv.CodeOCFStemcellUploadFailed)

	if slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("the deploy ran: %q", f.calls(t))
	}
}

func TestOCFCreateSkipsAStemcellTheDirectorHas(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "stemcells.json", rows(testOCFStemcells))

	code, got := runOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if slices.ContainsFunc(f.calls(t), func(c string) bool { return strings.Contains(c, "--self upload-stemcell") }) {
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
	f.write(t, "fail-upload", "")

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
	wantRefused(t, code, got, vaultStepInit, blocenv.CodeVaultInitFailed)

	if len(f.asked) != 0 {
		t.Errorf("seal status was read from %q without the vault's CA", f.asked)
	}
}

// A genesis that cannot load the env or list from the director exits
// non-zero. The verb refuses with a code and relays genesis's FATAL lines, in
// place of failing with an empty message.
func TestVaultCreateRefusesAnEnvGenesisCannotLoad(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "fail-bosh", "[FATAL] Kit openbao/latest is not available\n[FATAL] Run genesis fetch-kit first\n")

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepPreflight, mgmtenv.CodeEnvLoadFailed)

	msg := got.finished(blocStepPreflight).Message
	for _, want := range []string{"Kit openbao/latest is not available", "Run genesis fetch-kit first"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal %q lacks %q", msg, want)
		}
	}

	if slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("the deploy ran: %q", f.calls(t))
	}
}

func TestOCFCreateRefusesAnEnvGenesisCannotLoadAtTheStemcell(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "fail-self-list", "[FATAL] Kit bosh/latest is not available\n")

	code, got := runOCF(t, f)
	wantRefused(t, code, got, ocfStepStemcell, mgmtenv.CodeEnvLoadFailed)

	if msg := got.finished(ocfStepStemcell).Message; !strings.Contains(msg, "Kit bosh/latest is not available") {
		t.Errorf("the refusal %q lacks genesis's FATAL line", msg)
	}
}

func TestOCFCreateRelaysGenesisFatalLinesAtTheMgmtStemcell(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "fail-parent-stemcells", "[FATAL] Kit bosh/latest is not available\n")

	code, got := runOCF(t, f)
	wantRefused(t, code, got, ocfStepMgmtStemcell, blocenv.CodeOCFStemcellUploadFailed)

	if msg := got.finished(ocfStepMgmtStemcell).Message; !strings.Contains(msg, "Kit bosh/latest is not available") {
		t.Errorf("the refusal %q lacks genesis's FATAL line", msg)
	}
}

func heldKit(f *vaultFake, kit string) string {
	return filepath.Join(f.repos, "openbao", ".genesis", "kits", kit+"-1.0.0.tar.gz")
}

// When the repository holds no tarball of the kit the env file names, the
// job fetches the kit itself before genesis loads the env, which is the step
// an operator would otherwise do by hand.
func TestVaultCreateFetchesAKitTheRepositoryLacks(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.Remove(heldKit(f, "openbao")))

	code, got := runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d, records %v", code, got)
	}

	if fetches := strings.TrimSpace(f.read(t, "fetches")); fetches != "openbao" {
		t.Errorf("fetch-kit ran with %q, want openbao", fetches)
	}

	if dir := strings.TrimSpace(f.read(t, "fetch-pwd")); filepath.Base(dir) != "openbao" {
		t.Errorf("fetch-kit ran in %q, want the openbao repository", dir)
	}

	if _, err := os.Stat(heldKit(f, "openbao")); err != nil {
		t.Errorf("the kit is not in the repository: %v", err)
	}
}

func TestVaultCreateLeavesAHeldKitAlone(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)

	if code, _ := runVault(t, f); code != 0 {
		t.Fatalf("exit code %d", code)
	}

	if exists(f.out, "fetches") {
		t.Errorf("fetch-kit ran with the kit held: %q", f.read(t, "fetches"))
	}
}

func TestVaultCreateRefusesAKitGenesisCannotFetch(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.Remove(heldKit(f, "openbao")))
	f.write(t, "fail-fetch", "[FATAL] Could not reach the kit's release\n")

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepPreflight, mgmtenv.CodeKitFetchFailed)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "Could not reach the kit's release") {
		t.Errorf("the refusal %q lacks genesis's FATAL line", msg)
	}

	if len(f.calls(t)) != 0 {
		t.Errorf("genesis loaded the env after a failed fetch: %q", f.calls(t))
	}
}

func TestVaultCreateRefusesAFetchThatLeavesNoKit(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.Remove(heldKit(f, "openbao")))
	f.write(t, "fetch-nothing", "")

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepPreflight, mgmtenv.CodeKitFetchFailed)
}

const testVaultStemcell = `{"os":"ubuntu-noble","version":"1.647","name":"bosh-openstack-kvm-ubuntu-noble"}`

// A mgmt director that lacks the stemcell the env pins would fail Genesis's
// preflight with a missing stemcell, so the verb gives it the stemcell by URL
// first, and skips that when the director has it.
func TestVaultCreateSkipsAStemcellTheMgmtDirectorHas(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "stemcells.json", rows(testVaultStemcell))

	code, got := runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if slices.ContainsFunc(f.calls(t), func(c string) bool { return strings.Contains(c, "upload-stemcell") }) {
		t.Errorf("a stemcell the director has was uploaded: %q", f.calls(t))
	}

	if msg := got.finished(vaultStepStemcell).Message; !strings.Contains(msg, "already has stemcell ubuntu-noble/1.647") {
		t.Errorf("the stemcell step finished %q", msg)
	}
}

func TestVaultCreateRefusesAFailedStemcellUpload(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "fail-upload", "")

	code, got := runVault(t, f)
	wantRefused(t, code, got, vaultStepStemcell, blocenv.CodeVaultStemcellUploadFailed)

	if slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("the deploy ran after a failed upload: %q", f.calls(t))
	}
}

// bothPools lists a node whose local and NFS pools can both hold
// stemcells.
func bothPools(c pvepool.Conn, node string) ([]pvepool.Pool, error) {
	local, err := testPools(c, node)
	if err != nil {
		return nil, err
	}

	return append(local, pvepool.Pool{Name: "nfs-images", Type: "nfs", Content: []string{"images", "import"}, Shared: true, Active: true, Enabled: true}), nil
}

// writtenOCFEnv puts an OCF env file that names pool in f's repository.
func writtenOCFEnv(t *testing.T, f *ocfFake, pool string) string {
	t.Helper()

	path := filepath.Join(f.repos, "bosh", testBlocBloc+"-ocf.yml")
	body := mgmtenv.Mark([]byte("---\nbosh-configs:\n  cpi:\n    pve_stemcell_storage: " + pool + "\n"))
	must(t, os.WriteFile(path, body, 0o600))

	return path
}

func TestOCFCreateKeepsTheWrittenStemcellPool(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	inputs := f.o.inputs
	f.o.inputs = func(bloc string) (blocenv.Inputs, error) {
		in, err := inputs(bloc)
		in.Pools = bothPools

		return in, err
	}

	path := writtenOCFEnv(t, f, "nfs-images")

	code, got := runOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if msg := got.finished(blocStepRender).Message; !strings.Contains(msg, "keeping stemcell pool nfs-images") {
		t.Errorf("render finished %q, want it to say the pool is kept", msg)
	}

	body, err := os.ReadFile(path)
	must(t, err)

	if !strings.Contains(string(body), "pve_stemcell_storage: nfs-images") {
		t.Errorf("the pool moved:\n%s", body)
	}
}

func TestOCFCreateDoesNotWriteOverAnUnfitPool(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	path := writtenOCFEnv(t, f, "nfs-images")

	before, err := os.ReadFile(path)
	must(t, err)

	code, got := runOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFConfigMissing)

	after, err := os.ReadFile(path)
	must(t, err)

	if !bytes.Equal(before, after) {
		t.Errorf("the env file was written:\n%s", after)
	}
}
