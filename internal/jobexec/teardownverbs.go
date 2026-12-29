package jobexec

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

//nolint:gochecknoglobals // the verbs' registrations, which the table needs
var (
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownPlan, cancelBudget: tdBudget, run: runTeardownPlan})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownStratos, cancelBudget: tdBudget, run: runTeardownStratos})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownOCFAddons, cancelBudget: tdBudget, run: runTeardownOCFAddons})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownBlacksmith, cancelBudget: tdBudget, run: runTeardownBlacksmith})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownCF, cancelBudget: tdBudget, run: runTeardownCF})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownMgmtServices, cancelBudget: tdBudget, run: runTeardownMgmtServices})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownSweepDirectors, cancelBudget: tdBudget, run: runTeardownSweepDirectors})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownOCFBosh, cancelBudget: tdBudget, run: runTeardownOCFBosh})
)

func runTeardownPlan(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().plan(ctx, j)
}

func runTeardownStratos(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().stratos(ctx, j)
}

func runTeardownOCFAddons(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().ocfAddons(ctx, j)
}

func runTeardownCF(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().cfVerb(ctx, j)
}

func runTeardownBlacksmith(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().blacksmith(ctx, j)
}

func runTeardownMgmtServices(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().mgmtServices(ctx, j)
}

func runTeardownSweepDirectors(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().sweepDirectors(ctx, j)
}

func runTeardownOCFBosh(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().ocfBoshVerb(ctx, j)
}

// tdTerminateVerb is a teardown verb whose destroy step is genesis
// terminate: what it terminates, and the markers its verify removes and
// the record directories it retires.
type tdTerminateVerb struct {
	verb     string
	subjects func(x *teardownRun) []tdSubject
	markers  func(x *teardownRun) []string
	dirs     func(x *teardownRun) []string

	// orphans is set for a verb whose preflight checks that the sweep
	// before it left no orphaned disk.
	orphans bool

	// sweep is set for a verb whose terminate orphans a persistent disk on
	// the mgmt director, which it then deletes itself, since no sweep
	// verb runs while that director's deployments are left.
	sweep bool
}

// runTerminateVerb runs v's render, preflight, terminate, and verify.
func (t teardownDeploy) runTerminateVerb(ctx context.Context, j Job, v tdTerminateVerb) (int, error) {
	x := t.newRun(v.verb, j)

	none := func(*teardownRun) []string { return nil }
	if v.markers == nil {
		v.markers = none
	}

	if v.dirs == nil {
		v.dirs = none
	}

	steps := []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, x.render)},
		{blocStepPreflight, tdCoded(codeTeardownPreflightFailed, func(ctx context.Context) (string, int, error) {
			return x.preflight(ctx, v.orphans, v.subjects(x)...)
		})},
		{tdStepTerminate, tdCoded(codeTeardownTerminateFailed, func(ctx context.Context) (string, int, error) {
			return x.terminate(ctx, v.subjects(x)...)
		})},
	}

	if v.sweep {
		steps = append(steps, blocStep{tdStepSweep, tdCoded(codeTeardownSweepFailed, x.sweepOrphaned)})
	}

	return x.runSteps(ctx, append(steps, blocStep{tdStepVerify, tdCoded(codeTeardownVerifyFailed, func(ctx context.Context) (string, int, error) {
		if x.dry {
			return x.finish("", nil, nil)
		}

		subjects := v.subjects(x)

		err := x.verifyGone(ctx, subjects...)
		if err != nil {
			return "", 0, err
		}

		if v.sweep {
			err = x.verifyNoOrphans(ctx, x.mgmtDirector())
			if err != nil {
				return "", 0, err
			}
		}

		deps := make([]string, 0, len(subjects))
		for _, s := range subjects {
			deps = append(deps, s.dep)
		}

		return x.finish("no director lists "+names(deps), v.markers(x), v.dirs(x))
	})}))
}

// sweepOrphaned lists the mgmt director's orphaned disks again, now that
// the terminate has orphaned the deleted deployment's persistent disk, and
// deletes them. The preflight refused while that director held any other.
func (x *teardownRun) sweepOrphaned(ctx context.Context) (string, int, error) {
	if x.dry {
		return "dry run: would delete the orphaned disks the terminate leaves on " + x.mgmtDirector().label + ", and changed nothing", 0, nil
	}

	err := x.gather(ctx, tdStepSweep, codeTeardownSweepFailed, true)
	if err != nil {
		return "", 0, err
	}

	return x.sweep(ctx, x.mgmtDirector())
}

// verifyNoOrphans refuses while director d, if it is left, lists an
// orphaned disk.
func (x *teardownRun) verifyNoOrphans(ctx context.Context, d tdDirector) error {
	if !x.sweepable(d) {
		return nil
	}

	left, err := x.listOrphans(ctx, tdStepVerify, d, codeTeardownVerifyFailed)
	if err != nil {
		return err
	}

	if len(left) > 0 {
		return refuseOrphans(codeTeardownVerifyFailed, d, left, "after the sweep,")
	}

	return nil
}

// preflight takes the bloc's teardown lock, reads what the directors list,
// and refuses while an earlier verb has something left or a listed subject
// has no repository to terminate it from. With orphans set, the inventory
// also holds each director's orphaned disks.
func (x *teardownRun) preflight(ctx context.Context, orphans bool, subjects ...tdSubject) (string, int, error) {
	err := x.claim()
	if err != nil {
		return "", 0, err
	}

	err = x.gather(ctx, blocStepPreflight, codeTeardownDirectorDown, orphans)
	if err != nil {
		return "", 0, err
	}

	err = x.checkOrder()
	if err != nil {
		return "", 0, err
	}

	err = x.checkRepos(subjects...)
	if err != nil {
		return "", 0, err
	}

	left := x.listedDeps(subjects...)

	switch {
	case x.inv.deleted:
		return "the mgmt director is gone already, so nothing is left for " + x.verb, 0, nil
	case len(subjects) == 0:
		return "the directors answer, and every verb before " + x.verb + " has finished", 0, nil
	case len(left) == 0:
		return "the directors answer and list nothing left for " + x.verb, 0, nil
	}

	return "the directors answer, every verb before " + x.verb + " has finished, and " + names(left) + " remains", 0, nil
}

// ocfAddons terminates the autoscaler and the scheduler.
func (t teardownDeploy) ocfAddons(ctx context.Context, j Job) (int, error) {
	return t.runTerminateVerb(ctx, j, tdTerminateVerb{
		verb:     verbTeardownOCFAddons,
		subjects: (*teardownRun).ocfAddons,
		markers: func(x *teardownRun) []string {
			return []string{
				x.stateFile("services", x.ocf, "autoscaler.passed"),
				x.stateFile("services", x.ocf, "scheduler.passed"),
				x.stateFile("services", x.ocf, serviceRecord("autoscaler")),
				x.stateFile("services", x.ocf, serviceRecord("scheduler")),
				x.stateFile("services", x.ocf, "gate-passed"),
				x.stateFile("services", x.ocf, updatePendingFile),
			}
		},
	})
}

// cfVerb terminates Cloud Foundry.
func (t teardownDeploy) cfVerb(ctx context.Context, j Job) (int, error) {
	return t.runTerminateVerb(ctx, j, tdTerminateVerb{
		verb:     verbTeardownCF,
		subjects: func(x *teardownRun) []tdSubject { return []tdSubject{x.cfSubject()} },
		markers: func(x *teardownRun) []string {
			return []string{
				x.stateFile(cfState, x.ocf, "gate-passed"),
				x.stateFile(cfState, x.ocf, startedFile),
				x.stateFile(cfState, x.ocf, updatePendingFile),
			}
		},
	})
}

// mgmtServices terminates the five services on the mgmt director.
func (t teardownDeploy) mgmtServices(ctx context.Context, j Job) (int, error) {
	return t.runTerminateVerb(ctx, j, tdTerminateVerb{
		verb:     verbTeardownMgmtServices,
		subjects: (*teardownRun).mgmtServices,
		markers: func(x *teardownRun) []string {
			out := make([]string, 0, 2*len(tdMgmtServiceKits)+2)
			for _, kit := range tdMgmtServiceKits {
				out = append(out, x.stateFile("services", x.mgmt, kit+".passed"), x.stateFile("services", x.mgmt, serviceRecord(kit)))
			}

			return append(out, x.stateFile("services", x.mgmt, "gate-passed"), x.stateFile("services", x.mgmt, updatePendingFile))
		},
	})
}

// ocfBoshVerb terminates the OCF director, which the mgmt director lists,
// and then deletes the persistent disk that this orphans on the mgmt
// director.
func (t teardownDeploy) ocfBoshVerb(ctx context.Context, j Job) (int, error) {
	return t.runTerminateVerb(ctx, j, tdTerminateVerb{
		verb:     verbTeardownOCFBosh,
		subjects: func(x *teardownRun) []tdSubject { return []tdSubject{x.ocfBosh()} },
		orphans:  true,
		sweep:    true,
		dirs: func(x *teardownRun) []string {
			return []string{filepath.Join(x.d.stateHome, "ocf", x.ocf)}
		},
	})
}

// sweepDirectors deletes the orphaned disks of both directors, while they
// still exist to know of them.
func (t teardownDeploy) sweepDirectors(ctx context.Context, j Job) (int, error) {
	x := t.newRun(verbTeardownSweepDirectors, j)

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, x.render)},
		{blocStepPreflight, tdCoded(codeTeardownPreflightFailed, func(ctx context.Context) (string, int, error) {
			return x.preflight(ctx, true)
		})},
		{tdStepSweep, tdCoded(codeTeardownSweepFailed, func(ctx context.Context) (string, int, error) {
			return x.sweep(ctx, x.ocfDirector(), x.mgmtDirector())
		})},
		{tdStepVerify, tdCoded(codeTeardownVerifyFailed, func(ctx context.Context) (string, int, error) {
			return x.verifySwept(ctx, x.ocfDirector(), x.mgmtDirector())
		})},
	})
}

// sweepable reports whether director d is left to sweep.
func (x *teardownRun) sweepable(d tdDirector) bool {
	if d.self {
		return !x.inv.ocfGone
	}

	return !x.inv.deleted
}

// orphansOf are the orphaned disks the inventory holds for director d.
func (x *teardownRun) orphansOf(d tdDirector) []string {
	if d.self {
		return x.inv.ocfOrphans
	}

	return x.inv.mgmtOrphans
}

// sweep runs `bosh -n clean-up --all` on each director that holds an
// orphaned disk, and refuses unless the director then lists none but
// those of a deployment the bloc keeps. On a director that holds what the
// bloc keeps, it deletes the other orphaned disks one at a time with
// `bosh -n delete-disk` instead. A director with none, or gone already,
// is skipped. No sweep removes a config.
func (x *teardownRun) sweep(ctx context.Context, dirs ...tdDirector) (string, int, error) {
	var done []string

	for _, d := range dirs {
		orphans := x.orphansOf(d)
		if !x.sweepable(d) || len(orphans) == 0 {
			continue
		}

		how := ""
		if x.holdsKept(d) {
			how = " one at a time, since it holds what the bloc keeps"
		}

		if x.dry {
			done = append(done, fmt.Sprintf("would delete %d orphaned disks on %s%s (%s)", len(orphans), d.label, how, strings.Join(orphans, ", ")))

			continue
		}

		exit, err := x.sweepOne(ctx, d, orphans)
		if err != nil {
			return "", 0, err
		}

		left, err := x.listOrphans(ctx, tdStepSweep, d, codeTeardownSweepFailed)
		if err != nil {
			return "", 0, err
		}

		if len(left) > 0 {
			return "", 0, refuseOrphans(codeTeardownSweepFailed, d, left, fmt.Sprintf("after the sweep, whose last failure exited %d,", exit))
		}

		done = append(done, fmt.Sprintf("deleted %d orphaned disks on %s%s", len(orphans), d.label, how))
	}

	switch {
	case len(done) == 0:
		return "skipped, since no director left holds an orphaned disk", 0, nil
	case x.dry:
		return "dry run: " + strings.Join(done, "; ") + ", and changed nothing", 0, nil
	}

	return strings.Join(done, "; "), 0, nil
}

// sweepOne deletes orphans, the orphaned disks of director d that the
// sweep deletes, and returns the exit code of the last bosh command that
// failed, or 0. A director that holds what the bloc keeps gets one
// delete-disk a disk, and any other gets clean-up --all.
func (x *teardownRun) sweepOne(ctx context.Context, d tdDirector, orphans []string) (int, error) {
	if !x.holdsKept(d) {
		return x.boshDo(ctx, tdStepSweep, d, "-n", "clean-up", "--all")
	}

	var last int

	for _, cid := range orphans {
		exit, err := x.boshDo(ctx, tdStepSweep, d, "-n", "delete-disk", cid)
		if err != nil {
			return 0, err
		}

		if exit != 0 {
			last = exit
		}
	}

	return last, nil
}

// refuseOrphans refuses because director d still lists orphaned disks.
func refuseOrphans(code string, d tdDirector, cids []string, when string) error {
	return mgmtenv.Refuse(code, "%s still lists %d orphaned disks %s %s; the job's log holds its output", d.label, len(cids), when, names(cids))
}

// verifySwept lists each director's orphaned disks again and refuses while
// one is left.
func (x *teardownRun) verifySwept(ctx context.Context, dirs ...tdDirector) (string, int, error) {
	if x.dry {
		return x.finish("", nil, nil)
	}

	var asked []string

	for _, d := range dirs {
		if !x.sweepable(d) {
			continue
		}

		left, err := x.listOrphans(ctx, tdStepVerify, d, codeTeardownVerifyFailed)
		if err != nil {
			return "", 0, err
		}

		if len(left) > 0 {
			return "", 0, refuseOrphans(codeTeardownVerifyFailed, d, left, "after the sweep,")
		}

		asked = append(asked, d.label)
	}

	if len(asked) == 0 {
		return "no director is left to hold an orphaned disk", 0, nil
	}

	return strings.Join(asked, " and ") + " list no orphaned disks", 0, nil
}

// plan reports, for each verb of the unwind in order, what it would destroy,
// and which verbs have nothing left to do. It changes nothing and takes no
// lock.
func (t teardownDeploy) plan(ctx context.Context, j Job) (int, error) {
	x := t.newRun(verbTeardownPlan, j)

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, x.render)},
		{tdStepInventory, tdCoded(codeTeardownPlanFailed, x.inventory)},
	})
}

// inventory is the plan's one step after render.
func (x *teardownRun) inventory(ctx context.Context) (string, int, error) {
	// Once a rescue is whole, the plan reaches the mgmt director as the
	// later verbs do, without Genesis, since its vault may be gone.
	err := x.tryRescue(codeTeardownPlanFailed)
	if err != nil {
		return "", 0, err
	}

	err = x.gather(ctx, tdStepInventory, codeTeardownPlanFailed, true)
	if err != nil {
		return "", 0, err
	}

	busy, idle, err := x.planVerbs(ctx)
	if err != nil {
		return "", 0, err
	}

	for _, s := range x.mgmtStrays() {
		err = x.j.Log("stdout", "unwind: the mgmt director lists "+s+", which no unwind verb removes; it blocks every verb after "+verbTeardownMgmtServices)
		if err != nil {
			return "", 0, err
		}
	}

	err = x.offerStrays(ctx)
	if err != nil {
		return "", 0, err
	}

	if left := x.recordLeft(); left != "" {
		err = x.j.Log("stdout", "unwind: "+left)
		if err != nil {
			return "", 0, err
		}
	}

	for _, d := range []tdDirector{x.mgmtDirector(), x.ocfDirector()} {
		for _, k := range x.keptOn(d) {
			err = x.j.Log("stdout", "keep: "+d.label+" lists "+k+", which the bloc keeps in teardown.keep, so the teardown never deletes it")
			if err != nil {
				return "", 0, err
			}
		}
	}

	switch {
	case len(busy) == 0:
		return fmt.Sprintf("all %d verbs of the unwind have nothing left to do", len(idle)), 0, nil
	case len(idle) == 0:
		return fmt.Sprintf("all %d verbs of the unwind have work left, starting with %s", len(busy), busy[0]), 0, nil
	}

	return fmt.Sprintf("%d verbs have work left, starting with %s, and %s have nothing left to do", len(busy), busy[0], strings.Join(idle, ", ")), 0, nil
}

// planVerbs logs what each verb of the unwind would do, and returns the verbs
// that have work left and those that have none.
func (x *teardownRun) planVerbs(ctx context.Context) (busy, idle []string, err error) {
	for _, v := range tdOrder {
		work, err := x.work(ctx, v)
		if err != nil {
			return nil, nil, err
		}

		notes := x.keptNotes(v)

		if len(work) == 0 {
			idle = append(idle, v)

			for _, l := range append([]string{"nothing left to do"}, notes...) {
				err = x.j.Log("stdout", v+": "+l)
				if err != nil {
					return nil, nil, err
				}
			}

			continue
		}

		busy = append(busy, v)

		for _, w := range append(work, notes...) {
			err = x.j.Log("stdout", v+": "+w)
			if err != nil {
				return nil, nil, err
			}
		}
	}

	return busy, idle, nil
}

// work is what verb would destroy or write, line by line, as the inventory
// stands, after what stops it while a deployment the bloc keeps remains.
func (x *teardownRun) work(ctx context.Context, verb string) ([]string, error) {
	out, err := x.verbWork(ctx, verb)

	for _, h := range x.ownedConfigs(verb) {
		out = append(out, "would remove the "+h.String()+", which an earlier terminate left")
	}

	for _, h := range x.pendingConfigs(verb) {
		out = append(out, "would then remove the "+h.String()+", "+h.why)
	}

	return append(x.keptWork(verb), out...), err
}

// verbWork is what verb would destroy or write, line by line.
func (x *teardownRun) verbWork(ctx context.Context, verb string) ([]string, error) {
	terminate := func(subjects ...tdSubject) []string {
		var out []string

		for _, s := range subjects {
			if !x.listed(s) {
				continue
			}

			line := fmt.Sprintf("would terminate %s, which %s lists, from the %s repository", s.dep, s.on.label, s.repo)
			if x.holdsKept(s.on) {
				line += ", without genesis's clean-up of unused releases, stemcells, and disks, since that director holds what the bloc keeps"
			}

			out = append(out, line)
		}

		return out
	}

	switch verb {
	case verbTeardownStratos:
		return x.stratosWork()
	case verbTeardownOCFAddons:
		return terminate(x.ocfAddons()...), nil
	case verbTeardownCF:
		return terminate(x.cfSubject()), nil
	case verbTeardownBlacksmith:
		out := terminate(x.blacksmithSubject())
		for _, s := range x.ocfStrays() {
			out = append(out, "would delete "+s+" on the OCF director if Blacksmith's record of its instances names it")
		}

		return out, nil
	case verbTeardownMgmtServices:
		return terminate(x.mgmtServices()...), nil
	case verbTeardownSweepDirectors:
		return prefixAll("would delete the ", x.orphanLines()), nil
	case verbTeardownOCFBosh:
		out := terminate(x.ocfBosh())
		if len(out) > 0 {
			out = append(out, "would then delete the persistent disk that this orphans on the mgmt director")
		}

		return out, nil
	}

	return x.laterWork(ctx, verb)
}

// laterWork is the work of the verbs from the rescue on.
func (x *teardownRun) laterWork(ctx context.Context, verb string) ([]string, error) {
	if x.inv.deleted {
		return nil, nil
	}

	switch verb {
	case verbTeardownRescue:
		held, err := fileExists(filepath.Join(x.dir, tdRescueMarkerName))
		if err != nil || held {
			return nil, err
		}

		return []string{"would write the mgmt director's create-env state, vars, and manifest, and an export of secret/config/" + x.bloc +
			" and secret/exodus, to ~/ocfp/rescue/" + x.bloc + "/<UTC timestamp>/ on this bastion"}, nil
	case verbTeardownMgmtVault:
		var out []string
		if x.listed(x.openbao()) {
			out = append(out, "would terminate "+x.openbao().dep+", which the mgmt director lists, from the "+x.backend+" repository")
		}

		held, err := x.migratedHeld()
		if err != nil {
			return nil, err
		}

		if held {
			out = append(out, "would retire the bloc's vault-migrated marker and point every repository that names "+x.mgmt+" back at "+x.bloc+"-inception")
		}

		return out, nil
	case verbTeardownSweepMgmtDirector:
		var out []string
		if x.listed(x.openbao()) || x.listed(x.ocfBosh()) {
			out = append(out, "would delete the orphaned disks the mgmt director holds once the OCF director and the vault are gone")
		} else {
			out = prefixAll("would delete the orphaned disk on the mgmt director ", x.inv.mgmtOrphans)
		}

		record, err := x.recordWork(ctx)

		return append(out, record...), err
	case verbTeardownMgmtBosh:
		return []string{"would delete the mgmt director " + x.mgmt + " with bosh delete-env and the rescued state, vars, and manifest"}, nil
	}

	return nil, nil
}
