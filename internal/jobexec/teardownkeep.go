package jobexec

import (
	"fmt"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// kept reports whether dep is a deployment the bloc keeps: one that an
// entry of the bloc's teardown.keep names or matches, that no unwind verb
// removes, and that is none of the bloc's own directors. An entry that
// names what the unwind removes keeps nothing, so a keep list can never
// stall the unwind's own work.
func (x *teardownRun) kept(dep string) bool {
	if !x.keep.Keeps(dep) {
		return false
	}

	if _, owned := x.owners()[dep]; owned {
		return false
	}

	return !slices.Contains([]string{x.mgmt, x.ocf, x.mgmt + "-bosh"}, dep)
}

// keptOn are the deployments director d lists that the bloc keeps.
func (x *teardownRun) keptOn(d tdDirector) []string {
	var listed []string

	switch {
	case d.self && !x.inv.ocfGone:
		listed = x.inv.ocf
	case !d.self && !x.inv.deleted:
		listed = x.inv.mgmt
	}

	return slices.DeleteFunc(slices.Clone(listed), func(dep string) bool { return !x.kept(dep) })
}

// keptOrphansOf are the orphaned disks of a deployment the bloc keeps that
// the inventory holds for director d, as "<cid>, which belongs to
// <deployment>".
func (x *teardownRun) keptOrphansOf(d tdDirector) []string {
	if d.self {
		return x.inv.ocfKeptOrphans
	}

	return x.inv.mgmtKeptOrphans
}

// holdsKept reports whether director d lists a deployment the bloc keeps,
// or an orphaned disk of one. The sweep then deletes the other orphaned
// disks one at a time and never runs clean-up --all there, which would
// delete every orphaned disk and VM and every release and stemcell that
// no deployment uses at that moment.
func (x *teardownRun) holdsKept(d tdDirector) bool {
	return len(x.keptOn(d)) > 0 || len(x.keptOrphansOf(d)) > 0
}

// keptLeft names what director d holds that the bloc keeps: its kept
// deployments, and its orphaned disks of one.
func (x *teardownRun) keptLeft(d tdDirector) string {
	var parts []string

	if deps := x.keptOn(d); len(deps) > 0 {
		parts = append(parts, d.label+" lists "+names(deps))
	}

	if disks := x.keptOrphansOf(d); len(disks) > 0 {
		parts = append(parts, d.label+" holds the orphaned disk "+strings.Join(disks, "; the orphaned disk "))
	}

	return strings.Join(parts, ", and ")
}

// removing is the director that verb starts to remove, or removes, and
// what the verb does to it, for each verb that a deployment the bloc
// keeps on that director must stop. teardown.mgmt-vault removes the vault
// that the mgmt director's deployments read, and the verbs after it
// remove that director.
func (x *teardownRun) removing(verb string) (tdDirector, string, bool) {
	switch verb {
	case verbTeardownOCFBosh:
		return x.ocfDirector(), "deletes the OCF director", true
	case verbTeardownMgmtVault:
		return x.mgmtDirector(), "removes the mgmt vault, after which the unwind deletes the mgmt director", true
	case verbTeardownMgmtBosh:
		return x.mgmtDirector(), "deletes the mgmt director", true
	}

	return tdDirector{}, "", false
}

// checkKept refuses a verb that removes a director, or the vault before
// it, while that director lists a deployment the bloc keeps, since
// removing the director would take the deployment with it.
func (x *teardownRun) checkKept() error {
	d, does, ok := x.removing(x.verb)
	if !ok {
		return nil
	}

	if !x.holdsKept(d) {
		return nil
	}

	return mgmtenv.Refuse(codeTeardownKeptDeployment,
		"%s, which the bloc keeps in teardown.keep, and %s %s, which would take it along; move it to another director, or drop it from teardown.keep once it is no longer needed, then retry",
		x.keptLeft(d), x.verb, does)
}

// keptWork is what the plan says of verb while a deployment the bloc
// keeps stops it.
func (x *teardownRun) keptWork(verb string) []string {
	d, _, ok := x.removing(verb)
	if !ok || !x.holdsKept(d) {
		return nil
	}

	return []string{fmt.Sprintf("refuses while %s, which the bloc keeps in teardown.keep; move it to another director first", x.keptLeft(d))}
}

// keptNotes is what the plan says of a sweep verb that leaves the
// orphaned disks of a deployment the bloc keeps. A note is no work, so it
// never makes a verb look unfinished.
func (x *teardownRun) keptNotes(verb string) []string {
	var sweeps []tdDirector

	switch verb {
	case verbTeardownSweepDirectors:
		sweeps = []tdDirector{x.ocfDirector(), x.mgmtDirector()}
	case verbTeardownSweepMgmtDirector:
		sweeps = []tdDirector{x.mgmtDirector()}
	}

	var out []string

	for _, d := range sweeps {
		for _, disk := range x.keptOrphansOf(d) {
			out = append(out, "keeps the orphaned disk on "+d.label+" "+disk+", which the bloc keeps in teardown.keep")
		}
	}

	return out
}
