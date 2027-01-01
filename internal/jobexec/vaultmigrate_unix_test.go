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
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// migrateFakeGenesis wraps the bloc verbs' fake genesis, whose path
// follows it. Like `genesis secrets-provider <alias>`, it points the
// repository it runs in at the alias, unless the file fail-provider makes
// it fail, and it hands every other command to the wrapped fake.
const migrateFakeGenesis = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
if [ "$1" = secrets-provider ]; then
	printf 'secrets-provider %s in %s\n' "$2" "$(basename "$(pwd)")" >> "$out/calls"
	if [ -f "$out/fail-provider" ]; then echo "could not reach the vault" >&2; exit 4; fi
	printf 'secrets_provider:\n  alias: %s\n  url: https://192.0.2.20\n' "$2" > .genesis/config
	echo "the secrets provider is now $2"
	exit 0
fi
exec `

// The safe targets of the test's bloc, and the mgmt target's address.
const (
	testInceptionTarget = testBlocBloc + "-inception"
	testMgmtTarget      = testBlocBloc + "-mgmt"
	testMgmtTargetAddr  = "192.0.2.20:443"
)

// testKV is a vault in memory. It counts the writes made to it, and the
// reads of each path. When tamper is set, it runs before each read with
// that read's number for the path.
type testKV struct {
	mu     sync.Mutex
	data   map[string]map[string]any
	sets   []string
	reads  map[string]int
	tamper func(path string, n int, data map[string]map[string]any)
}

func newTestKV(paths map[string]map[string]any) *testKV {
	return &testKV{data: paths, reads: map[string]int{}}
}

func (v *testKV) GetAll(p string) (map[string]any, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.reads[p]++
	if v.tamper != nil {
		v.tamper(p, v.reads[p], v.data)
	}

	d, ok := v.data[p]
	if !ok {
		return nil, vault.ErrNoSecretFoundAtPath(p)
	}

	out := make(map[string]any, len(d))
	for k, x := range d {
		out[k] = x
	}

	return out, nil
}

func (v *testKV) List(p string) ([]string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	seen := map[string]bool{}

	for k := range v.data {
		rest, ok := strings.CutPrefix(k, p+"/")
		if !ok {
			continue
		}

		head, tail, deeper := strings.Cut(rest, "/")
		if deeper && tail != "" {
			head += "/"
		}

		seen[head] = true
	}

	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}

	sort.Strings(out)

	return out, nil
}

func (v *testKV) Set(p, key string, value any) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.sets = append(v.sets, p+":"+key)

	if v.data[p] == nil {
		v.data[p] = map[string]any{}
	}

	v.data[p][key] = value

	return nil
}

func (v *testKV) value(p, key string) any {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.data[p][key]
}

func (v *testKV) writes() []string {
	v.mu.Lock()
	defer v.mu.Unlock()

	return slices.Clone(v.sets)
}

// testTargets is the host's safe targets: their URLs, and their vaults.
// It records each target it opens and the CA it was opened with.
type testTargets struct {
	mu     sync.Mutex
	urls   map[string]string
	vaults map[string]*testKV
	opened []string
}

func (s *testTargets) url(name string) (string, error) {
	u, ok := s.urls[name]
	if !ok {
		return "", fmt.Errorf("no target %s", name)
	}

	return u, nil
}

func (s *testTargets) open(name string, chainCA []byte) (vault.KV, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	v, ok := s.vaults[name]
	if !ok {
		return nil, fmt.Errorf("no target %s", name)
	}

	s.opened = append(s.opened, name+" ca="+fmt.Sprint(string(chainCA) == testVaultCA))

	return v, nil
}

// migrateFake is the migration on a blocFake, with the two vaults, the
// mgmt vault's nodes, and the marker.
type migrateFake struct {
	*blocFake

	v        vaultMigrate
	from, to *testKV
	targets  *testTargets
	seals    map[string]sealState
	marker   bool
	// markerErr fails every read of the marker.
	markerErr error

	// holders are the holder key files the bloc config names, and
	// threshold the seal threshold it names, zero for none.
	holders   []string
	threshold int
}

func migrateFakeWith(t *testing.T) *migrateFake {
	t.Helper()

	vf := vaultFakeWith(t)
	f := &migrateFake{blocFake: vf.blocFake, seals: map[string]sealState{}}

	// The job reads the inception vault while its target is there and the
	// marker is not.
	vaultInputs := f.d.inputs
	f.d.inputs = func(bloc string) (blocenv.Inputs, error) {
		in, err := vaultInputs(bloc)
		_, ok := f.targets.urls[testInceptionTarget]
		in.FromInception = ok && !f.marker

		return in, err
	}

	inner, err := f.d.genesis.lookPath("genesis")
	must(t, err)

	bin := filepath.Join(t.TempDir(), "genesis")
	writeFake(t, bin, migrateFakeGenesis+inner+` "$@"`+"\n")
	f.d.genesis.lookPath = func(string) (string, error) { return bin, nil }

	f.write(t, "deployments.json", rows(`{"name":"`+testVaultDeployment+`"}`))
	f.write(t, "vms.json", rows(
		`{"instance":"openbao/0","ips":"192.0.2.10"}`,
		`{"instance":"openbao/1","ips":"192.0.2.11"}`))

	for _, addr := range []string{"192.0.2.10:443", "192.0.2.11:443", testMgmtTargetAddr} {
		f.seals[addr] = sealState{Initialized: true, Threshold: 2, Shares: 2}
	}

	f.holders = testHolderFiles(t, 0, 1)

	// The inception vault holds the bloc's config, an env's secrets, and
	// the mgmt vault's backup of its unseal shares.
	f.from = newTestKV(map[string]map[string]any{
		"secret/config/" + testBlocBloc + "/mgmt/net": {"gateway": "192.0.2.1"},
		testVaultSecrets + "/certs/ca":                {"certificate": testVaultCA},
		testVaultSecrets + "/vault/seal/keys":         {"key1": testShareOne, "key2": testShareTwo},
		"secret/ocfp/lab/y/mgmt/cf/admin":             {"password": testRootToken},
		"secret/ocfp/lab/y/mgmt/cf/settings":          {"ports": map[string]any{"http": 80}},
	})

	// The mgmt vault holds what its kit wrote at init.
	f.to = newTestKV(map[string]map[string]any{
		"secret/vault/seal/keys": {"key1": testShareHex},
	})

	f.targets = &testTargets{
		urls:   map[string]string{testInceptionTarget: "https://127.0.0.1:8200", testMgmtTarget: "https://192.0.2.20"},
		vaults: map[string]*testKV{testInceptionTarget: f.from, testMgmtTarget: f.to},
	}

	f.repo(t, "openbao", testInceptionTarget, true)
	f.repo(t, mgmtRepo, testInceptionTarget, false)

	f.v = vaultMigrate{
		blocDeploy: f.d,
		seal: func(_ context.Context, caPEM []byte, addr string) (sealState, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			if string(caPEM) != testVaultCA {
				return sealState{}, fmt.Errorf("asked %s with CA %q", addr, caPEM)
			}

			s, ok := f.seals[addr]
			if !ok {
				return sealState{}, errors.New("connection refused")
			}

			return s, nil
		},
		targets:  f.targets,
		recorded: func(string) (bool, error) { return f.marker, f.markerErr },
		record: func(bloc string) error {
			if bloc != testBlocBloc {
				return fmt.Errorf("recorded %s", bloc)
			}

			f.marker = true

			return nil
		},
		holders: func(bloc string) ([]string, int, error) {
			if bloc != testBlocBloc {
				return nil, 0, fmt.Errorf("holders of %s", bloc)
			}

			f.mu.Lock()
			defer f.mu.Unlock()

			return slices.Clone(f.holders), f.threshold, nil
		},
		firstTarget: func(bloc string) (string, error) {
			if f.marker {
				return bloc + "-mgmt", nil
			}

			return bloc + "-inception", nil
		},
	}

	return f
}

// repo writes a deployment repository whose secrets provider names alias,
// which a git checkout when git is set.
func (f *migrateFake) repo(t *testing.T, name, alias string, git bool) {
	t.Helper()

	dir := filepath.Join(f.repos, name)
	must(t, os.MkdirAll(filepath.Join(dir, ".genesis"), 0o700))

	body := "---\ngenesis_version: 3.2.0\n"
	if alias != "" {
		body += "secrets_provider:\n  alias: " + alias + "\n  url: https://127.0.0.1:8200\n"
	}

	must(t, os.WriteFile(filepath.Join(dir, ".genesis", "config"), []byte(body), 0o600))

	if git {
		must(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o700))
	}
}

func (f *migrateFake) alias(t *testing.T, name string) string {
	t.Helper()

	a, err := repoAlias(filepath.Join(f.repos, name))
	must(t, err)

	return a
}

func runMigrate(t *testing.T, f *migrateFake) (int, mgmtRecords, []byte) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.v.migrate(t.Context(), j)
	if err != nil {
		t.Fatalf("migrate = %d, %v", code, err)
	}

	return code, mgmtRecordsOf(t, buf), buf.Bytes()
}

// rerunMigrate runs the migration again on the same fake. A child that a
// parallel test forks can hold a copy of the lock's descriptor for the
// moment before it execs, so a rerun that finds the env's lock held right
// after the first run gives it back tries again, for up to five seconds.
func rerunMigrate(t *testing.T, f *migrateFake) (int, mgmtRecords, []byte) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for {
		code, recs, raw := runMigrate(t, f)
		if refusedWith(recs) != codeMigrateBusy || !bytes.Contains(raw, []byte("holds the lock of")) || time.Now().After(deadline) {
			return code, recs, raw
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// migrateStepsAll are the step records of a migration that runs every
// step.
var migrateStepsAll = []string{
	"step_started render", "step_finished render succeeded",
	"step_started preflight", "step_finished preflight succeeded",
	"step_started copy", "step_finished copy succeeded",
	"step_started verify", "step_finished verify succeeded",
	"step_started update-secrets", "step_finished update-secrets succeeded",
	"step_started gate", "step_finished gate succeeded",
	"step_started seal-handoff", "step_finished seal-handoff succeeded",
}

// failedAt is the step records of a migration that fails at step.
func failedAt(step string) []string {
	var out []string

	for i := 0; i < len(migrateStepsAll); i += 2 {
		name := strings.TrimPrefix(migrateStepsAll[i], "step_started ")
		if name == step {
			return append(out, migrateStepsAll[i], "step_finished "+step+" failed")
		}

		out = append(out, migrateStepsAll[i], migrateStepsAll[i+1])
	}

	return out
}

// refusedWith returns the code that the failed step's message begins with.
func refusedWith(r mgmtRecords) string {
	for _, e := range r.events {
		if e.Kind == progress.EventStepFinished && e.Outcome == outcomeFailed {
			code, _, _ := strings.Cut(e.Message, ":")

			return code
		}
	}

	return ""
}

func TestVaultMigrateIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbVaultMgmtMigrate]
	if !ok || v.cancelBudget != 90*time.Second || v.run == nil {
		t.Errorf("%s is registered %v with %+v", verbVaultMgmtMigrate, ok, v)
	}

	h := hostVaultMigrate()
	if h.seal == nil || h.targets == nil || h.recorded == nil || h.record == nil || h.firstTarget == nil || h.inputs == nil || h.holders == nil {
		t.Error("the host verb lacks a part")
	}
}

func TestVaultMigrateCopiesVerifiesAndMovesTheRepositories(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	f.repo(t, "elsewhere", "another-vault", false)

	// Another env's vault keeps its own shares in the bloc's vault.
	f.from.data["secret/ocfp/lab/y/ocf/openbao/vault/seal/keys"] = map[string]any{"key1": testOldToken}

	// A teardown moved the shares of an earlier mgmt vault aside.
	retired := testVaultSecrets + "/vault/seal/retired/20261209T100000Z/keys"
	f.from.data[retired] = map[string]any{"key1": testOldToken}

	code, recs, raw := runMigrate(t, f)
	if code != 0 || !slices.Equal(recs.steps(), migrateStepsAll) {
		t.Fatalf("migrate = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	own := testVaultSecrets + "/vault/seal/keys"

	for p, keys := range f.from.data {
		for k, v := range keys {
			if p != own && p != retired && !vault.SameValue(f.to.value(p, k), v) {
				t.Errorf("the mgmt vault lacks %s:%s", p, k)
			}
		}
	}

	if _, held := f.to.data[own]; held {
		t.Error("the mgmt vault holds its own plain unseal shares")
	}

	if _, held := f.to.data[retired]; held {
		t.Error("the mgmt vault holds the unseal shares of the one before it")
	}

	if _, sealed := f.to.data[testHandoffPath]; !sealed {
		t.Error("the mgmt vault lacks the shares sealed to their holders")
	}

	if got := f.from.writes(); len(got) != 0 {
		t.Errorf("the inception vault was written: %v", got)
	}

	if !vault.SameValue(f.to.value("secret/vault/seal/keys", "key1"), testShareHex) {
		t.Error("the kit's own copy of the shares was overwritten")
	}

	for _, r := range []string{"openbao", mgmtRepo} {
		if got := f.alias(t, r); got != testMgmtTarget {
			t.Errorf("the %s repository names %q", r, got)
		}
	}

	if got := f.alias(t, "elsewhere"); got != "another-vault" {
		t.Errorf("a repository on another vault was moved to %q", got)
	}

	if !f.marker {
		t.Error("the marker was not recorded")
	}

	if !slices.Equal(f.commits, []string{"openbao/.genesis/config"}) {
		t.Errorf("commits = %v", f.commits)
	}

	if !slices.Contains(f.targets.opened, testMgmtTarget+" ca=true") {
		t.Errorf("the mgmt target was opened %v, not pinned to the vault's CA", f.targets.opened)
	}

	wantProgress(t, recs, "copy", "copied=5")
	wantProgress(t, recs, "verify", "matched=5")
	wantProgress(t, recs, "gate", "marker=recorded")
	wantWarning(t, recs, "update-secrets", "elsewhere")
	wantNoSecret(t, "the job's records", raw, false)
}

// The inception vault gives the CA certificate up to the move, and afterward
// only the mgmt vault itself has it, which can't give it while it is sealed.
func TestVaultMigrateKeepsTheVaultsCAOnTheHost(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)

	code, recs, _ := runMigrate(t, f)
	if code != 0 {
		t.Fatalf("migrate = %d with logs %v", code, recs.logs)
	}

	wantKeptCA(t, f.state)
}

// A rerun after the move reads the CA certificate from the mgmt vault itself.
// It leaves a copy from before the move as it is and says nothing about it,
// and it makes no copy when there is none.
func TestVaultMigrateRerunAfterTheMoveKeepsNoCA(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)

	code, _, _ := runMigrate(t, f)
	if code != 0 {
		t.Fatal("the first run failed")
	}

	code, recs, _ := rerunMigrate(t, f)
	if code != 0 {
		t.Fatalf("rerun = %d with logs %v", code, recs.logs)
	}

	wantKeptCA(t, f.state)

	if n := unsealWarnings(recs); n != 0 {
		t.Errorf("%d warnings name ocfp vault unseal on a host with a copy", n)
	}

	must(t, os.RemoveAll(filepath.Join(f.state, "vault")))

	code, recs, _ = rerunMigrate(t, f)
	if code != 0 {
		t.Fatalf("rerun without a copy = %d with logs %v", code, recs.logs)
	}

	wantNoKeptCA(t, f.state, recs, blocStepPreflight)
}

// With the marker missing and the inception target gone, the job reads the CA
// certificate from the mgmt vault, so it keeps no copy even though nothing
// says that the bloc migrated.
func TestVaultMigrateWithNoMarkerAndNoInceptionKeepsNoCA(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	delete(f.targets.urls, testInceptionTarget)
	delete(f.targets.vaults, testInceptionTarget)

	code, recs, _ := runMigrate(t, f)
	if code == 0 {
		t.Error("the migration ran with no inception vault")
	}

	wantNoKeptCA(t, f.state, recs, blocStepPreflight)
}

func TestVaultMigrateRerunAfterTheMoveWritesNothing(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)

	code, _, _ := runMigrate(t, f)
	if code != 0 {
		t.Fatal("the first run failed")
	}

	writes, opened := len(f.to.writes()), len(f.targets.opened)

	// The inception vault falls behind once the bloc has moved, which the
	// rerun must not take for a mismatch.
	f.from.data["secret/ocfp/lab/y/mgmt/cf/admin"]["password"] = testOldToken

	code, recs, _ := rerunMigrate(t, f)
	if code != 0 || !slices.Equal(recs.steps(), migrateStepsAll) {
		t.Fatalf("rerun = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	if got := f.to.writes(); len(got) != writes {
		t.Errorf("the rerun wrote %v", got[writes:])
	}

	// The rerun opens the inception vault only to carry the bloc's
	// Cloudflare keys, which it holds none of here.
	if got := f.targets.opened[opened:]; !slices.Equal(got, []string{testMgmtTarget + " ca=true", testInceptionTarget + " ca=false"}) {
		t.Errorf("the rerun opened %v", got)
	}

	if got := f.calls(t); slices.ContainsFunc(got[len(got)/2:], func(c string) bool { return strings.HasPrefix(c, "secrets-provider") }) {
		t.Errorf("the rerun moved a repository again: %v", got)
	}

	wantFinished(t, recs, "copy", "skipped")
	wantFinished(t, recs, "verify", "skipped")
}

func TestVaultMigrateRerunUpdatesAKeyItWroteBefore(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)

	// A first run that stops at verify leaves the copy, its ledger, and
	// every repository on the inception vault.
	f.seals["192.0.2.11:443"] = sealState{Initialized: true}
	f.to.data["secret/kept"] = map[string]any{"k": "v"}

	f.write(t, "fail-provider", "")

	code, recs, _ := runMigrate(t, f)
	if code != 1 || refusedWith(recs) != codeMigrateProviderFailed {
		t.Fatalf("first run = %d, %v", code, recs.steps())
	}

	if f.marker || f.alias(t, "openbao") != testInceptionTarget {
		t.Fatal("a failed move recorded the marker or moved the repository")
	}

	must(t, os.Remove(filepath.Join(f.out, "fail-provider")))

	// The inception vault's value changes before the rerun.
	f.from.data["secret/ocfp/lab/y/mgmt/cf/admin"]["password"] = testOldToken

	code, recs, _ = rerunMigrate(t, f)
	if code != 0 {
		t.Fatalf("rerun = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	if !vault.SameValue(f.to.value("secret/ocfp/lab/y/mgmt/cf/admin", "password"), testOldToken) {
		t.Error("the rerun did not update the key it wrote before")
	}

	wantProgress(t, recs, "copy", "updated=1")
}

func TestVaultMigrateRefusesToOverwriteAKeyItDidNotWrite(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	f.to.data["secret/ocfp/lab/y/mgmt/cf/admin"] = map[string]any{"password": testShareHex}

	code, recs, raw := runMigrate(t, f)
	if code != 1 || refusedWith(recs) != codeMigrateConflict || !slices.Equal(recs.steps(), failedAt("copy")) {
		t.Fatalf("migrate = %d with steps %v", code, recs.steps())
	}

	if !vault.SameValue(f.to.value("secret/ocfp/lab/y/mgmt/cf/admin", "password"), testShareHex) {
		t.Error("a key the job did not write was overwritten")
	}

	if !vault.SameValue(f.to.value("secret/ocfp/lab/y/mgmt/cf/settings", "ports"), map[string]any{"http": 80}) {
		t.Error("the other keys were not copied")
	}

	if !strings.Contains(string(raw), "secret/ocfp/lab/y/mgmt/cf/admin:password") {
		t.Error("the refusal does not name the conflicting key")
	}

	if f.marker || f.alias(t, "openbao") != testInceptionTarget {
		t.Error("a conflict let the move go on")
	}

	wantNoSecret(t, "the job's records", raw, false)
}

func TestVaultMigrateRefusesAKeyThatChangesAfterTheCopy(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)

	// The copy reads the key's path twice, before and after its write, and
	// the verify reads it a third time.
	admin := "secret/ocfp/lab/y/mgmt/cf/admin"
	f.to.tamper = func(p string, n int, data map[string]map[string]any) {
		if p == admin && n == 3 {
			data[p]["password"] = testOldToken
		}
	}

	code, recs, raw := runMigrate(t, f)
	if code != 1 || refusedWith(recs) != codeMigrateMismatch || !slices.Equal(recs.steps(), failedAt("verify")) {
		t.Fatalf("migrate = %d, refused with %q, steps %v", code, refusedWith(recs), recs.steps())
	}

	if !strings.Contains(string(raw), admin+":password") {
		t.Error("the refusal does not name the differing key")
	}

	if f.marker || f.alias(t, "openbao") != testInceptionTarget {
		t.Error("a mismatch let the move go on")
	}

	wantNoSecret(t, "the job's records", raw, false)
}

func TestVaultMigrateCompareNamesMissingAndDifferingKeysOnly(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	x := &migrateRun{from: f.from, to: newTestKV(map[string]map[string]any{
		"secret/ocfp/lab/y/mgmt/cf/admin": {"password": testOldToken},
	})}

	j, buf := newTestJob(t)
	x.vaultRun = &vaultRun{blocRun: newBlocRun(f.d, migrateKind(), j)}

	r, err := x.compare(t.Context(), codeMigrateVerifyFailed)
	must(t, err)

	if r.Matched != 0 || len(r.Differing) != 1 || len(r.Missing) != 5 {
		t.Fatalf("compare = %+v", r)
	}

	refusal := r.refusal(codeMigrateMismatch)
	if refusal == nil || !strings.HasPrefix(refusal.Error(), codeMigrateMismatch+": ") {
		t.Fatalf("refusal = %v", refusal)
	}

	wantNoSecret(t, "the refusal", []byte(refusal.Error()), false)
	wantNoSecret(t, "the job's records", buf.Bytes(), false)
}

// A compare that found no key at all proves nothing about the mgmt vault.
func TestVaultMigrateCompareRefusesAnEmptyInceptionVault(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	x := &migrateRun{from: newTestKV(map[string]map[string]any{}), to: f.from, inception: testInceptionTarget}

	j, _ := newTestJob(t)
	x.vaultRun = &vaultRun{blocRun: newBlocRun(f.d, migrateKind(), j)}

	_, err := x.compare(t.Context(), codeMigrateVerifyFailed)
	if err == nil || !strings.HasPrefix(err.Error(), codeMigrateVerifyFailed+": ") {
		t.Fatalf("compare = %v, want %s", err, codeMigrateVerifyFailed)
	}

	for _, part := range []string{testInceptionTarget, migrateSecretRoot + "/"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the refusal %q does not name %q", err, part)
		}
	}
}

// wantRefusalNames checks that the job's refusal holds each part and
// suggests no deletion.
func wantRefusalNames(t *testing.T, r mgmtRecords, parts ...string) {
	t.Helper()

	i := slices.IndexFunc(r.events, func(e progress.Event) bool {
		return e.Kind == progress.EventStepFinished && e.Outcome == outcomeFailed
	})
	if i < 0 {
		t.Fatalf("no refusal in %q", r.steps())
	}

	msg := r.events[i].Message
	for _, part := range parts {
		if !strings.Contains(msg, part) {
			t.Errorf("the refusal %q does not name %q", msg, part)
		}
	}

	for _, word := range []string{"delete", "remove", "wipe"} {
		if strings.Contains(strings.ToLower(msg), word) {
			t.Errorf("the refusal %q suggests a deletion", msg)
		}
	}
}

func TestVaultMigrateRefusalsBelongToTheirSteps(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, code, step string
		set              func(t *testing.T, f *migrateFake)
	}{
		{"busy", codeMigrateBusy, "preflight", func(_ *testing.T, f *migrateFake) {
			f.procs = []mgmtProc{{pid: 4242, args: []string{"/usr/bin/perl", "/usr/local/bin/genesis", "cf-env", "deploy"}}}
		}},
		{"mgmt down", codeMigrateMgmtDown, "preflight", func(_ *testing.T, f *migrateFake) { f.answering = nil }},
		{"no mgmt target", codeMigrateTargetMissing, "preflight", func(_ *testing.T, f *migrateFake) {
			delete(f.targets.urls, testMgmtTarget)
		}},
		{"no inception target", codeMigrateTargetMissing, "preflight", func(_ *testing.T, f *migrateFake) {
			delete(f.targets.vaults, testInceptionTarget)
		}},
		{"untrusted target", codeMigrateTargetUntrusted, "preflight", func(_ *testing.T, f *migrateFake) {
			delete(f.seals, testMgmtTargetAddr)
		}},
		{"http target", codeMigrateTargetUntrusted, "preflight", func(_ *testing.T, f *migrateFake) {
			f.targets.urls[testMgmtTarget] = "http://192.0.2.20"
		}},
		{"unreadable marker", blocenv.CodeVaultMarkerUnreadable, "preflight", func(_ *testing.T, f *migrateFake) {
			f.markerErr = errTestMarker
		}},
		{"marker unreadable at the gate", blocenv.CodeVaultMarkerUnreadable, "gate", func(_ *testing.T, f *migrateFake) {
			f.v.firstTarget = func(string) (string, error) { return "", errTestMarker }
		}},
		{"unreadable seal status", codeMigrateSealed, "preflight", func(_ *testing.T, f *migrateFake) {
			delete(f.seals, "192.0.2.10:443")
		}},
		{"sealed node", codeMigrateSealed, "preflight", func(_ *testing.T, f *migrateFake) {
			f.seals["192.0.2.11:443"] = sealState{Initialized: true, Sealed: true}
		}},
		{"no repository", codeMigrateConfigMissing, "render", func(t *testing.T, f *migrateFake) {
			t.Helper()
			must(t, os.RemoveAll(filepath.Join(f.repos, "openbao")))
		}},
		{"nothing in the inception vault", codeMigrateVerifyFailed, "verify", func(_ *testing.T, f *migrateFake) {
			f.targets.vaults[testInceptionTarget] = newTestKV(map[string]map[string]any{})
		}},
		{"provider fails", codeMigrateProviderFailed, "update-secrets", func(t *testing.T, f *migrateFake) {
			t.Helper()
			f.write(t, "fail-provider", "")
		}},
		{"client stays on inception", codeMigrateGateFailed, "gate", func(_ *testing.T, f *migrateFake) {
			f.v.firstTarget = func(bloc string) (string, error) { return bloc + "-inception", nil }
		}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := migrateFakeWith(t)
			c.set(t, f)
			f.v.blocDeploy = f.d

			code, recs, raw := runMigrate(t, f)
			if code != 1 || refusedWith(recs) != c.code || !slices.Equal(recs.steps(), failedAt(c.step)) {
				t.Fatalf("migrate = %d, refused with %q, steps %v, logs %v", code, refusedWith(recs), recs.steps(), recs.logs)
			}

			if c.step != "gate" && f.marker {
				t.Error("a refused run recorded the marker")
			}

			wantNoSecret(t, "the job's records", raw, false)
		})
	}
}

func TestVaultMigrateNeverOpensAnUntrustedMgmtTarget(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	delete(f.seals, testMgmtTargetAddr)

	code, _, _ := runMigrate(t, f)
	if code != 1 || len(f.targets.opened) != 0 {
		t.Errorf("migrate = %d, and opened %v", code, f.targets.opened)
	}
}

func TestVaultMigrateHoldsTheVaultEnvsLock(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	dir := filepath.Join(f.state, "vault", testBlocBloc+"-mgmt")
	must(t, os.MkdirAll(dir, 0o700))

	l, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)

	t.Cleanup(func() { _ = l.Close() })
	must(t, lockOut(l))

	code, recs, _ := runMigrate(t, f)
	if code != 1 || refusedWith(recs) != codeMigrateBusy {
		t.Errorf("migrate = %d, refused with %q", code, refusedWith(recs))
	}
}

func TestTargetAddrTakesHTTPSOnly(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"https://192.0.2.20":          "192.0.2.20:443",
		"https://vault.example:8200/": "vault.example:8200",
		"https://[2001:db8::1]:8200":  net.JoinHostPort("2001:db8::1", "8200"),
		"http://192.0.2.20":           "",
		"192.0.2.20:443":              "",
		"https://":                    "",
	}

	for in, want := range cases {
		got, err := targetAddr(in)
		if got != want || (want == "") != (err != nil) {
			t.Errorf("targetAddr(%q) = %q, %v", in, got, err)
		}
	}
}

func TestNamesCapsTheList(t *testing.T) {
	t.Parallel()

	all := make([]string, migrateNamesMax+3)
	for i := range all {
		all[i] = fmt.Sprintf("p%d:k", i)
	}

	got := names(all)
	if !strings.HasSuffix(got, ", and 3 more") || strings.Contains(got, fmt.Sprintf("p%d:k", migrateNamesMax)) {
		t.Errorf("names = %q", got)
	}

	if names(nil) != "none" {
		t.Error("no names are not none")
	}
}

// TestVaultMigrateFilesNameNoClosedProduct keeps the closed product's name
// out of the migration's files.
func TestVaultMigrateFilesNameNoClosedProduct(t *testing.T) {
	t.Parallel()

	closed := "cos" + "mos"

	for _, name := range []string{
		"vaultmigrate.go", "vaultmigrate_unix_test.go",
		"../vault/copykey.go", "../vault/copykey_test.go",
		"../vault/client_target.go", "../vault/client_target_test.go",
	} {
		data, err := os.ReadFile(name) //nolint:gosec // the package's own files
		must(t, err)

		if strings.Contains(strings.ToLower(string(data)), closed) {
			t.Errorf("%s names the closed product", name)
		}
	}
}

func wantProgress(t *testing.T, r mgmtRecords, step, msg string) {
	t.Helper()

	for _, e := range r.events {
		if e.Kind == progress.EventStepProgress && e.Step == step && e.Message == msg {
			return
		}
	}

	t.Errorf("no progress %q for %s", msg, step)
}

func wantWarning(t *testing.T, r mgmtRecords, step, part string) {
	t.Helper()

	for _, e := range r.events {
		if e.Kind == progress.EventWarning && e.Step == step && strings.Contains(e.Message, part) {
			return
		}
	}

	t.Errorf("no warning naming %q for %s", part, step)
}

func wantFinished(t *testing.T, r mgmtRecords, step, part string) {
	t.Helper()

	for _, e := range r.events {
		if e.Kind == progress.EventStepFinished && e.Step == step && strings.Contains(e.Message, part) {
			return
		}
	}

	t.Errorf("%s did not finish with %q", step, part)
}

// testCFSecrets is the path of the bloc's Cloudflare secrets.
const testCFSecrets = "secret/" + testBlocBloc + "/cloudflare"

func TestVaultMigrateCopiesTheBlocsCloudflareSecrets(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	f.from.data[testCFSecrets] = map[string]any{"api_token": testCFToken}

	code, recs, raw := runMigrate(t, f)
	if code != 0 {
		t.Fatalf("migrate = %d with steps %v", code, recs.steps())
	}

	if got := f.to.value(testCFSecrets, "api_token"); got != testCFToken {
		t.Error("the mgmt vault does not hold the bloc's Cloudflare token")
	}

	if !slices.Contains(recs.logs, "stdout: copied "+testCFSecrets+":api_token") {
		t.Errorf("logs %q do not name the copied token by path and key", recs.logs)
	}

	if bytes.Contains(raw, []byte(testCFToken)) {
		t.Error("the job's records hold the token")
	}
}

func TestVaultMigrateRerunCarriesCloudflareSecretsAddedAfterTheMove(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)

	code, _, _ := runMigrate(t, f)
	if code != 0 {
		t.Fatal("the first run failed")
	}

	writes := len(f.to.writes())

	// An operator wrote the token, and another key, to the inception vault
	// after the move. The mgmt vault already holds its own zone id.
	f.from.data[testCFSecrets] = map[string]any{"api_token": testCFToken, "zone_id": "fake-zone-inception"}
	f.to.data[testCFSecrets] = map[string]any{"zone_id": "fake-zone-mgmt"}

	code, recs, raw := rerunMigrate(t, f)
	if code != 0 || !slices.Equal(recs.steps(), migrateStepsAll) {
		t.Fatalf("rerun = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	if got := f.to.value(testCFSecrets, "api_token"); got != testCFToken {
		t.Error("the rerun did not carry the token to the mgmt vault")
	}

	if got := f.to.value(testCFSecrets, "zone_id"); got != "fake-zone-mgmt" {
		t.Errorf("the rerun replaced the mgmt vault's zone_id with %v", got)
	}

	if got := f.to.writes()[writes:]; len(got) != 1 {
		t.Errorf("the rerun wrote %v, want the one carried key", got)
	}

	if !slices.Contains(recs.logs, "stdout: copied "+testCFSecrets+":api_token") || !slices.Contains(recs.logs, "stdout: kept the mgmt vault's "+testCFSecrets+":zone_id") {
		t.Errorf("logs %q do not name the carried and kept keys", recs.logs)
	}

	wantFinished(t, recs, "copy", "carried 1 key")
	wantFinished(t, recs, "verify", "skipped")

	if bytes.Contains(raw, []byte(testCFToken)) || bytes.Contains(raw, []byte("fake-zone-")) {
		t.Error("the job's records hold a value")
	}
}

func TestVaultMigrateRerunSkipsTheCarryWithoutTheInceptionVault(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)

	code, _, _ := runMigrate(t, f)
	if code != 0 {
		t.Fatal("the first run failed")
	}

	writes := len(f.to.writes())

	// The inception vault was decommissioned.
	f.targets.mu.Lock()
	delete(f.targets.vaults, testInceptionTarget)
	f.targets.mu.Unlock()

	code, recs, _ := rerunMigrate(t, f)
	if code != 0 || !slices.Equal(recs.steps(), migrateStepsAll) {
		t.Fatalf("rerun = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	if got := f.to.writes(); len(got) != writes {
		t.Errorf("the rerun wrote %v", got[writes:])
	}

	wantFinished(t, recs, "copy", "the inception vault cannot be opened")
}
