//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"slices"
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

// cleanUps are the clean-up calls genesis and the bosh CLI got.
func (f *tdFake) cleanUps(t *testing.T) []string {
	t.Helper()

	var out []string

	// The bosh CLI's calls, when the fake has one.
	b, _ := os.ReadFile(filepath.Join(f.out, "bosh-calls")) //nolint:gosec // the test's own file

	for _, c := range append(f.calls(t), strings.Split(string(b), "\n")...) {
		if strings.Contains(c, "clean-up") {
			out = append(out, c)
		}
	}

	return out
}

func TestTeardownSweepKeepsTheDisksOfAKeptDeployment(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.keeping(tdKeptMgmt)
	f.unwound(t, verbTeardownSweepDirectors)
	f.write(t, "orphans-ocf", lines("disk-o1"))
	f.write(t, "orphans-mgmt", lines("disk-k1 "+tdKeptMgmt, "disk-m1 "+tdMgmt+"-shield"))

	if logs := f.planLogs(t); !strings.Contains(logs, verbTeardownSweepDirectors+": keeps the orphaned disk on the mgmt director disk-k1, which belongs to "+tdKeptMgmt) {
		t.Errorf("the plan does not say the sweep keeps the disk:\n%s", logs)
	}

	code, got := runTD(t, f, teardownDeploy.sweepDirectors)
	if code != 0 {
		t.Fatalf("sweep = %d, %q, %q", code, got.steps(), got.logs)
	}

	if got := f.read(t, "orphans-mgmt"); strings.TrimSpace(got) != "disk-k1 "+tdKeptMgmt {
		t.Errorf("the mgmt director's orphans are %q, want only the kept deployment's disk", got)
	}

	if got := f.read(t, "orphans-ocf"); got != "" {
		t.Errorf("the OCF director's orphans are %q", got)
	}

	if got := f.cleanUps(t); len(got) != 1 || !strings.HasPrefix(got[0], tdOCF+" bosh --self") {
		t.Errorf("clean-up calls = %q, want one on the OCF director alone", got)
	}

	if !slices.Contains(f.calls(t), tdMgmt+" bosh -n delete-disk disk-m1 @bosh") {
		t.Errorf("calls = %q, want delete-disk of disk-m1", f.calls(t))
	}

	for _, c := range f.calls(t) {
		if strings.Contains(c, "config") {
			t.Errorf("the sweep touched a config: %q", c)
		}
	}

	// A kept disk alone leaves the sweep with nothing to do.
	logs := f.planLogs(t)
	for _, want := range []string{verbTeardownSweepDirectors + ": nothing left to do", verbTeardownSweepDirectors + ": keeps the orphaned disk on the mgmt director disk-k1"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the plan after the sweep lacks %q:\n%s", want, logs)
		}
	}
}

func TestTeardownKeptDisksBlockOnlyTheirOwnDirector(t *testing.T) {
	t.Parallel()

	// A kept disk on the mgmt director does not stop ocf-bosh, whose own
	// sweep deletes the disk it orphans and leaves the kept one.
	f := tdFakeWith(t)
	f.keeping(tdKeptMgmt)
	f.unwound(t, verbTeardownOCFBosh)
	f.write(t, "orphans-mgmt", lines("disk-k1 "+tdKeptMgmt))
	f.write(t, "orphans-after-"+tdOCFBosh, lines("disk-director"))

	code, got := runTD(t, f, teardownDeploy.ocfBoshVerb)
	if code != 0 {
		t.Fatalf("ocf-bosh with a kept disk on the mgmt director = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
	}

	if got := f.read(t, "orphans-mgmt"); strings.TrimSpace(got) != "disk-k1 "+tdKeptMgmt {
		t.Errorf("the mgmt director's orphans are %q, want only the kept deployment's disk", got)
	}

	// The mgmt director's own removal refuses while it holds the disk.
	g := tdMgmtFakeWith(t, verbTeardownRescue)
	g.keeping(tdKeptMgmt)
	g.rescued(t)
	g.vaultGone(t)
	g.write(t, "orphans-mgmt", lines("disk-k1 "+tdKeptMgmt, "disk-m1"))

	code, got = runTD(t, g.tdFake, teardownDeploy.sweepMgmtDirector)
	if code != 0 {
		t.Fatalf("sweep-mgmt-director = %d, %q, %q", code, got.steps(), got.logs)
	}

	if got := g.read(t, "orphans-mgmt"); strings.TrimSpace(got) != "disk-k1 "+tdKeptMgmt {
		t.Errorf("the mgmt director's orphans are %q, want only the kept deployment's disk", got)
	}

	if got := g.cleanUps(t); len(got) != 0 {
		t.Errorf("clean-up calls = %q, want none while a kept disk remains", got)
	}

	code, got = runTD(t, g.tdFake, teardownDeploy.mgmtBosh)
	if code == 0 || refusedWith(got) != codeTeardownKeptDeployment {
		t.Fatalf("mgmt-bosh with a kept disk = %d, %q, want %s", code, got.steps(), codeTeardownKeptDeployment)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "disk-k1") {
		t.Errorf("the refusal says %q", msg)
	}
}
