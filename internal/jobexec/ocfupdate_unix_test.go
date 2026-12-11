//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// testOCFDeployment is the OCF director's deployment on the mgmt director.
const testOCFDeployment = testBlocBloc + "-ocf-bosh"

// trustVault is the bloc vault with the CF blobstore in the external mode
// and its CA, so the OCF env file trusts that CA.
type trustVault struct{ testBlocVault }

func (v trustVault) GetAll(p string) (map[string]any, error) {
	if p == "secret/config/"+testBlocBloc+"/ocf/cf/blobstores/main" {
		return map[string]any{"mode": blocenv.CFBlobstoreExternal, "ca_cert": "PEM-OF-THE-BLOC-CA"}, nil
	}

	return v.testBlocVault.GetAll(p)
}

// ocfBuiltFake is the OCF verb against a bloc whose OCF director create
// built and checked: the mgmt director lists its deployment and has the
// stemcell for its CPI, and the director answers and has its stemcell.
func ocfBuiltFake(t *testing.T) *ocfFake {
	t.Helper()

	f := ocfFakeWith(t)
	f.answering = append(f.answering, "192.0.2.64")
	f.write(t, "parent-deployments.json", rows(`{"name":"`+testOCFDeployment+`"}`))
	f.write(t, "parent-stemcells.json", rows(parentStemcell(testOCFCPI)))
	f.write(t, "stemcells.json", rows(testOCFStemcells))

	must(t, os.MkdirAll(f.ocfState(), 0o700))
	must(t, os.WriteFile(filepath.Join(f.ocfState(), "gate-passed"), nil, 0o600))

	return f
}

// ocfState is the OCF env's state directory.
func (f *ocfFake) ocfState() string {
	return filepath.Join(f.state, "ocf", testBlocBloc+"-ocf")
}

func updateOCF(t *testing.T, f *ocfFake) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.o.update(t.Context(), j)
	if err != nil {
		t.Fatalf("update = %d, %v", code, err)
	}

	return code, mgmtRecordsOf(t, buf)
}

func TestOCFUpdateIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbOCFUpdate]
	if !ok || verbOCFUpdate != "bosh.ocf.update" || v.cancelBudget != ocfCreateBudget {
		t.Fatalf("verb %q registered %v with budget %v", verbOCFUpdate, ok, v.cancelBudget)
	}
}

// An update renders the env file again, so a change to what the bloc
// knows, such as the CA of an external CF blobstore, reaches the director
// through a plain genesis deploy that recreates nothing.
func TestOCFUpdateRedeploysTheBuiltDirector(t *testing.T) {
	t.Parallel()

	f := ocfBuiltFake(t)
	inputs := f.o.inputs
	f.o.inputs = func(bloc string) (blocenv.Inputs, error) {
		in, err := inputs(bloc)
		in.Vault = trustVault{}

		return in, err
	}

	code, got := updateOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if steps := got.steps(); !slices.Equal(steps, []string{
		"step_started render", "step_finished render succeeded",
		"step_started preflight", "step_finished preflight succeeded",
		"step_started secrets", "step_finished secrets succeeded",
		"step_started mgmt-stemcell", "step_finished mgmt-stemcell succeeded",
		"step_started deploy", "step_finished deploy succeeded",
		"step_started stemcell", "step_finished stemcell succeeded",
		"step_started gate", "step_finished gate succeeded",
	}) {
		t.Errorf("steps %q", steps)
	}

	if calls := f.calls(t); !slices.Equal(calls, []string{
		"bosh --parent deployments --json",
		"add-secrets",
		"bosh --parent stemcells --json",
		"deploy --yes --redact",
		"bosh --self stemcells --json",
		"bosh --self env --json", "bosh --self stemcells --json", "info",
	}) {
		t.Errorf("genesis calls %q", calls)
	}

	body, err := os.ReadFile(filepath.Join(f.repos, "bosh", testBlocBloc+"-ocf.yml"))
	must(t, err)

	if !strings.Contains(string(body), `/cf/blobstores/main:ca_cert`) {
		t.Errorf("the env file does not trust the CF blobstore's CA:\n%s", body)
	}

	if _, err := os.Stat(filepath.Join(f.ocfState(), "gate-passed")); err != nil {
		t.Errorf("no gate marker after the update: %v", err)
	}

	if exists(f.ocfState(), updatePendingFile) {
		t.Error("the update record outlived the gate")
	}
}

func TestOCFUpdateRefusesADirectorThatWasNeverBuilt(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)

	code, got := updateOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFDirectorMissing)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, testOCFDeployment) || !strings.Contains(msg, verbOCFCreate) {
		t.Errorf("the refusal %q does not name the deployment and the verb that builds it", msg)
	}

	if calls := f.calls(t); !slices.Equal(calls, []string{"bosh --parent deployments --json"}) {
		t.Errorf("genesis calls %q", calls)
	}
}

func TestOCFUpdateRefusesWhenTheMgmtDirectorCannotList(t *testing.T) {
	t.Parallel()

	f := ocfBuiltFake(t)
	f.write(t, "fail-bosh", "FATAL: no such env")

	code, got := updateOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, mgmtenv.CodeEnvLoadFailed)

	if _, err := os.Stat(filepath.Join(f.ocfState(), "gate-passed")); err != nil {
		t.Errorf("the refused update removed the gate marker: %v", err)
	}
}

func TestOCFUpdateRefusesWhileAnotherRunHoldsTheLock(t *testing.T) {
	t.Parallel()

	f := ocfBuiltFake(t)

	held, err := os.OpenFile(filepath.Join(f.ocfState(), "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own file
	must(t, err)

	defer func() { _ = held.Close() }()

	must(t, lockOut(held))

	code, got := updateOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFEnvBusy)

	if exists(f.out, "calls") {
		t.Errorf("genesis ran while another run held the lock: %q", f.calls(t))
	}
}

func TestOCFUpdateRefusesWhileGenesisActsOnTheEnv(t *testing.T) {
	t.Parallel()

	f := ocfBuiltFake(t)
	f.procs = []mgmtProc{{pid: 4242, args: []string{"/usr/local/bin/genesis", testBlocBloc + "-ocf", "deploy"}}}

	code, got := updateOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFEnvBusy)
}

func TestOCFUpdateRefusesWhileTheMgmtDirectorIsDown(t *testing.T) {
	t.Parallel()

	f := ocfBuiltFake(t)
	f.answering = nil

	code, got := updateOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFMgmtDown)
}

// A failed deploy leaves the director partway through the update, so it
// keeps no gate marker, create refuses it, and the update that runs again
// finishes it.
func TestOCFUpdateRerunFinishesAFailedUpdate(t *testing.T) {
	t.Parallel()

	f := ocfBuiltFake(t)
	f.write(t, "fail-deploy", "")

	code, got := updateOCF(t, f)
	wantRefused(t, code, got, blocStepDeploy, blocenv.CodeOCFDeployFailed)

	if exists(f.ocfState(), "gate-passed") {
		t.Error("a failed update kept the gate marker")
	}

	if !exists(f.ocfState(), updatePendingFile) {
		t.Error("a failed update left no update record")
	}

	code, got = runOCF(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeOCFDirectorExists)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, verbOCFUpdate) {
		t.Errorf("create's refusal %q does not point at %s", msg, verbOCFUpdate)
	}

	must(t, os.Remove(filepath.Join(f.out, "fail-deploy")))

	code, got = updateOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if !exists(f.ocfState(), "gate-passed") || exists(f.ocfState(), updatePendingFile) {
		t.Error("the rerun did not finish the update")
	}
}
