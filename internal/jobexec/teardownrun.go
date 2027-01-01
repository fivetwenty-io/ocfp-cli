package jobexec

import (
	"cmp"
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

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/marker"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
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

// tdConfigTypes are the types of the configs genesis gives an env and
// removes once it has terminated the env's deployment.
//
//nolint:gochecknoglobals // a fixed list the verbs read
var tdConfigTypes = []string{"cloud", "runtime", "cpi"}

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

	// pve reads the Proxmox VE API that the rescued manifest and vars name,
	// for a VM that the mgmt director left behind.
	pve func(pvepool.Conn) (leftover.Getter, error)

	// targets opens the host's safe targets: the bloc's own vault for the
	// rescue, and the inception vault, which must answer before the mgmt
	// vault goes.
	targets migrateTargets

	// dial connects to addr once and closes the connection again. Its
	// error is the dialer's own.
	dial func(ctx context.Context, addr string) error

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

	// orphansRead is set once the orphaned disks were listed for a verb
	// that checks them, and mgmtOrphans and ocfOrphans are the
	// CIDs of each director's orphaned disks that the sweep deletes.
	orphansRead             bool
	mgmtOrphans, ocfOrphans []string

	// mgmtKeptOrphans and ocfKeptOrphans are each director's orphaned
	// disks of a deployment the bloc keeps, which the teardown never
	// deletes, as "<cid>, which belongs to <deployment>".
	mgmtKeptOrphans, ocfKeptOrphans []string

	// mgmtConfigs and ocfConfigs are the configs each director holds.
	mgmtConfigs, ocfConfigs []tdConfig
}

// tdConfig is a config a director holds, by its type and name.
type tdConfig struct {
	typ, name string
}

// tdHeld is a config, the director that holds it, and why the verb that
// removes it owns it, as a clause such as "which genesis left".
type tdHeld struct {
	on  tdDirector
	cfg tdConfig
	why string
}

// String names the config and its director, as "cloud config <name> on
// the OCF director".
func (h tdHeld) String() string {
	return h.cfg.typ + " config " + h.cfg.name + " on " + h.on.label
}

// heldNames names each of held.
func heldNames(held []tdHeld) string {
	out := make([]string, 0, len(held))
	for _, h := range held {
		out = append(out, h.String())
	}

	return names(out)
}

// heldWhy names each of held with why it was there, grouping the configs
// that share a reason.
func heldWhy(held []tdHeld) string {
	var (
		whys  []string
		group = map[string][]tdHeld{}
	)

	for _, h := range held {
		if _, ok := group[h.why]; !ok {
			whys = append(whys, h.why)
		}

		group[h.why] = append(group[h.why], h)
	}

	parts := make([]string, 0, len(whys))
	for _, why := range whys {
		parts = append(parts, heldNames(group[why])+", "+why)
	}

	return strings.Join(parts, "; and the ")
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

// configName is the name genesis gives each config of the subject's env,
// <env>.<type>, where the type is the env's kit, which names the
// repository the env is in.
func (s tdSubject) configName() string { return s.env + "." + s.repo }

// tdGenesisLeft is why a verb owns a config genesis names <env>.<kit>,
// which genesis removes once the deployment is gone, unless its terminate
// stops early.
const tdGenesisLeft = "which genesis left"

// ownedExtra is a config the subject's verb removes once the subject is
// gone that genesis's terminate never removes, with why the verb owns it.
type ownedExtra struct {
	cfg tdConfig
	why string
}

// extraConfigs are the configs the subject's verb removes that genesis's
// terminate never does. A director env of the bosh kit, whose cpi-config
// hook makes one, has its CPI in a cpi config on its parent director
// named <env>.<iaas>.bosh, which holds that CPI alone. CF's verb owns the
// runtime config of bosh-dns aliases that cf.create and the services tier
// give the OCF director for CF's domains, since every service goes before
// CF.
func (s tdSubject) extraConfigs() []ownedExtra {
	switch s.repo {
	case mgmtRepo:
		return []ownedExtra{{
			cfg: tdConfig{typ: "cpi", name: s.env + "." + cfIaaS + "." + s.repo},
			why: "which genesis made for the CPI of " + s.env,
		}}
	case "cf":
		return []ownedExtra{{
			cfg: tdConfig{typ: "runtime", name: blocenv.DNSAliasesConfig},
			why: "which ocfp gave it for CF's domains",
		}}
	}

	return nil
}

// ownsConfig reports whether c is a config the subject's verb removes once
// the subject is gone, and why: one of the <env>.<kit> configs genesis
// makes, or one of the subject's extraConfigs.
func (s tdSubject) ownsConfig(c tdConfig) (string, bool) {
	if c.name == s.configName() && slices.Contains(tdConfigTypes, c.typ) {
		return tdGenesisLeft, true
	}

	for _, e := range s.extraConfigs() {
		if e.cfg == c {
			return e.why, true
		}
	}

	return "", false
}

// tdFailed is a subject whose genesis terminate exited nonzero after its
// director stopped listing it, and that exit code.
type tdFailed struct {
	s    tdSubject
	exit int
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
// code. A teardown refusal passes as it is, and so does that of a marker
// which cannot be read. Any other refusal, such as one from a CF step the
// verb reuses, keeps its reason under code. A failed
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
		case errors.As(err, &refusal) && (strings.HasPrefix(refusal.Code, "TEARDOWN_") || refusal.Code == blocenv.CodeVaultMarkerUnreadable):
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
// while genesis acts on either env, or a create-env of the mgmt env runs.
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

			// A change of one environment of the bloc shares this lock.
			return mgmtenv.Refuse(codeTeardownBusy, "another job holds the teardown lock of bloc %s, either a teardown or a job that is changing one of its environments", x.bloc)
		}

		time.Sleep(tdLockPoll)
	}

	x.unlock = func() { unlockClose(f) }

	err = x.claimEnvs()
	if err != nil {
		return err
	}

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

	// A dry run changes nothing, so it may go on beside a create-env.
	if x.dry {
		return nil
	}

	// Only the mgmt director is built by create-env. The claim comes before
	// anything this run starts, so its own delete-env is never listed here.
	paths := mgmtPaths{env: x.mgmt, repo: x.repo, state: mgmtStateDir(x.d.stateHome, x.mgmt)}

	err = checkNoCreateEnv(codeTeardownBusy, x.d.boshProcs, x.d.self, x.d.aside, paths, x.workFile(paths.stateName()))
	if err != nil {
		return stepFailed(err)
	}

	return nil
}

// claimEnvs takes the lock that each create and update verb of the bloc
// holds, for the rest of the run, and refuses while one is held. Its hold is
// shared, which keeps those verbs out and does not read as a build of the
// mgmt director to the inventory. A change of a single environment shares
// the bloc's own teardown lock instead. A lock whose directory is not there
// belongs to a part of the bloc that no verb built.
func (x *teardownRun) claimEnvs() error {
	for _, dir := range [][2]string{
		{"mgmt", x.mgmt}, {"ocf", x.ocf}, {cfState, x.ocf}, {vaultState, x.mgmt}, {servicesState, x.mgmt}, {servicesState, x.ocf},
	} {
		f, err := os.OpenFile(filepath.Join(x.d.stateHome, dir[0], dir[1], "lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return stepFailed(fmt.Errorf("open the %s lock of %s: %w", dir[0], dir[1], err))
		}

		err = tryLock(context.Background(), f, lockShared)
		if err != nil {
			_ = f.Close()

			return mgmtenv.Refuse(codeTeardownBusy, "a job that builds or updates %s holds its %s lock, so this run leaves the bloc alone", dir[1], dir[0])
		}

		outer := x.unlock
		x.unlock = func() {
			unlockClose(f)
			outer()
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

	if boshinventory.LoginRefused(exit, buf.Bytes()) {
		return nil, x.refuseLogin(code, d)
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

// refuseLogin refuses because director d answered and did not let the login
// read what the teardown asked for. A preflight's code for a director that
// is down does not fit that, and teardown.mgmt-bosh reads that code as a
// director that is gone.
func (x *teardownRun) refuseLogin(code string, d tdDirector) error {
	if code == codeTeardownDirectorDown {
		code = codeTeardownPreflightFailed
	}

	return mgmtenv.Refuse(code, "%s answers, but the login that ocfp uses may not see everything on it, so %s can't tell what is left; give ocfp a login with bosh.admin on that director, then retry",
		d.label, x.verb)
}

// listNames lists the deployments director d holds, for a step that has
// just deleted one. It lists the orphaned disks too, since only that proves
// the list whole, as readDirector says.
func (x *teardownRun) listNames(ctx context.Context, step string, d tdDirector, code string) ([]string, error) {
	listed, _, err := x.listDeployments(ctx, step, d, code)
	if err != nil {
		return nil, err
	}

	_, _, err = x.listAllOrphans(ctx, step, d, code)
	if err != nil {
		return nil, err
	}

	return listed, nil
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

// listConfigs lists the configs director d holds, the latest of each type
// and name.
func (x *teardownRun) listConfigs(ctx context.Context, step string, d tdDirector, code string) ([]tdConfig, error) {
	rows, err := x.list(ctx, step, d, code, "configs")
	if err != nil {
		return nil, err
	}

	var out []tdConfig

	for _, r := range rows {
		if c := (tdConfig{typ: rowString(r, "type"), name: rowString(r, "name")}); c.typ != "" && c.name != "" {
			out = append(out, c)
		}
	}

	return out, nil
}

// configsOf are the configs the inventory holds for director d.
func (x *teardownRun) configsOf(d tdDirector) []tdConfig {
	if d.self {
		return x.inv.ocfConfigs
	}

	return x.inv.mgmtConfigs
}

// readConfigs lists the configs of each of dirs again, into the inventory,
// for the step. Each refusal has code.
func (x *teardownRun) readConfigs(ctx context.Context, step, code string, dirs []tdDirector) error {
	for _, d := range dirs {
		cfgs, err := x.listConfigs(ctx, step, d, code)
		if err != nil {
			return err
		}

		if d.self {
			x.inv.ocfConfigs = cfgs
		} else {
			x.inv.mgmtConfigs = cfgs
		}
	}

	return nil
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

// tdHoldings is what one director lists.
type tdHoldings struct {
	// deps are its deployments, and dirs those that hold the bosh release.
	deps, dirs []string

	// orphans are its orphaned disks that the sweep deletes, and
	// keptOrphans those of a deployment the bloc keeps.
	orphans, keptOrphans []string

	configs []tdConfig
}

// readDirector reads what director d lists, and refuses with code when it
// cannot read all of it.
//
// It reads the orphaned disks for every verb, because that read proves the
// list of deployments whole. A director leaves out of that list what the
// login may not read, and it says nothing of it. It lets only its admin
// list the orphaned disks, and its admin sees every deployment. So nothing
// counts as gone on the word of a list before this read has succeeded.
func (x *teardownRun) readDirector(ctx context.Context, step, code string, d tdDirector) (tdHoldings, error) {
	var (
		out tdHoldings
		err error
	)

	out.deps, out.dirs, err = x.listDeployments(ctx, step, d, code)
	if err != nil {
		return tdHoldings{}, err
	}

	out.orphans, out.keptOrphans, err = x.listAllOrphans(ctx, step, d, code)
	if err != nil {
		return tdHoldings{}, err
	}

	out.configs, err = x.listConfigs(ctx, step, d, code)
	if err != nil {
		return tdHoldings{}, err
	}

	return out, nil
}

// gather reads what the directors list, into the run's inventory. Once the
// mgmt director is gone by teardown.mgmt-bosh, nothing is left to ask. The
// OCF director is asked only while the mgmt director lists it. With
// orphans set, the inventory also holds each director's orphaned disks. A
// director that does not answer, or that may be hiding something, is a
// refusal with code.
func (x *teardownRun) gather(ctx context.Context, step, code string, orphans bool) error {
	deleted, err := fileExists(filepath.Join(x.dir, tdMgmtDeletedName))
	if err != nil {
		return stepFailed(err)
	}

	if deleted {
		x.inv = tdInventory{deleted: true, ocfGone: true, orphansRead: orphans}

		return nil
	}

	mgmt, err := x.readDirector(ctx, step, code, x.mgmtDirector())
	if err != nil {
		return err
	}

	ocfGone := !slices.Contains(mgmt.deps, x.ocfBosh().dep)

	var ocf tdHoldings

	// Once the mgmt director is reached without Genesis, the OCF director
	// is not asked: its preflight then refuses on its deployment alone.
	if !ocfGone && x.direct == nil {
		ocf, err = x.readDirector(ctx, step, code, x.ocfDirector())
		if err != nil {
			return err
		}
	}

	x.inv = tdInventory{
		mgmt: mgmt.deps, mgmtDirs: mgmt.dirs, mgmtConfigs: mgmt.configs,
		ocfGone: ocfGone, ocf: ocf.deps, ocfDirs: ocf.dirs, ocfConfigs: ocf.configs,
		orphansRead: orphans,
	}

	if orphans {
		x.inv.mgmtOrphans, x.inv.mgmtKeptOrphans = mgmt.orphans, mgmt.keptOrphans
		x.inv.ocfOrphans, x.inv.ocfKeptOrphans = ocf.orphans, ocf.keptOrphans
	}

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

// terminated are the subjects verb terminates through genesis.
func (x *teardownRun) terminated(verb string) []tdSubject {
	switch verb {
	case verbTeardownOCFAddons:
		return x.ocfAddons()
	case verbTeardownBlacksmith:
		return []tdSubject{x.blacksmithSubject()}
	case verbTeardownCF:
		return []tdSubject{x.cfSubject()}
	case verbTeardownMgmtServices:
		return x.mgmtServices()
	case verbTeardownOCFBosh:
		return []tdSubject{x.ocfBosh()}
	case verbTeardownMgmtVault:
		return []tdSubject{x.openbao()}
	}

	return nil
}

// ownedConfigs are the configs left on a director that verb removes, as
// the inventory holds them: each config genesis names for the env of a
// subject the verb terminates, once the director no longer lists the
// subject. Genesis removes the <env>.<kit> configs only after the
// deployment is gone, so a terminate that stops early leaves them, and it
// never removes a director env's cpi config, <env>.<iaas>.bosh, which
// holds that env's CPI alone. A config of another name is never the
// verb's, so the parent director's own cpi config stays.
func (x *teardownRun) ownedConfigs(verb string) []tdHeld {
	var out []tdHeld

	for _, s := range x.terminated(verb) {
		if !x.sweepable(s.on) || x.listed(s) {
			continue
		}

		for _, c := range x.configsOf(s.on) {
			if why, ok := s.ownsConfig(c); ok {
				out = append(out, tdHeld{on: s.on, cfg: c, why: why})
			}
		}
	}

	return out
}

// pendingConfigs are the configs that verb removes once its terminates are
// done, for each subject a director still lists: the extraConfigs, since
// genesis's terminate removes the others itself.
func (x *teardownRun) pendingConfigs(verb string) []tdHeld {
	var out []tdHeld

	for _, s := range x.terminated(verb) {
		if !x.sweepable(s.on) || !x.listed(s) {
			continue
		}

		for _, e := range s.extraConfigs() {
			if slices.Contains(x.configsOf(s.on), e.cfg) {
				out = append(out, tdHeld{on: s.on, cfg: e.cfg, why: e.why})
			}
		}
	}

	return out
}

// configDirectors are the directors left that hold the subjects verb
// terminates, whose configs the verb removes.
func (x *teardownRun) configDirectors(verb string) []tdDirector {
	var mgmt, ocf bool

	for _, s := range x.terminated(verb) {
		if s.on.self {
			ocf = true
		} else {
			mgmt = true
		}
	}

	var out []tdDirector

	if d := x.mgmtDirector(); mgmt && x.sweepable(d) {
		out = append(out, d)
	}

	if d := x.ocfDirector(); ocf && x.sweepable(d) && x.direct == nil {
		out = append(out, d)
	}

	return out
}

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

	return x.withLeftConfigs(out, before), nil
}

// withLeftConfigs adds to left the configs that each verb before the one
// asking owns and that are still there, and puts left in the unwind's
// order, so a refusal names the earliest verb that has something left.
func (x *teardownRun) withLeftConfigs(left []tdLeft, before func(string) bool) []tdLeft {
	for _, v := range tdOrder {
		if before(v) {
			for _, h := range x.ownedConfigs(v) {
				left = append(left, tdLeft{verb: v, what: "the " + h.String()})
			}
		}
	}

	slices.SortStableFunc(left, func(a, b tdLeft) int {
		return cmp.Compare(slices.Index(tdOrder, a.verb), slices.Index(tdOrder, b.verb))
	})

	return left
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
// asking its director, never by genesis's exit code alone. A subject
// already gone is skipped. It then removes each config the verb owns that
// is left, which a genesis terminate that stopped early leaves, and warns
// with codeTeardownTerminateIncomplete for each terminate that exited
// nonzero once its director stopped listing the subject. A dry run names
// what it would terminate and remove, and changes nothing.
func (x *teardownRun) terminate(ctx context.Context, subjects ...tdSubject) (string, int, error) {
	var (
		done, gone []string
		failed     []tdFailed
	)

	for _, s := range subjects {
		if !x.listed(s) {
			gone = append(gone, s.dep)

			continue
		}

		done = append(done, s.dep)

		if x.dry {
			continue
		}

		exit, err := x.terminateOne(ctx, s)
		if err != nil {
			return "", 0, err
		}

		if exit != 0 {
			failed = append(failed, tdFailed{s: s, exit: exit})
		}
	}

	if x.dry {
		return x.dryTerminate(done, gone), 0, nil
	}

	removed, err := x.removeConfigs(ctx, failed)
	if err != nil {
		return "", 0, err
	}

	err = x.warnIncomplete(failed, removed)
	if err != nil {
		return "", 0, err
	}

	var msg string

	switch {
	case len(done) == 0:
		msg = fmt.Sprintf("no director lists %s any more, so nothing was terminated", names(gone))
	case len(gone) > 0:
		msg = fmt.Sprintf("terminated %s; %s was gone already", names(done), names(gone))
	default:
		msg = "terminated " + names(done)
	}

	if len(removed) > 0 {
		msg += "; removed the " + heldWhy(removed)
	}

	if len(failed) > 0 {
		deps := make([]string, 0, len(failed))
		for _, f := range failed {
			deps = append(deps, f.s.dep)
		}

		msg += fmt.Sprintf("; genesis terminate exited nonzero for %s, so its own cleanup may be unfinished, as the %s warning says", names(deps), codeTeardownTerminateIncomplete)
	}

	return msg, 0, nil
}

// dryTerminate is the message of a dry run's terminate, which names the
// deployments it would terminate and the configs it would remove.
func (x *teardownRun) dryTerminate(done, gone []string) string {
	var parts []string

	if len(done) > 0 {
		parts = append(parts, "would terminate "+names(done)+" with genesis terminate -y")
	}

	if left := x.ownedConfigs(x.verb); len(left) > 0 {
		parts = append(parts, "would remove the "+heldNames(left)+", which an earlier terminate left")
	}

	if then := x.pendingConfigs(x.verb); len(then) > 0 {
		parts = append(parts, "would then remove the "+heldWhy(then))
	}

	if len(parts) == 0 {
		return fmt.Sprintf("skipped, since no director lists %s any more", names(gone))
	}

	return "dry run: " + strings.Join(parts, ", and ") + ", and changed nothing"
}

// terminateOne runs `genesis <env> terminate -y` in the subject's
// repository and refuses unless its director then no longer lists it. It
// returns genesis's exit code, which is nonzero when genesis stopped after
// the delete, somewhere in its own cleanup.
func (x *teardownRun) terminateOne(ctx context.Context, s tdSubject) (int, error) {
	exit, err := x.genesisIn(ctx, tdStepTerminate, x.repoDir(s.repo), s.env, nil, x.terminateArgs(s)...)
	if err != nil {
		return 0, err
	}

	listed, err := x.listNames(ctx, tdStepTerminate, s.on, codeTeardownTerminateFailed)
	if err != nil {
		return 0, err
	}

	if slices.Contains(listed, s.dep) {
		return 0, mgmtenv.Refuse(codeTeardownTerminateFailed, "genesis %s terminate exited %d in the %s repository, and %s still lists %s; the job's log holds its output",
			s.env, exit, s.repo, s.on.label, s.dep)
	}

	x.forget(s)

	return exit, nil
}

// terminateArgs are the arguments of the genesis command that terminates
// s. Genesis follows a terminate with bosh clean-up --all, which deletes
// every release, stemcell, and orphaned disk that no deployment uses at
// that moment, among them the earlier releases a kept deployment rolls
// back to and its orphaned disks. So on a director that holds what the
// bloc keeps, the terminate skips that cleanup with --no-resources.
func (x *teardownRun) terminateArgs(s tdSubject) []string {
	if x.holdsKept(s.on) {
		return []string{"terminate", "-y", "--no-resources"}
	}

	return []string{"terminate", "-y"}
}

// removeConfigs lists the configs of the verb's directors again, now that
// its terminates are done, and deletes each config the verb owns that is
// left. It refuses with codeTeardownConfigLeft while one stays, and
// returns those it removed.
func (x *teardownRun) removeConfigs(ctx context.Context, failed []tdFailed) ([]tdHeld, error) {
	dirs := x.configDirectors(x.verb)

	err := x.readConfigs(ctx, tdStepTerminate, codeTeardownTerminateFailed, dirs)
	if err != nil {
		return nil, err
	}

	held := x.ownedConfigs(x.verb)
	if len(held) == 0 {
		return nil, nil
	}

	for _, h := range held {
		_, err = x.boshDo(ctx, tdStepTerminate, h.on, "-n", "delete-config", "--type="+h.cfg.typ, "--name="+h.cfg.name)
		if err != nil {
			return nil, err
		}
	}

	err = x.readConfigs(ctx, tdStepTerminate, codeTeardownTerminateFailed, dirs)
	if err != nil {
		return nil, err
	}

	left := x.ownedConfigs(x.verb)
	if len(left) == 0 {
		return held, nil
	}

	var exits strings.Builder
	for _, f := range failed {
		fmt.Fprintf(&exits, ", after genesis %s terminate exited %d in the %s repository", f.s.env, f.exit, f.s.repo)
	}

	hints := make([]string, 0, len(left))
	for _, h := range left {
		hints = append(hints, x.deleteConfigHint(h))
	}

	return nil, mgmtenv.Refuse(codeTeardownConfigLeft, "the %s %s still there after bosh delete-config%s; the job's log holds its output; remove it with %s, then retry",
		heldNames(left), map[bool]string{true: "is", false: "are"}[len(left) == 1], exits.String(), strings.Join(hints, " and "))
}

// deleteConfigHint is the command an operator runs to delete h.
func (x *teardownRun) deleteConfigHint(h tdHeld) string {
	self := ""
	if h.on.self {
		self = " --self"
	}

	return fmt.Sprintf("genesis %s b%s delete-config --type=%s --name=%s", h.on.env, self, h.cfg.typ, h.cfg.name)
}

// warnIncomplete gives a warning for each terminate that exited nonzero
// once its director stopped listing the subject, naming the configs the
// step removed for it, or saying that none is left.
func (x *teardownRun) warnIncomplete(failed []tdFailed, removed []tdHeld) error {
	for _, f := range failed {
		var mine []tdHeld

		for _, h := range removed {
			if _, ok := f.s.ownsConfig(h.cfg); ok && h.on.self == f.s.on.self {
				mine = append(mine, h)
			}
		}

		found := fmt.Sprintf("%s holds no config named %s", f.s.on.label, f.s.configName())
		if len(mine) > 0 {
			found = "ocfp removed the " + heldWhy(mine)
		}

		msg := fmt.Sprintf("%s: genesis %s terminate exited %d in the %s repository after %s stopped listing %s, so genesis stopped before it finished its own cleanup; %s, and genesis's removal of the env's secrets and network claims may not have run; the job's log holds genesis's output",
			codeTeardownTerminateIncomplete, f.s.env, f.exit, f.s.repo, f.s.on.label, f.s.dep, found)

		err := x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: tdStepTerminate, Message: msg})
		if err == nil {
			err = x.j.Log("stderr", msg)
		}

		if err != nil {
			return err
		}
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

	if held := x.ownedConfigs(x.verb); len(held) > 0 {
		return mgmtenv.Refuse(codeTeardownVerifyFailed, "the directors still hold the %s", heldNames(held))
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

// migratedHeld reports whether the bloc's vault-migrated marker exists, and
// refuses when that cannot be told.
func (x *teardownRun) migratedHeld() (bool, error) {
	held, err := marker.Held(x.migratedMarker())
	if err != nil {
		err = fmt.Errorf("%w: %w", vault.ErrMigratedMarkerUnreadable, err)

		return false, vaultRefusal(err, stepFailed(err))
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
		pve:        hostPVE,
		targets:    hostTargets{},
		dial:       dialDirector,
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
