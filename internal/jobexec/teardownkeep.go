package jobexec

import (
	"fmt"
	"slices"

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

	left := x.keptOn(d)
	if len(left) == 0 {
		return nil
	}

	return mgmtenv.Refuse(codeTeardownKeptDeployment,
		"%s lists %s, which the bloc keeps in teardown.keep, and %s %s, which would take it along; move it to another director, then retry",
		d.label, names(left), x.verb, does)
}

// keptWork is what the plan says of verb while a deployment the bloc
// keeps stops it.
func (x *teardownRun) keptWork(verb string) []string {
	d, _, ok := x.removing(verb)
	if !ok {
		return nil
	}

	left := x.keptOn(d)
	if len(left) == 0 {
		return nil
	}

	return []string{fmt.Sprintf("refuses while %s lists %s, which the bloc keeps in teardown.keep; move it to another director first", d.label, names(left))}
}
