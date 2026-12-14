//go:build unix

package jobexec

import (
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// The deployments the test bloc keeps, one on each director.
const (
	tdKeptMgmt = tdMgmt + "-hosted"
	tdKeptOCF  = tdOCF + "-held"
)

// keeping makes the bloc's config keep each of patterns.
func (f *tdFake) keeping(patterns ...string) {
	f.keep = &config.TeardownConfig{Keep: patterns}
}

// addDeps adds deps to what director at lists.
func (f *tdFake) addDeps(t *testing.T, at string, deps ...string) {
	t.Helper()

	f.write(t, "deps-"+at, lines(append(f.deps(t, at), deps...)...))
}

func TestTeardownMgmtVaultRefusesWhileAKeptDeploymentRemains(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.keeping(tdMgmt + "-host*")
	f.rescued(t)
	f.addDeps(t, "mgmt", tdKeptMgmt)

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtVault)
	if code == 0 || refusedWith(got) != codeTeardownKeptDeployment {
		t.Fatalf("mgmt-vault with a kept deployment = %d, %q, want %s", code, got.steps(), codeTeardownKeptDeployment)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "the mgmt director lists "+tdKeptMgmt) || !strings.Contains(msg, "teardown.keep") {
		t.Errorf("the refusal says %q", msg)
	}

	if got := f.terminates(t); len(got) != 0 {
		t.Errorf("terminated %q while a kept deployment remains", got)
	}

	if logs := f.planLogs(t); !strings.Contains(logs, verbTeardownMgmtVault+": refuses while the mgmt director lists "+tdKeptMgmt+", which the bloc keeps") {
		t.Errorf("the plan does not say that mgmt-vault refuses:\n%s", logs)
	}
}

func TestTeardownMgmtBoshRefusesWhileAKeptDeploymentRemains(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.keeping(tdKeptMgmt)
	f.rescued(t)
	f.vaultGone(t)
	f.addDeps(t, "mgmt", tdKeptMgmt)

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code == 0 || refusedWith(got) != codeTeardownKeptDeployment {
		t.Fatalf("mgmt-bosh with a kept deployment = %d, %q, want %s", code, got.steps(), codeTeardownKeptDeployment)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, tdKeptMgmt) {
		t.Errorf("the refusal says %q", msg)
	}

	for _, c := range f.boshCalls(t) {
		if strings.HasPrefix(c, "delete-env") {
			t.Errorf("bosh deleted the director while a kept deployment remains: %q", c)
		}
	}

	f.write(t, "deps-mgmt", "")

	code, got = runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 {
		t.Fatalf("mgmt-bosh once the kept deployment moved = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
	}
}

func TestTeardownOCFBoshRefusesWhileAKeptDeploymentRemainsOnIt(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.keeping(tdKeptOCF)
	f.unwound(t, verbTeardownOCFBosh)
	f.addDeps(t, "ocf", tdKeptOCF)

	code, got := runTD(t, f, teardownDeploy.ocfBoshVerb)
	if code == 0 || refusedWith(got) != codeTeardownKeptDeployment {
		t.Fatalf("ocf-bosh with a kept deployment = %d, %q, want %s", code, got.steps(), codeTeardownKeptDeployment)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "the OCF director lists "+tdKeptOCF) {
		t.Errorf("the refusal says %q", msg)
	}

	if got := f.terminates(t); len(got) != 0 {
		t.Errorf("terminated %q while a kept deployment remains", got)
	}
}

func TestTeardownKeepsNoDeploymentAnUnwindVerbOwns(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.keeping(tdOpenbao, tdMgmt, tdMgmt+"-bosh", tdOCFBosh)
	f.rescued(t)
	f.vaultGone(t)

	if got := f.terminates(t); len(got) != 1 || got[0] != tdMgmt+" @openbao" {
		t.Errorf("terminates = %q, want the vault, which a keep entry cannot spare", got)
	}
}
