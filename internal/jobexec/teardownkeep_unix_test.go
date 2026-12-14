//go:build unix

package jobexec

import (
	"context"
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
		if strings.Contains(c, "delete-config") || strings.Contains(c, "update-config") {
			t.Errorf("the sweep changed a config: %q", c)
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

// A deployment the bloc keeps on the mgmt director, such as a hosted
// control plane with its own seed cloud config, is no stray: the plan
// never offers to delete it, and it blocks no verb until the mgmt vault.
func TestTeardownKeptDeploymentIsNoStrayAndBlocksNothing(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.keeping(tdKeptMgmt)
	f.addDeps(t, "mgmt", tdKeptMgmt)

	logs := f.planLogs(t)
	for _, bad := range []string{verbTeardownStray + ": would delete " + tdKeptMgmt, "lists " + tdKeptMgmt + ", which no unwind verb removes"} {
		if strings.Contains(logs, bad) {
			t.Errorf("the plan says %q:\n%s", bad, logs)
		}
	}

	if want := "keep: the mgmt director lists " + tdKeptMgmt + ", which the bloc keeps in teardown.keep, so the teardown never deletes it"; !strings.Contains(logs, want) {
		t.Errorf("the plan lacks %q:\n%s", want, logs)
	}

	f.unwound(t, verbTeardownMgmtServices)

	for _, run := range []func(teardownDeploy, context.Context, Job) (int, error){
		teardownDeploy.mgmtServices, teardownDeploy.sweepDirectors, teardownDeploy.ocfBoshVerb,
	} {
		code, got := runTD(t, f, run)
		if code != 0 {
			t.Fatalf("a verb with a kept deployment = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
		}
	}

	if !slices.Contains(f.deps(t, "mgmt"), tdKeptMgmt) {
		t.Error("the unwind deleted the kept deployment")
	}

	if got := f.strayDeletes(t); len(got) != 0 {
		t.Errorf("deletes = %q", got)
	}

	g := tdMgmtFakeWith(t, verbTeardownRescue)
	g.keeping(tdKeptMgmt)
	g.addDeps(t, "mgmt", tdKeptMgmt)
	g.rescued(t)

	code, got := runTD(t, g.tdFake, teardownDeploy.mgmtVault)
	if code == 0 || refusedWith(got) != codeTeardownKeptDeployment {
		t.Fatalf("mgmt-vault = %d, %q, want %s", code, got.steps(), codeTeardownKeptDeployment)
	}
}

func TestTeardownStrayRefusesAKeptDeployment(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.keeping(tdMgmt + "-host*")
	f.unwound(t, verbTeardownSweepDirectors)
	f.addDeps(t, "mgmt", tdKeptMgmt)
	f.strayed(tdKeptMgmt, tdStrayMgmt)

	code, got := runTD(t, f, teardownDeploy.strayVerb)
	if code == 0 || refusedWith(got) != codeTeardownStrayKept {
		t.Fatalf("stray of a kept deployment = %d, %q, want %s", code, got.steps(), codeTeardownStrayKept)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, tdKeptMgmt) || !strings.Contains(msg, "teardown.keep") {
		t.Errorf("the refusal says %q", msg)
	}

	if got := f.strayDeletes(t); len(got) != 0 {
		t.Errorf("deletes = %q", got)
	}

	if !slices.Contains(f.deps(t, "mgmt"), tdKeptMgmt) {
		t.Error("the stray verb deleted the kept deployment")
	}
}

func TestTeardownBlacksmithLeavesAKeptDeployment(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.keeping(tdKeptOCF)
	f.unwound(t, verbTeardownBlacksmith)
	f.addDeps(t, "ocf", tdKeptOCF)

	if logs := f.planLogs(t); strings.Contains(logs, verbTeardownStray+": would delete "+tdKeptOCF) {
		t.Errorf("the plan offers to delete the kept deployment:\n%s", logs)
	}

	code, got := runTD(t, f, teardownDeploy.blacksmith)
	if code != 0 {
		t.Fatalf("blacksmith with a kept deployment = %d, %q, %q", code, got.steps(), got.logs)
	}

	if !slices.Contains(f.deps(t, "ocf"), tdKeptOCF) {
		t.Error("the blacksmith verb deleted the kept deployment")
	}

	code, got = runTD(t, f, teardownDeploy.cfVerb)
	if code != 0 {
		t.Fatalf("cf with a kept deployment on the OCF director = %d, %q", code, got.finished(blocStepPreflight).Message)
	}

	code, got = runTD(t, f, teardownDeploy.mgmtServices)
	if code != 0 {
		t.Fatalf("mgmt-services with a kept deployment on the OCF director = %d, %q", code, got.finished(blocStepPreflight).Message)
	}
}

// genesis follows a terminate with bosh clean-up --all, which deletes
// every release, stemcell, and orphaned disk that no deployment uses at
// that moment, among them the earlier releases a kept deployment rolls
// back to. A terminate on a director that holds what the bloc keeps skips
// that cleanup, and one on any other director keeps it.
func TestTeardownTerminateKeepsResourcesWhereTheBlocKeepsADeployment(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.keeping(tdKeptMgmt)
	f.unwound(t, verbTeardownMgmtServices)
	f.addDeps(t, "mgmt", tdKeptMgmt)

	if logs := f.planLogs(t); !strings.Contains(logs, "from the concourse repository, without genesis's clean-up of unused releases") {
		t.Errorf("the plan does not say the terminate keeps the director's resources:\n%s", logs)
	}

	code, got := runTD(t, f, teardownDeploy.mgmtServices)
	if code != 0 {
		t.Fatalf("mgmt-services = %d, %q", code, got.finished(blocStepPreflight).Message)
	}

	terms := f.terminates(t)
	if len(terms) != len(tdMgmtServiceKits) {
		t.Fatalf("terminates = %q", terms)
	}

	for _, c := range terms {
		if !strings.HasPrefix(c, tdMgmt+" --no-resources @") {
			t.Errorf("a terminate beside a kept deployment cleans up the director: %q", c)
		}
	}

	g := tdFakeWith(t)
	g.keeping(tdKeptMgmt)
	g.unwound(t, verbTeardownCF)
	g.addDeps(t, "mgmt", tdKeptMgmt)

	code, got = runTD(t, g, teardownDeploy.cfVerb)
	if code != 0 {
		t.Fatalf("cf = %d, %q", code, got.finished(blocStepPreflight).Message)
	}

	if terms := g.terminates(t); !slices.Equal(terms, []string{tdOCF + " @cf"}) {
		t.Errorf("a terminate on a director with nothing kept = %q, want genesis's cleanup", terms)
	}
}
