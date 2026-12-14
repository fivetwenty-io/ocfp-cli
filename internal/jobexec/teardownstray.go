package jobexec

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// The request variables that name the deployment teardown.stray deletes
// and the director that lists it. A job carries no arguments, so the
// request names both in its env.
const (
	envTeardownStray         = "OCFP_TEARDOWN_STRAY"
	envTeardownStrayDirector = "OCFP_TEARDOWN_STRAY_DIRECTOR"
)

// The values of envTeardownStrayDirector.
const (
	tdStrayMgmt = "mgmt"
	tdStrayOCF  = "ocf"
)

// tdStrayNameMax is the longest deployment name teardown.stray takes.
const tdStrayNameMax = 255

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownStray, cancelBudget: tdBudget, run: runTeardownStray})

func runTeardownStray(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().strayVerb(ctx, j)
}

// tdStray is the deployment a run of teardown.stray deletes, and which of
// the bloc's two directors, mgmt or ocf, lists it.
type tdStray struct {
	dep, director string
}

// strayVerb deletes the one deployment the request names. Under the bloc's
// teardown lock, it runs the plan's stray detection again and deletes the
// deployment only when the detection names it a stray on the director the
// request names. It never deletes a deployment the bloc keeps, one an
// unwind verb or Blacksmith's index owns, or a director.
func (t teardownDeploy) strayVerb(ctx context.Context, j Job) (int, error) {
	x := t.newRun(verbTeardownStray, j)

	var s tdStray

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, func(ctx context.Context) (string, int, error) {
			msg, _, err := x.render(ctx)
			if err != nil {
				return "", 0, err
			}

			s, err = x.readStray()
			if err != nil {
				return "", 0, err
			}

			return msg + "; the request names " + s.dep + " on " + x.strayOn(s).label, 0, nil
		})},
		{blocStepPreflight, tdCoded(codeTeardownPreflightFailed, func(ctx context.Context) (string, int, error) {
			return x.strayPreflight(ctx, s)
		})},
		{tdStepDeleteStray, tdCoded(codeTeardownStrayDeleteFailed, func(ctx context.Context) (string, int, error) {
			return x.deleteStray(ctx, s)
		})},
		{tdStepVerify, tdCoded(codeTeardownVerifyFailed, func(ctx context.Context) (string, int, error) {
			return x.verifyStray(ctx, s)
		})},
	})
}

// readStray reads the deployment and the director the request names, and
// refuses unless the one is a deployment's name and the other is mgmt or
// ocf.
func (x *teardownRun) readStray() (tdStray, error) {
	var s tdStray

	if x.t.stray != nil {
		s.dep, s.director = x.t.stray()
	}

	switch {
	case s.dep == "":
		return s, mgmtenv.Refuse(codeTeardownStrayInvalid, "the request names no deployment to delete in %s", envTeardownStray)
	case len(s.dep) > tdStrayNameMax:
		return s, mgmtenv.Refuse(codeTeardownStrayInvalid, "the request's %s is longer than %d characters, so it is no deployment's name", envTeardownStray, tdStrayNameMax)
	case !genesisEnvName.MatchString(s.dep):
		return s, mgmtenv.Refuse(codeTeardownStrayInvalid, "the request's %s is not a deployment's name: %s", envTeardownStray, quote(s.dep))
	case s.director != tdStrayMgmt && s.director != tdStrayOCF:
		return s, mgmtenv.Refuse(codeTeardownStrayInvalid, "the request's %s is %s, and it must be %s or %s",
			envTeardownStrayDirector, quote(s.director), tdStrayMgmt, tdStrayOCF)
	}

	return s, nil
}

// strayOn is the director that the request says lists s.
func (x *teardownRun) strayOn(s tdStray) tdDirector {
	if s.director == tdStrayOCF {
		return x.ocfDirector()
	}

	return x.mgmtDirector()
}

// tryRescue reads the rescue when one is whole, so that the run reaches the
// mgmt director without Genesis, as the verbs from the rescue on do. A
// rescue that is missing or no longer whole leaves the run on Genesis.
func (x *teardownRun) tryRescue(code string) error {
	err := x.loadRescue(code)

	var refusal *mgmtenv.Refusal

	switch {
	case err == nil:
	case errors.As(err, &refusal):
		x.direct = nil
	default:
		return err
	}

	return nil
}

// strayPreflight takes the bloc's teardown lock, reads what the directors
// list, and refuses unless the plan's stray detection names s a stray.
func (x *teardownRun) strayPreflight(ctx context.Context, s tdStray) (string, int, error) {
	err := x.claim()
	if err != nil {
		return "", 0, err
	}

	err = x.tryRescue(codeTeardownPreflightFailed)
	if err != nil {
		return "", 0, err
	}

	err = x.gather(ctx, blocStepPreflight, codeTeardownDirectorDown, false)
	if err != nil {
		return "", 0, err
	}

	err = x.checkStray(ctx, s)
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("%s lists %s, and neither an unwind verb nor Blacksmith's index owns it, so the plan names it a stray", x.strayOn(s).label, s.dep), 0, nil
}

// checkStray refuses unless s is a stray: a deployment its director lists
// that the bloc does not keep, that is no director, that no unwind verb
// names, and, on the OCF director, that Blacksmith's index does not name
// either.
func (x *teardownRun) checkStray(ctx context.Context, s tdStray) error {
	on := x.strayOn(s)

	if x.kept(s.dep) {
		return mgmtenv.Refuse(codeTeardownStrayKept, "the bloc keeps %s in teardown.keep, so %s never deletes it; drop it from teardown.keep first if it is no longer needed",
			s.dep, verbTeardownStray)
	}

	if x.isDirector(s.dep) {
		return mgmtenv.Refuse(codeTeardownStrayDirector, "%s is a BOSH director's deployment, and %s never deletes a director; the unwind's own verbs delete the bloc's directors",
			s.dep, verbTeardownStray)
	}

	listed, strays, gone := x.inv.mgmt, x.mgmtStrays(), x.inv.deleted
	if s.director == tdStrayOCF {
		listed, strays, gone = x.inv.ocf, x.ocfStrays(), x.inv.ocfGone || x.direct != nil
	}

	if gone || !slices.Contains(listed, s.dep) {
		return mgmtenv.Refuse(codeTeardownStrayNotListed, "%s does not list %s, so the plan names no such stray; run %s to see the strays it names",
			on.label, s.dep, verbTeardownPlan)
	}

	if !slices.Contains(strays, s.dep) {
		return mgmtenv.Refuse(codeTeardownStrayOwned, "%s belongs to %s, which removes it in the unwind's order, so it is no stray", s.dep, x.owners()[s.dep])
	}

	if s.director != tdStrayOCF {
		return nil
	}

	known, err := x.knownInstances(ctx, blocStepPreflight, codeTeardownPreflightFailed, true)
	if err != nil {
		return err
	}

	if slices.Contains(known, s.dep) {
		return mgmtenv.Refuse(codeTeardownStrayOwned, "Blacksmith's index names %s, so %s deletes it, and it is no stray", s.dep, verbTeardownBlacksmith)
	}

	return nil
}

// isDirector reports whether dep is a director's deployment: one of the
// bloc's directors by name, or a deployment that holds the bosh release.
func (x *teardownRun) isDirector(dep string) bool {
	if slices.Contains([]string{x.mgmt, x.ocf, x.mgmt + "-bosh", x.ocfBosh().dep}, dep) {
		return true
	}

	return slices.Contains(x.inv.mgmtDirs, dep) || slices.Contains(x.inv.ocfDirs, dep)
}

// owners maps each deployment an unwind verb names to that verb.
func (x *teardownRun) owners() map[string]string {
	out := map[string]string{
		x.cfSubject().dep:         verbTeardownCF,
		x.blacksmithSubject().dep: verbTeardownBlacksmith,
		x.ocfBosh().dep:           verbTeardownOCFBosh,
		x.openbao().dep:           verbTeardownMgmtVault,
	}

	for _, s := range x.ocfAddons() {
		out[s.dep] = verbTeardownOCFAddons
	}

	for _, s := range x.mgmtServices() {
		out[s.dep] = verbTeardownMgmtServices
	}

	return out
}

// deleteStray deletes s with bosh delete-deployment on its director, and
// refuses while the director still lists it. A dry run names what it
// would delete and changes nothing.
func (x *teardownRun) deleteStray(ctx context.Context, s tdStray) (string, int, error) {
	on := x.strayOn(s)

	if x.dry {
		return fmt.Sprintf("dry run: would delete %s on %s with bosh delete-deployment, and changed nothing", s.dep, on.label), 0, nil
	}

	_, err := x.boshDo(ctx, tdStepDeleteStray, on, "-n", "--deployment="+s.dep, "delete-deployment")
	if err != nil {
		return "", 0, err
	}

	listed, err := x.listNames(ctx, tdStepDeleteStray, on, codeTeardownStrayDeleteFailed)
	if err != nil {
		return "", 0, err
	}

	if slices.Contains(listed, s.dep) {
		return "", 0, mgmtenv.Refuse(codeTeardownStrayDeleteFailed, "%s still lists %s after delete-deployment; the job's log holds its output", on.label, s.dep)
	}

	return "deleted " + s.dep + " on " + on.label, 0, nil
}

// verifyStray asks the directors again and refuses while the director of s
// still lists it.
func (x *teardownRun) verifyStray(ctx context.Context, s tdStray) (string, int, error) {
	if x.dry {
		return x.finish("", nil, nil)
	}

	err := x.gather(ctx, tdStepVerify, codeTeardownVerifyFailed, false)
	if err != nil {
		return "", 0, err
	}

	listed := x.inv.mgmt
	if s.director == tdStrayOCF {
		listed = x.inv.ocf
	}

	if slices.Contains(listed, s.dep) {
		return "", 0, mgmtenv.Refuse(codeTeardownVerifyFailed, "%s still lists %s", x.strayOn(s).label, s.dep)
	}

	return "no director lists " + s.dep + " any more", 0, nil
}

// offerStrays logs, for the plan, each deployment teardown.stray would
// delete, one a line as "teardown.stray: would delete <deployment> on the
// <mgmt or OCF> director, ...". The plan changes nothing, so it reads
// Blacksmith's index without keeping it. When the index cannot be read, the
// plan offers nothing on the OCF director and says why.
func (x *teardownRun) offerStrays(ctx context.Context) error {
	offer := func(dep string, on tdDirector) string {
		return fmt.Sprintf("%s: would delete %s on %s, which no unwind verb removes and which blocks the unwind, once the operator confirms it",
			verbTeardownStray, dep, on.label)
	}

	var out []string

	for _, d := range x.mgmtStrays() {
		if !x.isDirector(d) {
			out = append(out, offer(d, x.mgmtDirector()))
		}
	}

	ocf := slices.DeleteFunc(x.ocfStrays(), x.isDirector)
	if len(ocf) > 0 && x.direct == nil {
		known, err := x.knownInstances(ctx, tdStepInventory, codeTeardownPlanFailed, false)

		var refusal *mgmtenv.Refusal

		switch {
		case errors.As(err, &refusal):
			out = append(out, verbTeardownStray+": offers nothing on the OCF director, since Blacksmith's index cannot be read: "+refusal.Reason)
		case err != nil:
			return err
		default:
			for _, d := range ocf {
				if !slices.Contains(known, d) {
					out = append(out, offer(d, x.ocfDirector()))
				}
			}
		}
	}

	for _, l := range out {
		err := x.j.Log("stdout", l)
		if err != nil {
			return err
		}
	}

	return nil
}
