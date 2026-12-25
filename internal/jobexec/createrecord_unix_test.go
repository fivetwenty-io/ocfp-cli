//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// recordStarted leaves the record of a create of deployment that has not
// finished in the state directory dir.
func recordStarted(t *testing.T, dir, verb, deployment string) {
	t.Helper()

	must(t, os.MkdirAll(dir, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, startedFile), []byte(`{"verb":"`+verb+`","deployment":"`+deployment+`"}`+"\n"), 0o600))
}

// wantNoWayForward checks that a refusal says that ocfp has no complete way
// forward, points at the document, and gives neither the record's name nor
// its directory, which would invite someone to make the file to get past it.
func wantNoWayForward(t *testing.T, msg, state string) {
	t.Helper()

	wantInOrder(t, msg, state, "no complete way forward yet", "docs/deployment-records.md")
}

// wantInOrder checks that the refusal msg says each of parts, in that order,
// and names no record.
func wantInOrder(t *testing.T, msg, state string, parts ...string) {
	t.Helper()

	rest := msg

	for _, want := range parts {
		_, after, ok := strings.Cut(rest, want)
		if !ok {
			t.Errorf("the refusal %q lacks %q, or says it too early", msg, want)
		}

		rest = after
	}

	if strings.Contains(msg, startedFile) || strings.Contains(msg, state) {
		t.Errorf("the refusal %q names the record", msg)
	}
}

// vaultState is the vault env's state directory.
func (f *vaultFake) vaultState() string {
	return filepath.Join(f.state, "vault", testBlocBloc+"-mgmt")
}

// A listed vault whose nodes can't all be read may hold the bloc's secrets, so
// create neither adds secrets nor deploys unless its own record says that it
// is still building that vault.
func TestVaultCreateRefusesAVaultItCannotRead(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name, vms string
		gone      []string
		want      string
	}{
		{"no node answers", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`, `{"instance":"openbao/1","ips":"192.0.2.11"}`), []string{"192.0.2.10", "192.0.2.11"}, "openbao/0, openbao/1"},
		{"one node answers", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`, `{"instance":"openbao/1","ips":"192.0.2.11"}`), []string{"192.0.2.11"}, "openbao/1"},
		{"a node has no address", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`, `{"instance":"openbao/1","ips":"-"}`), nil, "openbao/1"},
		{"no node is listed", rows(), nil, "lists no node"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := vaultFakeWith(t)
			f.write(t, "deployments.json", rows(`{"name":"`+testVaultDeployment+`"}`))
			f.write(t, "vms.json", c.vms)

			for _, ip := range c.gone {
				delete(f.seals, ip)
			}

			// The second run finds what the first left, and is refused too.
			for range 2 {
				code, got := runVault(t, f)
				wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultStateUnknown)

				msg := got.finished(blocStepPreflight).Message
				wantNoWayForward(t, msg, f.state)

				if !strings.Contains(msg, testVaultDeployment) || !strings.Contains(msg, c.want) {
					t.Errorf("the refusal %q does not name the deployment and %q", msg, c.want)
				}
			}

			for _, call := range f.calls(t) {
				if !strings.HasPrefix(call, "bosh ") {
					t.Errorf("the refused create ran genesis %s", call)
				}
			}
		})
	}
}

// The first build of a new bloc's vault is never refused, whatever the nodes
// say, because the director lists no such deployment.
func TestVaultCreateBuildsAVaultTheDirectorDoesNotList(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "deployments.json", rows(`{"name":"another-mgmt-openbao"}`))
	f.write(t, "vms.json", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`, `{"instance":"openbao/1","ips":"-"}`))
	delete(f.seals, "192.0.2.10")

	_, got := runVault(t, f)
	if !slices.Contains(got.steps(), "step_finished "+blocStepPreflight+" succeeded") {
		t.Errorf("the preflight of a first build ended with %q", got.steps())
	}

	if !slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("genesis calls %q", f.calls(t))
	}
}

func TestVaultCreateGoesOnWithAVaultItIsBuilding(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "deployments.json", rows(`{"name":"`+testVaultDeployment+`"}`))
	f.write(t, "vms.json", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`, `{"instance":"openbao/1","ips":"-"}`))
	delete(f.seals, "192.0.2.10")
	recordStarted(t, f.vaultState(), verbVaultMgmtCreate, testVaultDeployment)

	code, got := runVault(t, f)
	if len(got.warnings()) == 0 || !strings.Contains(got.warnings()[0], "openbao/0 does not report its seal status") {
		t.Errorf("warnings %q", got.warnings())
	}

	if !slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("genesis calls %q", f.calls(t))
	}

	wantRefused(t, code, got, vaultStepInit, blocenv.CodeVaultInitFailed)

	if !exists(f.vaultState(), startedFile) {
		t.Error("the create that has not finished lost its record")
	}
}

// A record that can't be read, or that names another deployment, says nothing
// about this one.
func TestVaultCreateTakesOnlyARecordOfItsOwnDeployment(t *testing.T) {
	t.Parallel()

	for name, leave := range map[string]func(t *testing.T, dir string){
		"another deployment": func(t *testing.T, dir string) {
			t.Helper()
			recordStarted(t, dir, verbVaultMgmtCreate, "zz-other")
		},
		"an empty file": func(t *testing.T, dir string) {
			t.Helper()
			must(t, os.MkdirAll(dir, 0o700))
			must(t, os.WriteFile(filepath.Join(dir, startedFile), nil, 0o600))
		},
		"a directory": func(t *testing.T, dir string) {
			t.Helper()
			must(t, os.MkdirAll(filepath.Join(dir, startedFile), 0o700))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := vaultFakeWith(t)
			f.write(t, "deployments.json", rows(`{"name":"`+testVaultDeployment+`"}`))
			f.write(t, "vms.json", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`))
			delete(f.seals, "192.0.2.10")
			leave(t, f.vaultState())

			code, got := runVault(t, f)
			wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultStateUnknown)
			wantNoWayForward(t, got.finished(blocStepPreflight).Message, f.state)
		})
	}
}

// The record is there from before the deploy until the vault is initialized,
// so a deploy that fails can run again, and a finished vault whose nodes are
// down is never taken for an unfinished one.
func TestVaultCreateRecordsAnUnfinishedVault(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "fail-deploy", "")

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepDeploy, blocenv.CodeVaultDeployFailed)

	data, err := os.ReadFile(filepath.Join(f.vaultState(), startedFile))
	if err != nil || string(data) != `{"verb":"`+verbVaultMgmtCreate+`","deployment":"`+testVaultDeployment+`"}`+"\n" {
		t.Fatalf("the record holds %q, %v", data, err)
	}

	// The failed deploy left nodes that serve no vault.
	must(t, os.Remove(filepath.Join(f.out, "fail-deploy")))
	f.write(t, "deployments.json", f.read(t, "deploy-lists"))
	f.write(t, "vms.json", f.read(t, "deploy-vms"))

	node := f.seals["192.0.2.10"]
	delete(f.seals, "192.0.2.10")

	code, got = runVault(t, f)
	wantRefused(t, code, got, vaultStepInit, blocenv.CodeVaultInitFailed)

	f.seals["192.0.2.10"] = node

	code, got = runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if exists(f.vaultState(), startedFile) {
		t.Error("the initialized vault still has the record of an unfinished one")
	}

	clear(f.seals)

	code, got = runVault(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultStateUnknown)
}

// A deploy can initialize the vault and still fail, and the next run finds it
// initialized.
func TestVaultCreateForgetsAnUnfinishedVaultThatIsInitialized(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "deployments.json", f.read(t, "deploy-lists"))
	f.write(t, "vms.json", f.read(t, "deploy-vms"))
	recordStarted(t, f.vaultState(), verbVaultMgmtCreate, testVaultDeployment)

	for ip := range f.seals {
		f.seals[ip] = sealState{Initialized: true, Sealed: true}
	}

	code, got := runVault(t, f)
	wantRefused(t, code, got, vaultStepInit, blocenv.CodeVaultSharesMissing)

	if exists(f.vaultState(), startedFile) {
		t.Error("the initialized vault still has the record of an unfinished one")
	}
}

// ocfUnknown is the OCF verb against a bloc whose mgmt director lists the OCF
// director's deployment, on a host that holds no record of it.
func ocfUnknown(t *testing.T) *ocfFake {
	t.Helper()

	f := ocfFakeWith(t)
	f.write(t, "parent-deployments.json", rows(`{"name":"zz-other"}`, `{"name":"`+testOCFDeployment+`"}`))
	f.write(t, "parent-stemcells.json", rows(parentStemcell(testOCFCPI)))
	f.write(t, "stemcells.json", rows(testOCFStemcells))

	return f
}

// The refusal does not go by whether the director answers, since one that is
// down for a moment is still the bloc's.
func TestOCFCreateRefusesADirectorItHasNoRecordOf(t *testing.T) {
	t.Parallel()

	for _, answers := range []bool{true, false} {
		t.Run(strconv.FormatBool(answers), func(t *testing.T) {
			t.Parallel()

			f := ocfUnknown(t)
			if answers {
				f.answering = append(f.answering, "192.0.2.64")
			}

			// The second run finds what the first left, and is refused too.
			for range 2 {
				code, got := runOCF(t, f)
				wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFStateMissing)

				msg := got.finished(blocStepPreflight).Message
				wantInOrder(t, msg, f.state, "ocfp vault migrate --record-only --bloc "+testBlocBloc, verbOCFUpdate, "docs/deployment-records.md")

				if !strings.Contains(msg, testOCFDeployment) {
					t.Errorf("the refusal %q does not name the deployment", msg)
				}
			}

			if calls := f.calls(t); !slices.Equal(calls, []string{"bosh --parent deployments --json", "bosh --parent deployments --json"}) {
				t.Errorf("genesis calls %q", calls)
			}
		})
	}
}

func TestOCFCreateRefusesWhenTheMgmtDirectorCannotList(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "fail-bosh", "FATAL: no such env")

	code, got := runOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, mgmtenv.CodeEnvLoadFailed)
}

// A create that failed partway has the record of its own deployment, so it
// runs again, and the record goes once the gate passes.
func TestOCFCreateRunsAgainAfterAFailedDeploy(t *testing.T) {
	t.Parallel()

	f := ocfUnknown(t)
	f.write(t, "parent-deployments.json", rows())
	f.write(t, "fail-deploy", "")

	code, got := runOCF(t, f)
	wantRefused(t, code, got, blocStepDeploy, blocenv.CodeOCFDeployFailed)

	data, err := os.ReadFile(filepath.Join(f.ocfState(), startedFile))
	if err != nil || string(data) != `{"verb":"`+verbOCFCreate+`","deployment":"`+testOCFDeployment+`"}`+"\n" {
		t.Fatalf("the record holds %q, %v", data, err)
	}

	must(t, os.Remove(filepath.Join(f.out, "fail-deploy")))
	f.write(t, "parent-deployments.json", rows(`{"name":"`+testOCFDeployment+`"}`))

	code, got = runOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if !exists(f.ocfState(), "gate-passed") || exists(f.ocfState(), startedFile) {
		t.Error("the create that finished still has the record of an unfinished one")
	}
}

// Without a record of the director and without the vault-migrated marker, the
// host can't tell which vault holds the bloc's secrets, so update leaves the
// director alone. Any one of the records lets it go on.
func TestOCFUpdateRefusesADirectorItHasNoRecordOf(t *testing.T) {
	t.Parallel()

	f := ocfUnknown(t)

	for range 2 {
		code, got := updateOCF(t, f)
		wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFStateMissing)

		msg := got.finished(blocStepPreflight).Message
		wantInOrder(t, msg, f.state, "ocfp vault migrate --record-only --bloc "+testBlocBloc, verbOCFUpdate, "docs/deployment-records.md")

		if !strings.Contains(msg, testOCFDeployment) || !strings.Contains(msg, vault.MigratedMarkerName) {
			t.Errorf("the refusal %q does not name the deployment and the marker", msg)
		}
	}

	if exists(f.ocfState(), updatePendingFile) {
		t.Error("the refused update left an update record, which the next run would go by")
	}

	for _, call := range f.calls(t) {
		if call != "bosh --parent deployments --json" {
			t.Errorf("the refused update ran genesis %s", call)
		}
	}
}

func TestOCFUpdateGoesOnWithAnyRecord(t *testing.T) {
	t.Parallel()

	for name, leave := range map[string]func(t *testing.T, f *ocfFake){
		"the vault migrated": func(t *testing.T, f *ocfFake) {
			t.Helper()

			f.o.migrated = func(string) (bool, error) { return true, nil }
		},
		"an unfinished create": func(t *testing.T, f *ocfFake) {
			t.Helper()
			recordStarted(t, f.ocfState(), verbOCFCreate, testOCFDeployment)
		},
		"an unfinished update": func(t *testing.T, f *ocfFake) {
			t.Helper()
			must(t, os.MkdirAll(f.ocfState(), 0o700))
			must(t, os.WriteFile(filepath.Join(f.ocfState(), updatePendingFile), nil, 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ocfUnknown(t)
			leave(t, f)

			code, got := updateOCF(t, f)
			if code != 0 {
				t.Fatalf("exit code %d: %q", code, got.logs)
			}

			if !exists(f.ocfState(), "gate-passed") || exists(f.ocfState(), startedFile) || exists(f.ocfState(), updatePendingFile) {
				t.Error("the update that finished did not leave only the gate marker")
			}
		})
	}
}

func TestOCFUpdateRefusesAMarkerItCannotRead(t *testing.T) {
	t.Parallel()

	f := ocfUnknown(t)
	f.o.migrated = func(string) (bool, error) { return false, errTestMarker }

	code, got := updateOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultMarkerUnreadable)
}

func TestOCFVerbsReadTheHostsMarker(t *testing.T) {
	t.Parallel()

	if hostOCFCreate().migrated == nil {
		t.Error("the host's OCF verbs have no reader of the vault-migrated marker")
	}
}

// cfState is the CF env's state directory.
func (f *cfFake) cfState() string { return filepath.Dir(f.gateMarker()) }
