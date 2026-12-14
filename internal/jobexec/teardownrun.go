package jobexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// tdBudget is how long a cancel of a teardown verb waits for genesis, bosh,
// or cf to stop.
const tdBudget = 90 * time.Second

// envTeardownDryRun is the request variable that turns a teardown verb's
// destroy steps into a report of what they would do. Only "true" turns it
// on.
const envTeardownDryRun = "OCFP_TEARDOWN_DRY_RUN"

// tdState is the directory of the state home that holds each bloc's
// teardown state: its lock, its records, and its rescue marker.
const tdState = "teardown"

// tdMgmtDeletedName is the record teardown.mgmt-bosh writes once its verify
// shows the mgmt director gone. Every teardown verb then reads the bloc as
// unwound, since no director is left to ask.
const tdMgmtDeletedName = "mgmt-deleted"

// tdRescueMarkerName is the record teardown.rescue writes once it has
// checked every rescued file, with each file's size and SHA-256. The
// verbs that destroy the mgmt vault and the mgmt director refuse to start
// without it.
const tdRescueMarkerName = "rescue-verified"

// tdLockWait is how long a run waits for the bloc's teardown lock before
// it refuses, polling every tdLockPoll.
const (
	tdLockWait = time.Second
	tdLockPoll = 25 * time.Millisecond
)

// tdRetiredSuffix is what a retired record's name gains, before the UTC
// time it was retired.
const tdRetiredSuffix = ".retired-"

// tdTimeFormat is the UTC time in a retired record's name and a rescue
// directory's.
const tdTimeFormat = "20060102T150405Z"

// tdMgmtServiceKits are the five services on the mgmt director, which
// teardown.mgmt-services terminates.
//
//nolint:gochecknoglobals // a fixed list the verbs read
var tdMgmtServiceKits = []string{"concourse", "jumpbox", "doomsday", "shield", "prometheus"}

// teardownDeploy is what the teardown verbs read from the host they run on,
// made explicit.
type teardownDeploy struct {
	// blocDeploy holds genesis, the state home, the bloc, the busy check,
	// and the commit of a repository's file. Its inputs go unused.
	blocDeploy

	// blocConfig reads what the verbs need of the bloc's config: its
	// secrets backend and the deployments it keeps.
	blocConfig func(bloc string) (tdBlocConfig, error)

	// dryRun reports whether the request asked for a dry run.
	dryRun func() bool

	// stray is the deployment the request names for teardown.stray to
	// delete, and the director, mgmt or ocf, that lists it.
	stray func() (dep, director string)

	// now is the time, for the names of retired records.
	now func() time.Time

	// cf is the CF verbs' host, whose login and edge teardown.stratos uses.
	cf func() cfDeploy

	// broker reads Blacksmith's record of its service instances.
	broker brokerRecords

	// home is the bastion user's home directory, under which the rescue
	// files go.
	home func() (string, error)

	// persistent reports whether dir is on a filesystem other than the
	// root filesystem, which a bastion rebuild keeps.
	persistent func(dir string) (bool, error)

	// targets opens the host's safe targets: the bloc's own vault for the
	// rescue, and the inception vault, which must answer before the mgmt
	// vault goes.
	targets migrateTargets

	// tries and pause are how many times a verify asks a director again
	// while a deployment is still going away, and how long it waits
	// between.
	tries int
	pause time.Duration
}

// tdBlocConfig is what the teardown verbs read of the bloc's config.
type tdBlocConfig struct {
	// backend is the name of the bloc's secrets backend, which names the
	// mgmt vault's repository and kit.
	backend string

	// keep is the bloc's teardown section, which names the deployments
	// the teardown keeps.
	keep *config.TeardownConfig
}

// teardownRun is one run of a teardown verb, and what its steps hand on to
// the later ones.
type teardownRun struct {
	*blocRun

	t teardownDeploy

	// verb is the verb's name.
	verb string

	// bloc is the bloc, mgmt and ocf the names of its two envs, and backend
	// its secrets backend's name.
	bloc, mgmt, ocf, backend string

	// dir is the bloc's teardown state directory.
	dir string

	// keep names the deployments the bloc keeps, from its config.
	keep *config.TeardownConfig

	// dry is set on a dry run, whose destroy steps change nothing.
	dry bool

	// inv is what the directors list, as the preflight read it.
	inv tdInventory

	// cfr is the run's CF login, once a step needs one.
	cfr *cfRun

	// direct is how the bosh CLI reaches the mgmt director without Genesis,
	// from the rescued exodus data, once a verb from the mgmt vault on has
	// read it.
	direct *tdBoshCreds

	// rescue is the rescue marker, once a preflight has read and checked it.
	rescue *tdRescueMarker
}

// tdInventory is what the bloc's directors list.
type tdInventory struct {
	// deleted is set once teardown.mgmt-bosh has deleted the mgmt director,
	// so nothing is left to ask or to destroy.
	deleted bool

	// mgmt are the deployments the mgmt director lists.
	mgmt []string

	// ocfGone is set when the mgmt director lists no OCF director, so
	// nothing the OCF director held is left.
	ocfGone bool

	// ocf are the deployments the OCF director lists.
	ocf []string

	// mgmtDirs and ocfDirs are the deployments each director lists that
	// hold the bosh release, which only a director's deployment does.
	mgmtDirs, ocfDirs []string

	// orphansRead is set once the orphaned disks were listed, which only
	// the verbs that check them do, and mgmtOrphans and ocfOrphans are the
	// CIDs of each director's orphaned disks that the sweep deletes.
	orphansRead             bool
	mgmtOrphans, ocfOrphans []string

	// mgmtKeptOrphans and ocfKeptOrphans are each director's orphaned
	// disks of a deployment the bloc keeps, which the teardown never
	// deletes, as "<cid>, which belongs to <deployment>".
	mgmtKeptOrphans, ocfKeptOrphans []string
}

// tdDirector is one of the bloc's two directors, as genesis reaches it from
// the bosh repository.
type tdDirector struct {
	// label names the director in a message.
	label string

	// env is the env in the bosh repository that deployed it.
	env string

	// self is set for a director that another director deployed, which
	// `genesis <env> bosh` reaches only with --self.
	self bool

	// direct, when set, is how the bosh CLI reaches the director without
	// Genesis, whose vault the unwind removes.
	direct *tdBoshCreds
}

// tdSubject is one deployment a verb terminates, the repository and env
// Genesis terminates it from, and the director that lists it.
type tdSubject struct {
	dep, repo, env string
	on             tdDirector
}

// tdLeft is something an earlier verb should have removed, and that verb.
type tdLeft struct {
	verb, what string
}

// newRun starts a run of verb.
func (t teardownDeploy) newRun(verb string, j Job) *teardownRun {
	x := &teardownRun{t: t, verb: verb}
	x.blocRun = newBlocRun(t.blocDeploy, blocKind{verb: verb, state: tdState}, j)

	return x
}

// tdCoded makes every failure of fn leave as a refusal with a teardown
// code. A teardown refusal passes as it is, and any other refusal, such as
// one from a CF step the verb reuses, keeps its reason under code. A failed
// step and a nonzero exit become a refusal with code. Any other error, such
// as a cancel or a record that could not be written, passes unchanged.
func tdCoded(code string, fn func(context.Context) (string, int, error)) func(context.Context) (string, int, error) {
	return func(ctx context.Context) (string, int, error) {
		msg, exit, err := fn(ctx)

		var (
			refusal *mgmtenv.Refusal
			failure *mgmtStepError
		)

		switch {
		case errors.As(err, &refusal) && strings.HasPrefix(refusal.Code, "TEARDOWN_"):
			return "", 0, err
		case errors.As(err, &refusal):
			return "", 0, mgmtenv.Refuse(code, "%s", refusal.Reason)
		case errors.As(err, &failure):
			return "", 0, mgmtenv.Refuse(code, "%s", failure.Error())
		case err != nil:
			return "", 0, err
		case exit != 0:
			return "", 0, mgmtenv.Refuse(code, "the step exited %d; the job's log holds its output", exit)
		}

		return msg, 0, nil
	}
}

// render names the bloc's envs and repositories from its enrollment and
// config. It writes nothing.
func (x *teardownRun) render(context.Context) (string, int, error) {
	bloc, err := x.d.bloc()
	if err != nil {
		return "", 0, mgmtenv.Refuse(codeTeardownConfigMissing, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	cfg, err := x.t.blocConfig(bloc)
	if err != nil {
		return "", 0, mgmtenv.Refuse(codeTeardownConfigMissing, "the bloc config of %s cannot be loaded, and it names the bloc's secrets backend", bloc)
	}

	backend := cfg.backend
	if !genesisEnvName.MatchString(bloc) || !genesisEnvName.MatchString(backend) || strings.Contains(backend, "..") {
		return "", 0, mgmtenv.Refuse(codeTeardownConfigMissing, "the bloc %s or its secrets backend %s is not a name Genesis takes", quote(bloc), quote(backend))
	}

	x.bloc, x.backend, x.keep = bloc, backend, cfg.keep
	x.mgmt, x.ocf = bloc+"-mgmt", bloc+"-ocf"
	x.repo = x.repoDir(mgmtRepo)
	x.rendered.Env = x.mgmt
	x.dir = filepath.Join(x.d.stateHome, tdState, bloc)
	x.dry = x.t.dryRun != nil && x.t.dryRun()

	held, err := fileExists(filepath.Join(x.repo, ".genesis"))
	if err != nil || !held {
		return "", 0, mgmtenv.Refuse(codeTeardownConfigMissing, "the deployments directory has no %s repository, which holds the envs of both directors", mgmtRepo)
	}

	msg := fmt.Sprintf("%s acts on bloc %s, whose envs are %s and %s and whose vault is %s", x.verb, bloc, x.mgmt, x.ocf, backend)
	if x.dry {
		msg += "; this is a dry run, so no step destroys anything"
	}

	return msg, 0, nil
}

// repoDir is the directory of the named repository.
func (x *teardownRun) repoDir(name string) string {
	return filepath.Join(x.d.genesis.deployments, name)
}

// claim takes the bloc's teardown lock for the rest of the run, and refuses
// while genesis acts on either env.
func (x *teardownRun) claim() error {
	err := os.MkdirAll(x.dir, 0o700)
	if err != nil {
		return stepFailed(fmt.Errorf("make the teardown state directory of %s: %w", x.bloc, err))
	}

	f, err := os.OpenFile(filepath.Join(x.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the bloc's own lock under ocfp's state home
	if err != nil {
		return stepFailed(fmt.Errorf("open the teardown lock of %s: %w", x.bloc, err))
	}

	// An earlier run that was killed never gave its lock back, and a
	// process it forked keeps the lock until that process execs, so a lock
	// that frees within tdLockWait is not a busy bloc.
	for waited := time.Duration(0); ; waited += tdLockPoll {
		err = lockOut(f)
		if err == nil {
			break
		}

		if waited >= tdLockWait {
			_ = f.Close()

			return mgmtenv.Refuse(codeTeardownBusy, "another teardown verb for bloc %s holds its lock", x.bloc)
		}

		time.Sleep(tdLockPoll)
	}

	x.unlock = func() { unlockClose(f) }

	procs, err := x.d.procs()
	if err != nil {
		return stepFailed(fmt.Errorf("list the host's processes: %w", err))
	}

	for _, p := range procs {
		if p.pid == x.d.self || x.d.aside != nil && x.d.aside(p.pid) {
			continue
		}

		for _, env := range []string{x.mgmt, x.ocf} {
			if actsOnEnv(p, env, x.repo) {
				return mgmtenv.Refuse(codeTeardownBusy, "genesis is running for %s as process %d, so this run leaves the bloc alone", env, p.pid)
			}
		}
	}

	return nil
}

// mgmtDirector and ocfDirector are the bloc's two directors.
func (x *teardownRun) mgmtDirector() tdDirector {
	return tdDirector{label: "the mgmt director", env: x.mgmt, direct: x.direct}
}

func (x *teardownRun) ocfDirector() tdDirector {
	return tdDirector{label: "the OCF director", env: x.ocf, self: true}
}

// genesisIn runs `genesis <env> <args...>` in repo for the step, with its
// standard output going to stdout when that is set and to the job's log
// otherwise.
func (x *teardownRun) genesisIn(ctx context.Context, step, repo, env string, stdout io.Writer, args ...string) (int, error) {
	r := x.d.genesis
	r.step, r.args, r.env, r.stdout, r.stderr = step, args, env, stdout, nil

	path, err := r.lookPath("genesis")
	if err != nil {
		return 1, x.j.Log("stderr", "genesis is not on this host's PATH: "+quote(err.Error()))
	}

	err = tidySafeTargets(ctx, x.j, step, r.tidy)
	if err != nil {
		return 0, err
	}

	// The last safe point before genesis starts. After it, a cancel has to
	// stop genesis itself.
	err = x.j.Checkpoint()
	if err != nil {
		return 0, err
	}

	return r.runGenesis(ctx, x.j, path, genesisTarget{name: env, dir: repo})
}

// boshArgs are the arguments of `genesis <env> bosh` that reach director d.
func boshArgs(d tdDirector, args ...string) []string {
	out := []string{"bosh"}
	if d.self {
		out = append(out, "--self")
	}

	return append(out, args...)
}

// boshDo runs a bosh command on director d for the step, with its output
// going to the job's log, and returns its exit code.
func (x *teardownRun) boshDo(ctx context.Context, step string, d tdDirector, args ...string) (int, error) {
	if d.direct != nil {
		return x.boshDirect(ctx, step, d.direct, x.dir, nil, args...)
	}

	return x.genesisIn(ctx, step, x.repo, d.env, nil, boshArgs(d, args...)...)
}

// list runs a bosh list command on director d for the step and returns the
// rows of its --json output. A director that does not answer is a refusal
// with code.
func (x *teardownRun) list(ctx context.Context, step string, d tdDirector, code string, args ...string) ([]map[string]any, error) {
	var (
		buf  boundedBuffer
		exit int
		err  error
		how  = "genesis " + d.env + " bosh"
	)

	if d.direct != nil {
		how = "bosh"
		exit, err = x.boshDirect(ctx, step, d.direct, x.dir, &buf, append(slices.Clone(args), "--json")...)
	} else {
		exit, err = x.genesisIn(ctx, step, x.repo, d.env, &buf, append(boshArgs(d, args...), "--json")...)
	}

	if err != nil {
		return nil, err
	}

	if exit != 0 {
		return nil, mgmtenv.Refuse(code, "%s does not answer: %s %s exited %d; the job's log holds its output", d.label, how, strings.Join(args, " "), exit)
	}

	if buf.over {
		return nil, stepFailed(fmt.Errorf("the output of bosh %s from %s is larger than the step reads", strings.Join(args, " "), d.label))
	}

	rows, err := boshRows(buf.Bytes())
	if err != nil {
		return nil, stepFailed(err)
	}

	return rows, nil
}

// listNames lists the deployments director d holds.
func (x *teardownRun) listNames(ctx context.Context, step string, d tdDirector, code string) ([]string, error) {
	listed, _, err := x.listDeployments(ctx, step, d, code)

	return listed, err
}

// listDeployments lists the deployments director d holds, and those of
// them that hold the bosh release, which are directors.
func (x *teardownRun) listDeployments(ctx context.Context, step string, d tdDirector, code string) ([]string, []string, error) {
	rows, err := x.list(ctx, step, d, code, "deployments")
	if err != nil {
		return nil, nil, err
	}

	var dirs []string

	for _, r := range rows {
		if holdsBoshRelease(rowString(r, "release_s")) {
			dirs = append(dirs, rowString(r, "name"))
		}
	}

	return rowValues(rows, "name"), dirs, nil
}

// holdsBoshRelease reports whether releases, the release_s column of bosh
// deployments, which names each release as name/version on a line of its
// own, names the bosh release.
func holdsBoshRelease(releases string) bool {
	for _, r := range strings.Fields(releases) {
		if name, _, _ := strings.Cut(r, "/"); name == "bosh" {
			return true
		}
	}

	return false
}

// listOrphans lists the CIDs of the orphaned disks director d holds that
// the sweep deletes, which are all but those of a deployment the bloc
// keeps.
func (x *teardownRun) listOrphans(ctx context.Context, step string, d tdDirector, code string) ([]string, error) {
	free, _, err := x.listAllOrphans(ctx, step, d, code)

	return free, err
}

// listAllOrphans lists the orphaned disks director d holds: the CIDs of
// those the sweep deletes, and those of a deployment the bloc keeps, as
// "<cid>, which belongs to <deployment>".
func (x *teardownRun) listAllOrphans(ctx context.Context, step string, d tdDirector, code string) ([]string, []string, error) {
	rows, err := x.list(ctx, step, d, code, "disks", "--orphaned")
	if err != nil {
		return nil, nil, err
	}

	var free, kept []string

	for _, r := range rows {
		cid, dep := rowString(r, "disk_cid"), rowString(r, "deployment")

		switch {
		case cid == "":
		case x.kept(dep):
			kept = append(kept, cid+", which belongs to "+dep)
		default:
			free = append(free, cid)
		}
	}

	return free, kept, nil
}

// rowValues are the values at key of each row that has one.
func rowValues(rows []map[string]any, key string) []string {
	var out []string

	for _, r := range rows {
		if v := rowString(r, key); v != "" {
			out = append(out, v)
		}
	}

	return out
}

// gather reads what the directors list, into the run's inventory. Once the
// mgmt director is gone by teardown.mgmt-bosh, nothing is left to ask. The
// OCF director is asked only while the mgmt director lists it. With
// orphans set, it also lists each director's orphaned disks. A director
// that does not answer is a refusal with code.
func (x *teardownRun) gather(ctx context.Context, step, code string, orphans bool) error {
	deleted, err := fileExists(filepath.Join(x.dir, tdMgmtDeletedName))
	if err != nil {
		return stepFailed(err)
	}

	if deleted {
		x.inv = tdInventory{deleted: true, ocfGone: true, orphansRead: orphans}

		return nil
	}

	inv := tdInventory{orphansRead: orphans}

	inv.mgmt, inv.mgmtDirs, err = x.listDeployments(ctx, step, x.mgmtDirector(), code)
	if err != nil {
		return err
	}

	inv.ocfGone = !slices.Contains(inv.mgmt, x.ocfBosh().dep)

	// Once the mgmt director is reached without Genesis, the OCF director
	// is not asked: its preflight then refuses on its deployment alone.
	if !inv.ocfGone && x.direct == nil {
		inv.ocf, inv.ocfDirs, err = x.listDeployments(ctx, step, x.ocfDirector(), code)
		if err != nil {
			return err
		}
	}

	if orphans {
		inv.mgmtOrphans, inv.mgmtKeptOrphans, err = x.listAllOrphans(ctx, step, x.mgmtDirector(), code)
		if err != nil {
			return err
		}

		if !inv.ocfGone && x.direct == nil {
			inv.ocfOrphans, inv.ocfKeptOrphans, err = x.listAllOrphans(ctx, step, x.ocfDirector(), code)
			if err != nil {
				return err
			}
		}
	}

	x.inv = inv

	return nil
}

// The subjects of each verb that terminates through Genesis.
func (x *teardownRun) ocfSubject(kit string) tdSubject {
	return tdSubject{dep: x.ocf + "-" + kit, repo: kit, env: x.ocf, on: x.ocfDirector()}
}

func (x *teardownRun) mgmtSubject(kit string) tdSubject {
	return tdSubject{dep: x.mgmt + "-" + kit, repo: kit, env: x.mgmt, on: x.mgmtDirector()}
}

func (x *teardownRun) ocfAddons() []tdSubject {
	return []tdSubject{x.ocfSubject("autoscaler"), x.ocfSubject("scheduler")}
}

func (x *teardownRun) cfSubject() tdSubject { return x.ocfSubject("cf") }

func (x *teardownRun) blacksmithSubject() tdSubject { return x.ocfSubject("blacksmith") }

func (x *teardownRun) mgmtServices() []tdSubject {
	out := make([]tdSubject, 0, len(tdMgmtServiceKits))
	for _, kit := range tdMgmtServiceKits {
		out = append(out, x.mgmtSubject(kit))
	}

	return out
}

// ocfBosh is the OCF director's own deployment, on the mgmt director.
func (x *teardownRun) ocfBosh() tdSubject {
	return tdSubject{dep: x.ocf + "-bosh", repo: mgmtRepo, env: x.ocf, on: x.mgmtDirector()}
}

// openbao is the mgmt vault's deployment, on the mgmt director.
func (x *teardownRun) openbao() tdSubject { return x.mgmtSubject(x.backend) }

// listed reports whether the inventory lists s.
func (x *teardownRun) listed(s tdSubject) bool {
	if s.on.self {
		return !x.inv.ocfGone && slices.Contains(x.inv.ocf, s.dep)
	}

	return !x.inv.deleted && slices.Contains(x.inv.mgmt, s.dep)
}

// listedDeps are the deployments of subjects that the inventory lists.
func (x *teardownRun) listedDeps(subjects ...tdSubject) []string {
	var out []string

	for _, s := range subjects {
		if x.listed(s) {
			out = append(out, s.dep)
		}
	}

	return out
}

// ocfStrays are the deployments the OCF director lists that no unwind verb
// names and the bloc does not keep, which are Blacksmith's service
// instances when all is well.
func (x *teardownRun) ocfStrays() []string {
	if x.inv.ocfGone {
		return nil
	}

	known := []string{x.blacksmithSubject().dep, x.cfSubject().dep}
	for _, s := range x.ocfAddons() {
		known = append(known, s.dep)
	}

	var out []string

	for _, d := range x.inv.ocf {
		if !slices.Contains(known, d) && !x.kept(d) {
			out = append(out, d)
		}
	}

	return out
}

// mgmtStrays are the deployments the mgmt director lists that no unwind
// verb names and the bloc does not keep.
func (x *teardownRun) mgmtStrays() []string {
	if x.inv.deleted {
		return nil
	}

	known := []string{x.ocfBosh().dep, x.openbao().dep}
	for _, s := range x.mgmtServices() {
		known = append(known, s.dep)
	}

	var out []string

	for _, d := range x.inv.mgmt {
		if !slices.Contains(known, d) && !x.kept(d) {
			out = append(out, d)
		}
	}

	return out
}

// tdOrder is the unwind's order, which teardown.plan reports in and each
// preflight checks against. Blacksmith goes before CF: genesis renders
// Blacksmith's manifest to clean up its secrets, configs, and network
// claims after the terminate, and the kit's cf-haproxy-ca feature reads
// CF's exodus data and the haproxy CA under CF's secrets for that render,
// which CF's own terminate removes. The cf kit trusts Blacksmith's CA only
// while Blacksmith's exodus data holds it, so CF renders without it.
//
//nolint:gochecknoglobals // a fixed list the verbs read
var tdOrder = []string{
	verbTeardownStratos, verbTeardownOCFAddons, verbTeardownBlacksmith, verbTeardownCF,
	verbTeardownMgmtServices, verbTeardownSweepDirectors, verbTeardownOCFBosh,
	verbTeardownRescue, verbTeardownMgmtVault, verbTeardownSweepMgmtDirector, verbTeardownMgmtBosh,
}

// leftovers is what the verbs before verb should have removed and the
// inventory still lists. An orphaned disk counts only for the verb right
// after a sweep, since each later terminate makes new ones that the next
// sweep removes.
func (x *teardownRun) leftovers(verb string) ([]tdLeft, error) {
	at := slices.Index(tdOrder, verb)

	var out []tdLeft

	add := func(v string, what ...string) {
		for _, w := range what {
			out = append(out, tdLeft{verb: v, what: w})
		}
	}

	stratos, err := x.stratosWork()
	if err != nil {
		return nil, err
	}

	before := func(v string) bool { return slices.Index(tdOrder, v) < at }

	if before(verbTeardownStratos) {
		add(verbTeardownStratos, stratos...)
	}

	if before(verbTeardownOCFAddons) {
		add(verbTeardownOCFAddons, x.listedDeps(x.ocfAddons()...)...)
	}

	if before(verbTeardownBlacksmith) {
		add(verbTeardownBlacksmith, x.listedDeps(x.blacksmithSubject())...)
		add(verbTeardownBlacksmith, x.ocfStrays()...)
	}

	if before(verbTeardownCF) {
		add(verbTeardownCF, x.listedDeps(x.cfSubject())...)
	}

	if before(verbTeardownMgmtServices) {
		add(verbTeardownMgmtServices, x.listedDeps(x.mgmtServices()...)...)
		add(verbTeardownMgmtServices, x.mgmtStrays()...)
	}

	// Once the OCF director's deployment is gone, an orphan on the mgmt
	// director is its persistent disk, which ocf-bosh's own sweep deletes.
	if verb == verbTeardownOCFBosh && !x.inv.ocfGone {
		add(verbTeardownSweepDirectors, x.orphanLines()...)
	}

	if before(verbTeardownOCFBosh) {
		add(verbTeardownOCFBosh, x.listedDeps(x.ocfBosh())...)
	}

	if before(verbTeardownMgmtVault) {
		add(verbTeardownMgmtVault, x.listedDeps(x.openbao())...)

		held, err := x.migratedHeld()
		if err != nil {
			return nil, err
		}

		if held {
			add(verbTeardownMgmtVault, "the bloc's vault-migrated marker")
		}
	}

	if verb == verbTeardownMgmtBosh && x.inv.orphansRead {
		add(verbTeardownSweepMgmtDirector, prefixAll("orphaned disk ", x.inv.mgmtOrphans)...)
	}

	return out, nil
}

// orphanLines names each orphaned disk the inventory holds, with its
// director.
func (x *teardownRun) orphanLines() []string {
	if !x.inv.orphansRead {
		return nil
	}

	out := prefixAll("orphaned disk on the OCF director ", x.inv.ocfOrphans)

	return append(out, prefixAll("orphaned disk on the mgmt director ", x.inv.mgmtOrphans)...)
}

// prefixAll is each of names after prefix.
func prefixAll(prefix string, names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, prefix+n)
	}

	return out
}

// checkOrder refuses while the verb would remove a director that lists a
// deployment the bloc keeps, or while an earlier verb has something left.
func (x *teardownRun) checkOrder() error {
	err := x.checkKept()
	if err != nil {
		return err
	}

	left, err := x.leftovers(x.verb)
	if err != nil {
		return err
	}

	if len(left) == 0 {
		return nil
	}

	first := left[0].verb

	var what []string

	for _, l := range left {
		if l.verb == first {
			what = append(what, l.what)
		}
	}

	return mgmtenv.Refuse(codeTeardownOrder, "%s comes before %s and has not finished, since %s still remains; run the unwind in order",
		first, x.verb, names(what))
}

// checkRepos refuses when a listed subject has no repository to terminate
// it from.
func (x *teardownRun) checkRepos(subjects ...tdSubject) error {
	for _, s := range subjects {
		if !x.listed(s) {
			continue
		}

		held, err := fileExists(filepath.Join(x.repoDir(s.repo), ".genesis"))
		if err != nil || !held {
			return mgmtenv.Refuse(codeTeardownPreflightFailed, "%s lists %s, but the deployments directory has no %s repository to terminate it from",
				s.on.label, s.dep, s.repo)
		}
	}

	return nil
}

// terminate terminates each listed subject in turn and decides each one by
// asking its director, never by genesis's exit code, which is 1 in cases
// that succeed. A subject already gone is skipped. A dry run names what it
// would terminate and changes nothing.
func (x *teardownRun) terminate(ctx context.Context, subjects ...tdSubject) (string, int, error) {
	var done, gone []string

	for _, s := range subjects {
		if !x.listed(s) {
			gone = append(gone, s.dep)

			continue
		}

		if x.dry {
			done = append(done, s.dep)

			continue
		}

		err := x.terminateOne(ctx, s)
		if err != nil {
			return "", 0, err
		}

		done = append(done, s.dep)
	}

	switch {
	case len(done) == 0:
		return fmt.Sprintf("skipped, since no director lists %s any more", names(gone)), 0, nil
	case x.dry:
		return fmt.Sprintf("dry run: would terminate %s with genesis terminate -y, and changed nothing", names(done)), 0, nil
	case len(gone) > 0:
		return fmt.Sprintf("terminated %s; %s was gone already", names(done), names(gone)), 0, nil
	}

	return "terminated " + names(done), 0, nil
}

// terminateOne runs `genesis <env> terminate -y` in the subject's
// repository and refuses unless its director then no longer lists it.
func (x *teardownRun) terminateOne(ctx context.Context, s tdSubject) error {
	exit, err := x.genesisIn(ctx, tdStepTerminate, x.repoDir(s.repo), s.env, nil, "terminate", "-y")
	if err != nil {
		return err
	}

	listed, err := x.listNames(ctx, tdStepTerminate, s.on, codeTeardownTerminateFailed)
	if err != nil {
		return err
	}

	if slices.Contains(listed, s.dep) {
		return mgmtenv.Refuse(codeTeardownTerminateFailed, "genesis %s terminate exited %d in the %s repository, and %s still lists %s; the job's log holds its output",
			s.env, exit, s.repo, s.on.label, s.dep)
	}

	x.forget(s)

	if exit != 0 {
		return x.j.Log("stdout", fmt.Sprintf("genesis %s terminate exited %d in the %s repository, but %s no longer lists %s, so the terminate succeeded",
			s.env, exit, s.repo, s.on.label, s.dep))
	}

	return nil
}

// forget drops a terminated subject from the inventory.
func (x *teardownRun) forget(s tdSubject) {
	drop := func(list []string) []string {
		return slices.DeleteFunc(slices.Clone(list), func(d string) bool { return d == s.dep })
	}

	if s.on.self {
		x.inv.ocf = drop(x.inv.ocf)
	} else {
		x.inv.mgmt = drop(x.inv.mgmt)
	}
}

// verifyGone asks the directors again and refuses while either still lists
// one of subjects.
func (x *teardownRun) verifyGone(ctx context.Context, subjects ...tdSubject) error {
	err := x.gather(ctx, tdStepVerify, codeTeardownVerifyFailed, false)
	if err != nil {
		return err
	}

	left := x.listedDeps(subjects...)
	if len(left) > 0 {
		return mgmtenv.Refuse(codeTeardownVerifyFailed, "the directors still list %s", names(left))
	}

	return nil
}

// finish ends a verify that passed. It removes the gate markers at paths
// and retires the records in each of dirs, so that a rebuild never reads a
// stale one, and returns the step's message. A dry run removes nothing.
func (x *teardownRun) finish(what string, paths, dirs []string) (string, int, error) {
	if x.dry {
		return "dry run: changed nothing, so nothing was verified", 0, nil
	}

	removed, err := removeMarkers(paths)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	for _, dir := range dirs {
		var n []string

		n, err = retireRecords(dir, x.t.now())
		if err != nil {
			return "", 0, stepFailed(err)
		}

		removed = append(removed, n...)
	}

	msg := what
	if len(removed) > 0 {
		msg += "; removed or retired the markers " + strings.Join(removed, ", ")
	}

	return msg, 0, nil
}

// removeMarkers removes each marker that exists, and returns their paths.
func removeMarkers(paths []string) ([]string, error) {
	var out []string

	for _, p := range paths {
		err := os.Remove(p)

		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return out, fmt.Errorf("remove the marker %s: %w", p, err)
		default:
			out = append(out, p)
		}
	}

	return out, nil
}

// retireRecords renames each entry of dir but its lock and those already
// retired, so the record of what was there stays but no reader finds it
// under its own name. A dir that does not exist holds nothing to retire.
func retireRecords(dir string, now time.Time) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}

	suffix := tdRetiredSuffix + now.UTC().Format(tdTimeFormat)

	var out []string

	for _, e := range entries {
		if e.Name() == "lock" || strings.Contains(e.Name(), tdRetiredSuffix) {
			continue
		}

		from := filepath.Join(dir, e.Name())

		err = os.Rename(from, from+suffix)
		if err != nil {
			return out, fmt.Errorf("retire %s: %w", from, err)
		}

		out = append(out, from)
	}

	return out, nil
}

// migratedMarker is the bloc's vault-migrated marker, which ocfp reads to
// resolve the bloc's mgmt vault before its inception vault.
func (x *teardownRun) migratedMarker() string {
	return filepath.Join(x.d.stateHome, x.bloc, vault.MigratedMarkerName)
}

// migratedHeld reports whether the bloc's vault-migrated marker exists.
func (x *teardownRun) migratedHeld() (bool, error) {
	held, err := fileExists(x.migratedMarker())
	if err != nil {
		return false, stepFailed(err)
	}

	return held, nil
}

// stateFile is a path under the state home's directory of kind, for env.
func (x *teardownRun) stateFile(kind, env, name string) string {
	return filepath.Join(x.d.stateHome, kind, env, name)
}

// hostTeardown is the teardown verbs on the host they run on.
func hostTeardown() teardownDeploy {
	return teardownDeploy{
		blocDeploy: hostBlocDeploy(tdBudget, nil),
		blocConfig: hostTeardownConfig,
		dryRun:     func() bool { return os.Getenv(envTeardownDryRun) == "true" },
		stray:      func() (string, string) { return os.Getenv(envTeardownStray), os.Getenv(envTeardownStrayDirector) },
		now:        time.Now,
		cf:         hostCFDeploy,
		broker:     hostBrokerRecords{},
		home:       os.UserHomeDir,
		persistent: offRootFilesystem,
		targets:    hostTargets{},
		tries:      60,
		pause:      10 * time.Second,
	}
}

// hostTeardownConfig reads the bloc's secrets backend and teardown
// section from its config.
func hostTeardownConfig(bloc string) (tdBlocConfig, error) {
	cfg, err := config.LoadWithParams("", bloc)
	if err != nil {
		return tdBlocConfig{}, fmt.Errorf("load the bloc config: %w", err)
	}

	return tdBlocConfig{backend: cfg.SecretsBackendName(), keep: cfg.Teardown}, nil
}
