//go:build unix

package jobexec

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// tdFakeRefused is how both fakes refuse the list of a director's orphaned
// disks: with what orphans-refused-<director> holds, from the read on that
// orphans-refused-from-<director> counts to, or from the first.
const tdFakeRefused = `refused() {
	[ -f "$out/orphans-refused-$1" ] || return 0
	echo x >> "$out/orphans-read-$1"
	from=1
	[ -f "$out/orphans-refused-from-$1" ] && from=$(cat "$out/orphans-refused-from-$1")
	[ "$(grep -c x "$out/orphans-read-$1")" -ge "$from" ] || return 0
	cat "$out/orphans-refused-$1"
	exit 1
}`

// orphansHidden is what bosh prints when the login is no admin on the
// director, so that it may not list the orphaned disks.
const orphansHidden = `{"Lines":["Finding orphaned disks:\n Director responded with non-successful status code '401' response '{\"code\":600000,\"description\":\"Not authorized: made-up-login lacks bosh.admin\"}\\n'"]}`

// tdUnwindVerb is a verb of the teardown, with how to leave a bloc whose
// turn it is and a director that it has to read.
type tdUnwindVerb struct {
	verb, at string
	bloc     func(t *testing.T) *tdFake
	run      func(teardownDeploy, context.Context, Job) (int, error)
}

func tdUnwindVerbs() []tdUnwindVerb {
	at := func(verb string) func(*testing.T) *tdFake {
		return func(t *testing.T) *tdFake {
			t.Helper()

			f := tdFakeWith(t)
			f.unwound(t, verb)

			return f
		}
	}

	rescued := func(vaultGone bool) func(*testing.T) *tdFake {
		return func(t *testing.T) *tdFake {
			t.Helper()

			f := tdMgmtFakeWith(t, verbTeardownRescue)
			f.rescued(t)

			if vaultGone {
				f.vaultGone(t)
			}

			return f.tdFake
		}
	}

	stray := func(t *testing.T) *tdFake {
		t.Helper()

		f := tdFakeWith(t)
		f.write(t, "deps-mgmt", lines(append(f.deps(t, "mgmt"), "hand-made")...))
		f.strayed("hand-made", tdStrayMgmt)

		return f
	}

	return []tdUnwindVerb{
		{verbTeardownStratos, "ocf", at(verbTeardownStratos), teardownDeploy.stratos},
		{verbTeardownOCFAddons, "ocf", at(verbTeardownOCFAddons), teardownDeploy.ocfAddons},
		{verbTeardownBlacksmith, "ocf", at(verbTeardownBlacksmith), teardownDeploy.blacksmith},
		{verbTeardownCF, "ocf", at(verbTeardownCF), teardownDeploy.cfVerb},
		{verbTeardownMgmtServices, "mgmt", at(verbTeardownMgmtServices), teardownDeploy.mgmtServices},
		{verbTeardownSweepDirectors, "ocf", at(verbTeardownSweepDirectors), teardownDeploy.sweepDirectors},
		{verbTeardownOCFBosh, "ocf", at(verbTeardownOCFBosh), teardownDeploy.ocfBoshVerb},
		{verbTeardownRescue, "mgmt", func(t *testing.T) *tdFake { t.Helper(); return tdMgmtFakeWith(t, verbTeardownRescue).tdFake }, teardownDeploy.rescueVerb},
		{verbTeardownMgmtVault, "mgmt", rescued(false), teardownDeploy.mgmtVault},
		{verbTeardownSweepMgmtDirector, "mgmt", rescued(true), teardownDeploy.sweepMgmtDirector},
		{verbTeardownMgmtBosh, "mgmt", rescued(true), teardownDeploy.mgmtBosh},
		{verbTeardownStray, "mgmt", stray, teardownDeploy.strayVerb},
	}
}

// holdings are the contents of every file that a teardown may change: what
// the directors and CF hold in the fakes, ocfp's state, the repositories,
// and the operator's home.
func (f *tdFake) holdings(t *testing.T) map[string]string {
	t.Helper()

	out := map[string]string{}

	read := func(p string) {
		b, err := os.ReadFile(p)
		must(t, err)

		out[p] = string(b)
	}

	for _, pattern := range []string{"deps-*", "configs-*", "orphans-mgmt", "orphans-ocf", "cf-*"} {
		found, err := filepath.Glob(filepath.Join(f.out, pattern))
		must(t, err)

		for _, p := range found {
			read(p)
		}
	}

	dirs := []string{f.state, f.repos}

	if f.t.home != nil {
		home, err := f.t.home()
		must(t, err)

		dirs = append(dirs, home)
	}

	for _, dir := range dirs {
		must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() && d.Name() != "lock" {
				read(p)
			}

			return err
		}))
	}

	return out
}

// unchanged fails the test unless f holds what before says.
func (f *tdFake) unchanged(t *testing.T, before map[string]string) {
	t.Helper()

	after := f.holdings(t)
	if maps.Equal(before, after) {
		return
	}

	for _, p := range slices.Sorted(maps.Keys(before)) {
		if now, ok := after[p]; !ok || now != before[p] {
			t.Errorf("the run changed or removed %s", p)
		}
	}

	for _, p := range slices.Sorted(maps.Keys(after)) {
		if _, ok := before[p]; !ok {
			t.Errorf("the run wrote %s", p)
		}
	}
}

// checkLoginRefused fails the test unless the message of a refusal says that
// the login may not see everything, and gives none of the raw answer away.
func checkLoginRefused(t *testing.T, msg string) {
	t.Helper()

	for _, want := range []string{"may not see everything", "can't tell what is left", "bosh.admin"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal %q lacks %q", msg, want)
		}
	}

	for _, bad := range []string{"does not answer", "made-up-login", "600000"} {
		if strings.Contains(msg, bad) {
			t.Errorf("the refusal %q holds %q", msg, bad)
		}
	}
}

// A director's list leaves out what the login may not read. Only a login
// that may list the orphaned disks sees every deployment, so without that
// read no verb takes anything for gone, and none changes a thing.
func TestTeardownRefusesALoginThatMayNotSeeEverything(t *testing.T) {
	t.Parallel()

	for _, v := range tdUnwindVerbs() {
		for _, dry := range []bool{false, true} {
			name := v.verb
			if dry {
				name += "/dry"
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				f := v.bloc(t)
				f.write(t, "orphans-refused-"+v.at, orphansHidden)
				f.dry = dry
				before := f.holdings(t)

				code, got := runTD(t, f, v.run)
				if code == 0 || refusedWith(got) != codeTeardownPreflightFailed {
					t.Fatalf("%s = %d, %q, want %s", v.verb, code, got.steps(), codeTeardownPreflightFailed)
				}

				checkLoginRefused(t, got.finished(blocStepPreflight).Message)
				f.unchanged(t, before)

				if strings.Contains(strings.Join(got.logs, "\n"), "made-up-login") {
					t.Error("the job's log holds the director's answer")
				}
			})
		}
	}
}

// A list of the orphaned disks that fails for another reason proves as
// little.
func TestTeardownRefusesWithoutTheOrphanedDisks(t *testing.T) {
	t.Parallel()

	for _, v := range tdUnwindVerbs() {
		t.Run(v.verb, func(t *testing.T) {
			t.Parallel()

			f := v.bloc(t)
			f.write(t, "orphans-refused-"+v.at, askedDown)
			before := f.holdings(t)

			code, got := runTD(t, f, v.run)
			if code == 0 || refusedWith(got) != codeTeardownDirectorDown {
				t.Fatalf("%s = %d, %q, want %s", v.verb, code, got.steps(), codeTeardownDirectorDown)
			}

			f.unchanged(t, before)
		})
	}
}

// The mgmt director's word on the OCF director decides everything on it, so
// a login that the mgmt director hides it from gets no further, and the OCF
// director's deployments do not read as gone.
func TestTeardownRefusesAHiddenOCFDirector(t *testing.T) {
	t.Parallel()

	for _, v := range tdUnwindVerbs()[:4] {
		t.Run(v.verb, func(t *testing.T) {
			t.Parallel()

			f := v.bloc(t)
			f.write(t, "deps-mgmt", lines(slices.DeleteFunc(f.deps(t, "mgmt"), func(d string) bool { return d == tdOCFBosh })...))
			f.write(t, "orphans-refused-mgmt", orphansHidden)
			before := f.holdings(t)

			code, got := runTD(t, f, v.run)
			if code == 0 || refusedWith(got) != codeTeardownPreflightFailed {
				t.Fatalf("%s = %d, %q, want %s", v.verb, code, got.steps(), codeTeardownPreflightFailed)
			}

			checkLoginRefused(t, got.finished(blocStepPreflight).Message)
			f.unchanged(t, before)
		})
	}
}

// The verify asks the directors again, and it proves the list again before
// it removes a marker or a record.
func TestTeardownVerifyKeepsTheRecordsWithoutAWholeList(t *testing.T) {
	t.Parallel()

	for verb, marks := range map[string][][2]string{
		verbTeardownStratos:      {{tdStratosState, "gate-passed"}},
		verbTeardownOCFAddons:    {{servicesState, "scheduler.passed"}, {servicesState, serviceRecord("scheduler")}, {servicesState, "gate-passed"}, {servicesState, updatePendingFile}},
		verbTeardownBlacksmith:   {{servicesState, "blacksmith.passed"}, {servicesState, serviceRecord("blacksmith")}, {servicesState, "gate-passed"}, {servicesState, updatePendingFile}},
		verbTeardownCF:           {{cfState, "gate-passed"}, {cfState, startedFile}, {cfState, updatePendingFile}},
		verbTeardownMgmtServices: {{servicesState, "shield.passed"}, {servicesState, serviceRecord("shield")}, {servicesState, "gate-passed"}, {servicesState, updatePendingFile}},
	} {
		v := tdUnwindVerbs()[slices.IndexFunc(tdUnwindVerbs(), func(v tdUnwindVerb) bool { return v.verb == verb })]

		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			env := tdOCF
			if v.at == "mgmt" {
				env = tdMgmt
			}

			f := v.bloc(t)
			f.write(t, "orphans-refused-"+v.at, orphansHidden)
			f.write(t, "orphans-refused-from-"+v.at, strconv.Itoa(v.diskReads(t)))

			for _, m := range marks {
				f.marker(t, m[0], env, m[1])
			}

			code, got := runTD(t, f, v.run)
			if code == 0 || refusedWith(got) != codeTeardownVerifyFailed {
				t.Fatalf("%s = %d, %q, want %s", verb, code, got.steps(), codeTeardownVerifyFailed)
			}

			checkLoginRefused(t, got.finished(tdStepVerify).Message)

			for _, m := range marks {
				if !f.held(m[0], env, m[1]) {
					t.Errorf("the run removed %s of %s", m[1], m[0])
				}
			}
		})
	}
}

// diskReads is how often a whole run of v lists the orphaned disks of the
// director it works on. The last time is in its verify.
func (v tdUnwindVerb) diskReads(t *testing.T) int {
	t.Helper()

	f := v.bloc(t)
	f.write(t, "orphans-refused-"+v.at, orphansHidden)
	f.write(t, "orphans-refused-from-"+v.at, "1000")

	if code, got := runTD(t, f, v.run); code != 0 {
		t.Fatalf("a whole run of %s = %d, %q", v.verb, code, got.steps())
	}

	return len(f.lines(t, "orphans-read-"+v.at))
}

// A verb reads the list again right after a delete, to see whether the
// deployment is gone. It proves that list too, before it removes a config
// or goes on to its next delete.
func TestTeardownKeepsTheConfigsWithoutAWholeListAfterADelete(t *testing.T) {
	t.Parallel()

	for verb, want := range map[string]struct{ step, code string }{
		verbTeardownOCFAddons:    {tdStepTerminate, codeTeardownTerminateFailed},
		verbTeardownBlacksmith:   {tdStepDeleteInstances, codeTeardownInstanceDeleteFailed},
		verbTeardownCF:           {tdStepTerminate, codeTeardownTerminateFailed},
		verbTeardownMgmtServices: {tdStepTerminate, codeTeardownTerminateFailed},
		verbTeardownOCFBosh:      {tdStepTerminate, codeTeardownTerminateFailed},
		verbTeardownMgmtVault:    {tdStepTerminate, codeTeardownTerminateFailed},
		verbTeardownStray:        {tdStepDeleteStray, codeTeardownStrayDeleteFailed},
	} {
		v := tdUnwindVerbs()[slices.IndexFunc(tdUnwindVerbs(), func(v tdUnwindVerb) bool { return v.verb == verb })]
		if verb == verbTeardownOCFBosh {
			v.at = "mgmt"
		}

		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			f := v.bloc(t)
			f.write(t, "terminate-keeps-configs", "")
			f.write(t, "orphans-refused-"+v.at, orphansHidden)
			f.write(t, "orphans-refused-from-"+v.at, "2")

			// The run deletes a deployment, and Blacksmith's verb writes
			// down its instances. Everything else has to stay.
			kept := func() map[string]string {
				out := f.holdings(t)
				maps.DeleteFunc(out, func(p, _ string) bool {
					return strings.HasPrefix(filepath.Base(p), "deps-") || strings.HasPrefix(filepath.Base(p), "orphans-") ||
						strings.HasPrefix(p, filepath.Join(f.state, tdState))
				})

				return out
			}
			before := kept()

			code, got := runTD(t, f, v.run)
			if code == 0 || refusedWith(got) != want.code {
				t.Fatalf("%s = %d, %q, want %s", verb, code, got.steps(), want.code)
			}

			checkLoginRefused(t, got.finished(want.step).Message)

			if !maps.Equal(before, kept()) {
				t.Error("the run changed a config, a marker, or a record")
			}
		})
	}
}

// The plan never says that nothing is left on the word of such a login.
func TestTeardownPlanRefusesALoginThatMayNotSeeEverything(t *testing.T) {
	t.Parallel()

	for _, at := range []string{"mgmt", "ocf"} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()

			f := tdFakeWith(t)
			f.write(t, "orphans-refused-"+at, orphansHidden)

			if at == "mgmt" {
				f.write(t, "deps-mgmt", "")
			}

			before := f.holdings(t)

			code, got := runTD(t, f, teardownDeploy.plan)
			if code == 0 || refusedWith(got) != codeTeardownPlanFailed {
				t.Fatalf("plan = %d, %q, want %s", code, got.steps(), codeTeardownPlanFailed)
			}

			checkLoginRefused(t, got.finished(tdStepInventory).Message)
			f.unchanged(t, before)

			if logs := strings.Join(got.logs, "\n"); strings.Contains(logs, "nothing left to do") {
				t.Errorf("the plan says that nothing is left:\n%s", logs)
			}
		})
	}
}
