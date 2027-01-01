//go:build unix

package jobexec

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// tdFakeBosh is a stand-in for the bosh CLI that reaches the mgmt director
// through its environment, as the verbs do once the mgmt vault is gone. It
// shares deps-mgmt, orphans-mgmt, and down-mgmt with tdFakeGenesis. Each
// call goes to bosh-calls as "<args> @<directory> creds=<set or none>".
// delete-env removes its state and takes the director down, unless
// delenv-fails exists, when it exits 1 and leaves the state, or
// delenv-stemcell-fails exists, when it removes that file, writes a state
// that names only a stemcell, and exits 1. delete-deployment removes its
// deployment from deps-mgmt, and delete-disk its disk from orphans-mgmt.
// configs lists configs-mgmt, and delete-config removes its config from it.
// disks answers first as tdFakeRefused says.
const tdFakeBosh = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
` + tdFakeRefused + `
creds=none
[ -n "${BOSH_CLIENT_SECRET:-}" ] && [ -n "${BOSH_CA_CERT:-}" ] && creds=set
printf '%s @%s creds=%s\n' "$*" "$(basename "$PWD")" "$creds" >> "$out/bosh-calls"
rows() {
	printf '{"Tables":[{"Rows":['
	sep=""
	if [ -f "$2" ]; then
		while IFS= read -r l; do
			[ -n "$l" ] || continue
			printf '%s{"%s":"%s"}' "$sep" "$1" "$l"
			sep=","
		done < "$2"
	fi
	printf ']}]}\n'
}
orphans() {
	printf '{"Tables":[{"Rows":['
	sep=""
	if [ -f "$1" ]; then
		while IFS=' ' read -r cid dep; do
			[ -n "$cid" ] || continue
			printf '%s{"disk_cid":"%s","deployment":"%s"}' "$sep" "$cid" "${dep:-}"
			sep=","
		done < "$1"
	fi
	printf ']}]}\n'
}
unorphan() {
	awk -v c="$2" '$1 != c' "$1" > "$1.tmp" || true
	mv "$1.tmp" "$1"
}
configs() {
	printf '{"Tables":[{"Rows":['
	sep=""
	if [ -f "$1" ]; then
		while IFS=' ' read -r type name; do
			[ -n "$type" ] || continue
			printf '%s{"type":"%s","name":"%s"}' "$sep" "$type" "$name"
			sep=","
		done < "$1"
	fi
	printf ']}]}\n'
}
[ "$1" = -n ] && shift
dep=""
case "$1" in --deployment=*) dep="${1#--deployment=}"; shift ;; esac
if [ "$1" = delete-env ]; then
	state="$4"
	printf 'stemcells=%s\n' "$(grep -c sc-1 "$state")" >> "$out/bosh-calls"
	[ -f "$out/delenv-fails" ] && { echo "delete-env failed" >&2; exit 1; }
	if [ -f "$out/delenv-stemcell-fails" ]; then
		rm "$out/delenv-stemcell-fails"
		printf '{"current_vm_cid":"","current_disk_id":"","disks":[],"stemcells":[{"id":"sc-1"}],"current_stemcell_id":"sc-1"}' > "$state"
		echo "stemcell sc-1 not found" >&2
		exit 1
	fi
	rm -f "$state"
	: > "$out/down-mgmt"
	echo "deleted the env"
	exit 0
fi
[ "$creds" = set ] && [ -n "${BOSH_ENVIRONMENT:-}" ] || { echo "no director" >&2; exit 1; }
[ -f "$out/down-mgmt" ] && { echo "director unreachable" >&2; exit 1; }
case "$1" in
deployments) rows name "$out/deps-mgmt" ;;
disks) refused mgmt; orphans "$out/orphans-mgmt" ;;
clean-up) : > "$out/orphans-mgmt"; echo cleaned ;;
delete-disk) unorphan "$out/orphans-mgmt" "$2"; echo "deleted disk $2" ;;
configs) configs "$out/configs-mgmt" ;;
delete-config)
	if [ -f "$out/configs-mgmt" ]; then
		awk -v t="${2#--type=}" -v n="${3#--name=}" '!($1 == t && $2 == n)' "$out/configs-mgmt" > "$out/configs-mgmt.tmp" || true
		mv "$out/configs-mgmt.tmp" "$out/configs-mgmt"
	fi
	echo "deleted config ${3#--name=}"
	;;
delete-deployment)
	grep -vx "$dep" "$out/deps-mgmt" > "$out/deps-mgmt.tmp" || true
	mv "$out/deps-mgmt.tmp" "$out/deps-mgmt"
	echo "deleted $dep"
	;;
*) echo "bosh $1 $dep" ;;
esac
`

// The mgmt director's admin secret and CA, which no record may hold.
const (
	tdAdminPass  = "adminpass-Zx8Cv6Bn"
	tdDirectorCA = "-----BEGIN CERTIFICATE-----\nMIIBtdDirectorCA\n-----END CERTIFICATE-----\n"
	tdDirectorIP = "192.0.2.9"
	tdRecord     = "20261201T000000Z"
)

// tdDirectorID is the director_id of create-env's state, which the CPI
// writes in the owner tag of the director's VM.
const tdDirectorID = "1f0c2d34-5a6b-4c7d-8e9f-0a1b2c3d4e5f"

// tdPVEToken and tdPVEPass are made-up Proxmox VE credentials, which no
// record of a job may hold.
const (
	tdPVEToken = "cpi@pve!bosh=made-up-token-5d1e"
	tdPVEPass  = "made-up-pve-password-9a2c"
)

// tdMgmtManifest and tdMgmtVars are the director's recorded manifest and
// vars, with the create-env CPI's properties as the bosh kit writes them.
const tdMgmtManifest = `name: bosh
cloud_provider:
  properties:
    pve:
      host: ((pve_host_operator))
      port: ((pve_port))
      user: ((pve_user))
      password: ((pve_password))
      api_token: ((pve_api_token))
      verify_ssl: ((pve_verify_ssl))
`

const tdMgmtVars = "director_name: bosh\npve_host_operator: pve.example.test\npve_port: 8006\npve_user: cpi@pve\npve_password: \"\"\npve_api_token: " + tdPVEToken + "\npve_verify_ssl: false\n"

const tdCreateEnvState = `{"director_id":"` + tdDirectorID + `","current_vm_cid":"vm-1","current_disk_id":"disk-1","disks":[{"cid":"disk-1"}],"stemcells":[{"id":"sc-1"}],"current_stemcell_id":"sc-1"}`

// tdArtifacts is a deploy record's artifacts holding files.
func tdArtifacts(t *testing.T, files map[string]string) string {
	t.Helper()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)

	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for n := range files {
			if !yield(n) {
				return
			}
		}
	}) {
		must(t, tw.WriteHeader(&tar.Header{Name: "./" + name, Mode: 0o600, Size: int64(len(files[name])), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(files[name]))
		must(t, err)
	}

	must(t, tw.Close())
	must(t, zw.Close())

	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// tdMgmtFake is the teardown fake with the bloc's vaults, a home on a
// persistent filesystem, and the bosh CLI.
type tdMgmtFake struct {
	*tdFake

	home    string
	onRoot  bool
	mgmtKV  *testKV
	targets *testTargets
}

func tdMgmtFakeWith(t *testing.T, verb string) *tdMgmtFake {
	t.Helper()

	f := &tdMgmtFake{tdFake: tdFakeWith(t), home: t.TempDir()}
	f.unwound(t, verb)

	writeFake(t, filepath.Join(f.bin, "bosh"), tdFakeBosh)

	recs := recordsPath(tdMgmt)
	whole := map[string]string{tdMgmt + "-state.json": tdCreateEnvState, tdMgmt + ".yml": tdMgmtManifest, tdMgmt + ".vars": tdMgmtVars, tdMgmt + "-output.log": "done\n"}

	f.mgmtKV = newTestKV(map[string]map[string]any{
		path.Join(recs, tdRecord):           {"action": "deploy", "artifacts": tdArtifacts(t, whole)},
		path.Join(recs, "20261205T000000Z"): {"action": "check", "artifacts": tdArtifacts(t, whole)},
		path.Join(recs, "20261208T000000Z"): {"action": "deploy", "artifacts": tdArtifacts(t, map[string]string{tdMgmt + ".yml": "name: bosh\n"})},
		path.Join(vault.SecretPrefix, "exodus", tdMgmt, mgmtRepo): {
			"url": "https://" + tdDirectorIP + ":25555", "ca_cert": tdDirectorCA, "admin_username": "admin", "admin_password": tdAdminPass,
		},
		path.Join(vault.SecretPrefix, "config", testBlocBloc, "net"): {"cidr": "10.0.0.0/24"},
	})

	f.targets = &testTargets{vaults: map[string]*testKV{
		testBlocBloc + vault.InceptionTargetSuffix: newTestKV(map[string]map[string]any{
			path.Join(vault.SecretPrefix, "config", testBlocBloc, "net"): {"cidr": "10.0.0.0/24"},
		}),
		tdMgmt: f.mgmtKV,
	}}

	f.t.home = func() (string, error) { return f.home, nil }
	f.t.persistent = func(string) (bool, error) { return !f.onRoot, nil }
	f.t.targets = f.targets

	marker := filepath.Join(f.state, testBlocBloc, vault.MigratedMarkerName)
	must(t, os.MkdirAll(filepath.Dir(marker), 0o700))
	must(t, os.WriteFile(marker, nil, 0o600))

	for repo, alias := range map[string]string{"concourse": tdMgmt, mgmtRepo: tdMgmt, "openbao": testBlocBloc + vault.InceptionTargetSuffix} {
		must(t, os.WriteFile(filepath.Join(f.repos, repo, ".genesis", "config"), []byte("secrets_provider:\n  alias: "+alias+"\n"), 0o600))
	}

	must(t, os.MkdirAll(filepath.Join(f.repos, "concourse", ".git"), 0o700))

	return f
}

func (f *tdMgmtFake) tdDir() string { return filepath.Join(f.state, tdState, testBlocBloc) }

func (f *tdMgmtFake) marker(t *testing.T) tdRescueMarker {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(f.tdDir(), tdRescueMarkerName))
	must(t, err)

	var m tdRescueMarker
	must(t, json.Unmarshal(b, &m))

	return m
}

func (f *tdMgmtFake) boshCalls(t *testing.T) []string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(f.out, "bosh-calls"))
	if os.IsNotExist(err) {
		return nil
	}

	must(t, err)

	if bytes.Contains(b, []byte(tdAdminPass)) || bytes.Contains(b, []byte("MIIBtdDirectorCA")) {
		t.Errorf("bosh got a secret on its command line: %q", b)
	}

	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// rescued runs the rescue and fails the test unless it passes.
func (f *tdMgmtFake) rescued(t *testing.T) {
	t.Helper()

	code, got := runTD(t, f.tdFake, teardownDeploy.rescueVerb)
	if code != 0 {
		t.Fatalf("rescue = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
	}
}

// vaultGone runs the mgmt vault's teardown and fails the test unless it
// passes.
func (f *tdMgmtFake) vaultGone(t *testing.T) {
	t.Helper()

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtVault)
	if code != 0 {
		t.Fatalf("mgmt-vault = %d, %q, %q", code, got.steps(), got.logs)
	}
}

func TestTeardownRescueWritesAndVerifiesTheFiles(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)

	code, got := runTD(t, f.tdFake, teardownDeploy.rescueVerb)
	if code != 0 {
		t.Fatalf("rescue = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
	}

	if _, err := os.Stat(filepath.Join(f.tdDir(), "rescue-verified")); err != nil {
		t.Errorf("the rescue marker is not where the contract puts it: %v", err)
	}

	m := f.marker(t)
	if m.Record != tdRecord || filepath.Dir(m.Dir) != filepath.Join(f.home, "ocfp", "rescue", testBlocBloc) {
		t.Errorf("the marker = %+v, want the record %s under the home's rescue directory", m, tdRecord)
	}

	var names []string
	for _, x := range m.Files {
		names = append(names, x.Name)
	}

	want := []string{tdRescueConfigName, tdRescueExodusName, tdMgmt + "-state.json", tdMgmt + ".vars", tdMgmt + ".yml"}
	if slices.Sort(names); !slices.Equal(names, want) {
		t.Errorf("rescued %q, want %q", names, want)
	}

	fi, err := os.Stat(m.Dir)
	must(t, err)

	if fi.Mode().Perm() != 0o700 {
		t.Errorf("the rescue directory is %v, want 0700", fi.Mode().Perm())
	}

	all := strings.Join(got.logs, "\n")
	for _, s := range got.events {
		all += "\n" + s.Message
	}

	for _, x := range m.Files {
		fi, err := os.Stat(filepath.Join(m.Dir, x.Name))
		must(t, err)

		if fi.Mode().Perm() != 0o600 || fi.Size() != x.Size {
			t.Errorf("%s is %v and %d bytes, want 0600 and %d", x.Name, fi.Mode().Perm(), fi.Size(), x.Size)
		}

		if strings.Contains(all, x.SHA256) {
			t.Errorf("the job's records name the digest of %s", x.Name)
		}
	}

	state, err := os.ReadFile(filepath.Join(m.Dir, tdMgmt+"-state.json"))
	must(t, err)

	if string(state) != tdCreateEnvState {
		t.Errorf("the rescued state = %q", state)
	}

	if got := f.targets.opened; len(got) != 1 || !strings.HasPrefix(got[0], tdMgmt+" ") {
		t.Errorf("opened %q, want the mgmt vault alone while the bloc is migrated", got)
	}

	code, got = runTD(t, f.tdFake, teardownDeploy.rescueVerb)
	if code != 0 || !strings.Contains(got.finished(blocStepPreflight).Message, "still whole, so every step skips") {
		t.Fatalf("a second rescue = %d, %q", code, got.finished(blocStepPreflight).Message)
	}

	if again := f.marker(t); again.Dir != m.Dir {
		t.Errorf("a second rescue moved to %s", again.Dir)
	}
}

func TestTeardownRescueRefusesOffTheDataDisk(t *testing.T) {
	t.Parallel()

	for _, dry := range []bool{false, true} {
		f := tdMgmtFakeWith(t, verbTeardownRescue)
		f.onRoot, f.dry = true, dry

		code, got := runTD(t, f.tdFake, teardownDeploy.rescueVerb)
		if code == 0 || refusedWith(got) != codeTeardownRescueNotPersistent {
			t.Fatalf("dry %v: rescue on the root filesystem = %d, %q, want %s", dry, code, got.steps(), codeTeardownRescueNotPersistent)
		}
	}
}

func TestTeardownRescueDryRunWritesNothing(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.dry = true

	code, got := runTD(t, f.tdFake, teardownDeploy.rescueVerb)
	if code != 0 {
		t.Fatalf("a dry rescue = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
	}

	if msg := got.finished(tdStepRescueCreateEnv).Message; !strings.Contains(msg, "dry run: would write") || !strings.Contains(msg, tdRecord) {
		t.Errorf("the rescue says %q", msg)
	}

	if _, err := os.Stat(filepath.Join(f.home, "ocfp")); !os.IsNotExist(err) {
		t.Errorf("a dry run made the rescue directory: %v", err)
	}

	if _, err := os.Stat(filepath.Join(f.tdDir(), tdRescueMarkerName)); !os.IsNotExist(err) {
		t.Errorf("a dry run wrote the marker: %v", err)
	}
}

func TestTeardownRescueRefusesWithoutDirectorExodus(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	delete(f.mgmtKV.data, path.Join(vault.SecretPrefix, "exodus", tdMgmt, mgmtRepo))

	code, got := runTD(t, f.tdFake, teardownDeploy.rescueVerb)
	if code == 0 || refusedWith(got) != codeTeardownExportFailed {
		t.Fatalf("rescue = %d, %q, want %s", code, got.steps(), codeTeardownExportFailed)
	}

	if _, err := os.Stat(filepath.Join(f.tdDir(), tdRescueMarkerName)); !os.IsNotExist(err) {
		t.Errorf("a failed rescue wrote the marker: %v", err)
	}
}

func TestTeardownMgmtVaultRefusesWithoutAWholeRescue(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtVault)
	if code == 0 || refusedWith(got) != codeTeardownRescueMissing {
		t.Fatalf("mgmt-vault with no rescue = %d, %q, want %s", code, got.steps(), codeTeardownRescueMissing)
	}

	f.rescued(t)

	m := f.marker(t)
	must(t, os.WriteFile(filepath.Join(m.Dir, tdMgmt+"-state.json"), []byte(`{"current_vm_cid":"vm-2"}`), 0o600))

	code, got = runTD(t, f.tdFake, teardownDeploy.mgmtVault)
	if code == 0 || refusedWith(got) != codeTeardownRescueMissing || !strings.Contains(got.finished(blocStepPreflight).Message, "no longer matches") {
		t.Fatalf("mgmt-vault with a changed rescue = %d, %q", code, got.finished(blocStepPreflight).Message)
	}

	if got := f.terminates(t); len(got) != 0 {
		t.Errorf("terminated %q without a whole rescue", got)
	}
}

func TestTeardownMgmtVaultRefusesWhileTheInceptionVaultIsDown(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	delete(f.targets.vaults, testBlocBloc+vault.InceptionTargetSuffix)

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtVault)
	if code == 0 || refusedWith(got) != codeTeardownInceptionDown {
		t.Fatalf("mgmt-vault = %d, %q, want %s", code, got.steps(), codeTeardownInceptionDown)
	}

	if got := f.terminates(t); len(got) != 0 {
		t.Errorf("terminated %q with the inception vault down", got)
	}
}

// An inception vault that lists nothing holds none of the secrets a rebuild
// reads there, so the management vault stays.
func TestTeardownMgmtVaultRefusesAnEmptyInceptionVault(t *testing.T) {
	t.Parallel()

	name := testBlocBloc + vault.InceptionTargetSuffix

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.targets.vaults[name] = newTestKV(map[string]map[string]any{})

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtVault)
	if code == 0 || refusedWith(got) != codeTeardownInceptionDown {
		t.Fatalf("mgmt-vault = %d, %q, want %s", code, got.steps(), codeTeardownInceptionDown)
	}

	wantRefusalNames(t, got, name, vault.SecretPrefix+"/")

	if got := f.terminates(t); len(got) != 0 {
		t.Errorf("terminated %q with an empty inception vault", got)
	}
}

func TestTeardownMgmtVaultTerminatesAndResetsTheMarker(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	recordStarted(t, filepath.Join(f.state, "vault", tdMgmt), verbVaultMgmtCreate, tdOpenbao)
	f.rescued(t)
	f.vaultGone(t)

	if f.held("vault", tdMgmt, startedFile) {
		t.Error("the vault that is gone still has the record of a create that has not finished")
	}

	if got := f.terminates(t); !slices.Equal(got, []string{tdMgmt + " @openbao"}) {
		t.Errorf("terminates = %q", got)
	}

	if slices.Contains(f.deps(t, "mgmt"), tdOpenbao) {
		t.Error("the mgmt director still lists the vault")
	}

	marker := filepath.Join(f.state, testBlocBloc, vault.MigratedMarkerName)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the vault-migrated marker is still there: %v", err)
	}

	if _, err := os.Stat(marker + tdRetiredSuffix + "20261209T100000Z"); err != nil {
		t.Errorf("the vault-migrated marker was not retired: %v", err)
	}

	for _, repo := range []string{"concourse", mgmtRepo, "openbao"} {
		alias, err := repoAlias(filepath.Join(f.repos, repo))
		if err != nil || alias != testBlocBloc+vault.InceptionTargetSuffix {
			t.Errorf("the %s repository names %q, %v", repo, alias, err)
		}
	}

	if want := []string{"concourse/.genesis/config"}; !slices.Equal(f.commits, want) {
		t.Errorf("commits = %q, want %q", f.commits, want)
	}

	for _, c := range f.boshCalls(t) {
		if !strings.HasSuffix(c, "creds=set") {
			t.Errorf("bosh ran without the rescued director: %q", c)
		}
	}

	if !slices.ContainsFunc(f.boshCalls(t), func(c string) bool { return strings.HasPrefix(c, "deployments --json") }) {
		t.Errorf("the verify did not ask the director through the bosh CLI: %q", f.boshCalls(t))
	}

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtVault)
	if code != 0 || !strings.HasPrefix(got.finished(tdStepResetMarker).Message, "skipped") {
		t.Fatalf("a second mgmt-vault = %d, %q", code, got.finished(tdStepResetMarker).Message)
	}
}

func TestTeardownMgmtVaultDryRunChangesNothing(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.dry = true

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtVault)
	if code != 0 {
		t.Fatalf("a dry mgmt-vault = %d, %q", code, got.steps())
	}

	if got := f.terminates(t); len(got) != 0 {
		t.Errorf("a dry run terminated %q", got)
	}

	if _, err := os.Stat(filepath.Join(f.state, testBlocBloc, vault.MigratedMarkerName)); err != nil {
		t.Errorf("a dry run retired the marker: %v", err)
	}

	if msg := got.finished(tdStepResetMarker).Message; !strings.HasPrefix(msg, "dry run: would retire") {
		t.Errorf("the reset says %q", msg)
	}
}

func TestTeardownSweepsTheMgmtDirectorThroughTheRescue(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.write(t, "orphans-mgmt", lines("disk-m1"))

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code == 0 || refusedWith(got) != codeTeardownOrder {
		t.Fatalf("mgmt-bosh before the sweep = %d, %q, want %s", code, got.steps(), codeTeardownOrder)
	}

	code, got = runTD(t, f.tdFake, teardownDeploy.sweepMgmtDirector)
	if code != 0 {
		t.Fatalf("sweep-mgmt-director = %d, %q, %q", code, got.steps(), got.logs)
	}

	if !slices.Contains(f.boshCalls(t), "-n clean-up --all @"+testBlocBloc+" creds=set") {
		t.Errorf("bosh calls = %q", f.boshCalls(t))
	}

	if got := f.read(t, "orphans-mgmt"); strings.TrimSpace(got) != "" {
		t.Errorf("orphans left %q", got)
	}
}

func TestTeardownMgmtBoshDeletesTheDirector(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.marker(t)
	must(t, os.MkdirAll(mgmtStateDir(f.state, tdMgmt), 0o700))
	must(t, os.WriteFile(filepath.Join(mgmtStateDir(f.state, tdMgmt), "created"), nil, 0o600))

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 {
		t.Fatalf("mgmt-bosh = %d, %q, %q", code, got.steps(), got.logs)
	}

	wd := filepath.Join(f.tdDir(), tdDeleteEnvDir)
	want := "delete-env " + filepath.Join(wd, tdMgmt+".yml") + " --state " + filepath.Join(wd, tdMgmt+"-state.json") +
		" --vars-file " + filepath.Join(wd, tdMgmt+".vars") + " @" + tdDeleteEnvDir + " creds=none"
	if !slices.Contains(f.boshCalls(t), want) {
		t.Errorf("bosh calls = %q, want %q", f.boshCalls(t), want)
	}

	if _, err := os.Stat(filepath.Join(f.tdDir(), tdMgmtDeletedName)); err != nil {
		t.Errorf("the mgmt director is not recorded as deleted: %v", err)
	}

	if _, err := os.Stat(filepath.Join(mgmtStateDir(f.state, tdMgmt), "created")); !os.IsNotExist(err) {
		t.Errorf("the mgmt director's records were not retired: %v", err)
	}

	m := f.marker(t)
	if _, err := os.Stat(filepath.Join(m.Dir, tdMgmt+"-state.json")); err != nil {
		t.Errorf("the rescue lost its state: %v", err)
	}

	code, got = runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 || !strings.Contains(got.finished(blocStepPreflight).Message, "recorded as deleted already") {
		t.Fatalf("a second mgmt-bosh = %d, %q", code, got.finished(blocStepPreflight).Message)
	}

	code, got = runTD(t, f.tdFake, teardownDeploy.plan)
	if code != 0 || !strings.Contains(got.finished(tdStepInventory).Message, "nothing left to do") {
		t.Errorf("the plan after the unwind = %d, %q", code, got.finished(tdStepInventory).Message)
	}
}

func TestTeardownMgmtBoshClearsAStemcellTheIaaSLacks(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.write(t, "delenv-stemcell-fails", "")

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 {
		t.Fatalf("mgmt-bosh = %d, %q, %q", code, got.steps(), got.logs)
	}

	var counts []string

	for _, c := range f.boshCalls(t) {
		if n, ok := strings.CutPrefix(c, "stemcells="); ok {
			counts = append(counts, n)
		}
	}

	if !slices.Equal(counts, []string{"1", "0"}) {
		t.Errorf("delete-env saw stemcells %q, want one and then none", counts)
	}
}

func TestTeardownMgmtBoshRefusesWhileTheStateHoldsTheVM(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.write(t, "delenv-fails", "")

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code == 0 || refusedWith(got) != codeTeardownDeleteEnvFailed {
		t.Fatalf("mgmt-bosh = %d, %q, want %s", code, got.steps(), codeTeardownDeleteEnvFailed)
	}

	if _, err := os.Stat(filepath.Join(f.tdDir(), tdMgmtDeletedName)); !os.IsNotExist(err) {
		t.Errorf("a failed delete-env recorded the director as deleted: %v", err)
	}
}

func TestTeardownMgmtBoshVerifiesThePortsAndResumes(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)

	f.mu.Lock()
	f.answering = append(f.answering, tdDirectorIP)
	f.mu.Unlock()

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code == 0 || refusedWith(got) != codeTeardownVerifyFailed {
		t.Fatalf("mgmt-bosh with the address answering = %d, %q, want %s", code, got.steps(), codeTeardownVerifyFailed)
	}

	f.mu.Lock()
	f.answering = slices.DeleteFunc(f.answering, func(a string) bool { return a == tdDirectorIP })
	f.mu.Unlock()

	code, got = runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 {
		t.Fatalf("a resumed mgmt-bosh = %d, %q, %q", code, got.steps(), got.logs)
	}

	if msg := got.finished(tdStepDeleteEnv).Message; !strings.HasPrefix(msg, "skipped") {
		t.Errorf("the resumed delete-env says %q", msg)
	}
}

func TestTeardownMgmtBoshDryRunChangesNothing(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.dry = true

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 {
		t.Fatalf("a dry mgmt-bosh = %d, %q, %q", code, got.steps(), got.logs)
	}

	for _, c := range f.boshCalls(t) {
		if strings.HasPrefix(c, "delete-env") {
			t.Errorf("a dry run ran %q", c)
		}
	}

	if _, err := os.Stat(filepath.Join(f.tdDir(), tdDeleteEnvDir)); !os.IsNotExist(err) {
		t.Errorf("a dry run made the working directory: %v", err)
	}
}

func TestTheRootFilesystemIsNotPersistent(t *testing.T) {
	t.Parallel()

	off, err := offRootFilesystem("/")
	if err != nil || off {
		t.Fatalf("offRootFilesystem(/) = %v, %v, want false", off, err)
	}
}

// The teardown reads the bloc's vault through the marker, and retires the
// marker at the end, so it refuses one that it cannot read.
func TestTeardownRefusesAMarkerItCannotRead(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	path := filepath.Join(f.state, testBlocBloc, vault.MigratedMarkerName)
	must(t, os.Remove(path))
	must(t, os.Mkdir(path, 0o700))

	code, got := runTD(t, f.tdFake, teardownDeploy.rescueVerb)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultMarkerUnreadable)
}
