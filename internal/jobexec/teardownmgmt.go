package jobexec

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// tdDeleteEnvDir is the directory in the bloc's teardown state where
// teardown.mgmt-bosh copies the rescued create-env files and runs bosh
// delete-env, so the rescue itself never changes.
const tdDeleteEnvDir = "delete-env"

// tdDialTimeout is how long the dial of the mgmt director's address waits.
// Linux takes about three seconds to find that no host has an address, so
// a shorter wait would call that a timeout.
const tdDialTimeout = 10 * time.Second

// dialDirector connects to addr once and closes the connection again.
func dialDirector(ctx context.Context, addr string) error {
	conn, err := (&net.Dialer{Timeout: tdDialTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err //nolint:wrapcheck // the caller judges the dialer's own error
	}

	_ = conn.Close()

	return nil
}

// The ports a deleted mgmt director no longer answers on.
var tdDirectorPorts = []string{"25555", "22"} //nolint:gochecknoglobals // a fixed list the verify reads

//nolint:gochecknoglobals // the verbs' registrations, which the table needs
var (
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownMgmtVault, cancelBudget: tdBudget, run: runTeardownMgmtVault})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownSweepMgmtDirector, cancelBudget: tdBudget, run: runTeardownSweepMgmtDirector})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownMgmtBosh, cancelBudget: tdBudget, createEnv: alwaysCreateEnv, run: runTeardownMgmtBosh})
)

func runTeardownMgmtVault(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().mgmtVault(ctx, j)
}

func runTeardownSweepMgmtDirector(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().sweepMgmtDirector(ctx, j)
}

func runTeardownMgmtBosh(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().mgmtBosh(ctx, j)
}

// boshDirect runs the bosh CLI in dir for the step, with the director that
// c names reached through bosh's environment, and returns its exit code.
// With c nil, bosh gets no director at all. Its standard output goes to
// stdout when that is set and to the job's log otherwise. A cancel stops
// it as it stops genesis.
func (x *teardownRun) boshDirect(ctx context.Context, step string, c *tdBoshCreds, dir string, stdout io.Writer, args ...string) (int, error) {
	if len(args) == 0 {
		return 0, stepFailed(errors.New("a bosh command needs a subcommand"))
	}

	r := x.d.genesis

	path, err := r.lookPath("bosh")
	if err != nil {
		return 1, x.j.Log("stderr", "the bosh CLI is not on this host's PATH: "+quote(err.Error()))
	}

	err = x.j.Log("stdout", "$ bosh "+strings.Join(args, " "))
	if err != nil {
		return 0, err
	}

	err = x.j.Checkpoint()
	if err != nil {
		return 0, err
	}

	r.step, r.args, r.stdout, r.stderr = step, args[1:], stdout, nil
	r.environ = c.childEnv(r.environ)

	return r.runGenesis(ctx, x.j, path, genesisTarget{name: args[0], dir: dir})
}

// mgmtPreflight takes the bloc's lock, reads the rescue, which says how to
// reach the mgmt director without Genesis, and reads what the director
// lists. With orphans set, the inventory also holds the director's orphaned
// disks.
func (x *teardownRun) mgmtPreflight(ctx context.Context, orphans bool) error {
	err := x.claim()
	if err != nil {
		return err
	}

	err = x.loadRescue(codeTeardownRescueMissing)
	if err != nil {
		return err
	}

	return x.gather(ctx, blocStepPreflight, codeTeardownDirectorDown, orphans)
}

// mgmtVault terminates the mgmt vault, once the rescue is whole and the
// inception vault answers, and then retires the bloc's vault-migrated
// marker so that every vault read on the bastion goes to the inception
// vault again.
func (t teardownDeploy) mgmtVault(ctx context.Context, j Job) (int, error) {
	x := t.newRun(verbTeardownMgmtVault, j)

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, x.render)},
		{blocStepPreflight, tdCoded(codeTeardownPreflightFailed, func(ctx context.Context) (string, int, error) {
			err := x.mgmtPreflight(ctx, false)
			if err == nil {
				err = x.checkInception()
			}

			if err == nil {
				err = x.checkOrder()
			}

			if err == nil {
				err = x.checkRepos(x.openbao())
			}

			if err != nil {
				return "", 0, err
			}

			msg := "the rescue in " + x.rescue.Dir + " is whole, the inception vault answers, and "
			if x.listed(x.openbao()) {
				return msg + "the mgmt director lists " + x.openbao().dep, 0, nil
			}

			return msg + "the mgmt director no longer lists " + x.openbao().dep, 0, nil
		})},
		{tdStepTerminate, tdCoded(codeTeardownTerminateFailed, func(ctx context.Context) (string, int, error) {
			return x.terminate(ctx, x.openbao())
		})},
		{tdStepVerify, tdCoded(codeTeardownVerifyFailed, func(ctx context.Context) (string, int, error) {
			if x.dry {
				return x.finish("", nil, nil)
			}

			err := x.verifyGone(ctx, x.openbao())
			if err != nil {
				return "", 0, err
			}

			return x.finish("the mgmt director no longer lists "+x.openbao().dep, nil, []string{filepath.Join(x.d.stateHome, "vault", x.mgmt)})
		})},
		{tdStepResetMarker, tdCoded(codeTeardownMarkerResetFailed, x.resetMarker)},
	})
}

// checkInception refuses unless the bastion's inception target answers and
// lists something, since a rebuild reads the bloc's secrets there once the
// mgmt vault is gone.
func (x *teardownRun) checkInception() error {
	name := x.bloc + vault.InceptionTargetSuffix

	kv, err := x.t.targets.open(name, nil)

	var held []string
	if err == nil {
		held, err = kv.List(vault.SecretPrefix)
	}

	if err != nil {
		return mgmtenv.Refuse(codeTeardownInceptionDown,
			"the inception vault does not list %s/ through the safe target %s, and a rebuild of the bloc reads its secrets there; start it and retry", vault.SecretPrefix, name)
	}

	if len(held) == 0 {
		return mgmtenv.Refuse(codeTeardownInceptionDown,
			"the inception vault lists nothing under %s/ through the safe target %s, and a rebuild of the bloc reads its secrets there; check that the target reaches the bloc's own inception vault, then retry", vault.SecretPrefix, name)
	}

	return nil
}

// resetMarker retires the bloc's vault-migrated marker, so the bloc's vault
// reads go to the inception vault first, and has genesis point every
// repository whose secrets provider names the mgmt vault back at the
// inception vault, committing each one's .genesis/config without a push.
// It leaves .saferc alone, and never touches the inception vault's data.
func (x *teardownRun) resetMarker(ctx context.Context) (string, int, error) {
	held, err := x.migratedHeld()
	if err != nil {
		return "", 0, err
	}

	repos, err := migrateRepos(x.d.genesis.deployments)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	inception := x.bloc + vault.InceptionTargetSuffix

	var pinned []migrateRepo

	for _, r := range repos {
		if r.alias == x.mgmt {
			pinned = append(pinned, r)
		}
	}

	pinnedNames := make([]string, 0, len(pinned))
	for _, r := range pinned {
		pinnedNames = append(pinnedNames, r.name)
	}

	switch {
	case !held && len(pinned) == 0:
		return "skipped, since the vault-migrated marker is retired already and no repository names " + x.mgmt, 0, nil
	case x.dry:
		return fmt.Sprintf("dry run: would retire the vault-migrated marker (held: %t) and point %d repositories (%s) at %s, and changed nothing",
			held, len(pinned), names(pinnedNames), inception), 0, nil
	}

	var done []string

	if held {
		from := x.migratedMarker()
		to := from + tdRetiredSuffix + x.t.now().UTC().Format(tdTimeFormat)

		err = os.Rename(from, to)
		if err != nil {
			return "", 0, mgmtenv.Refuse(codeTeardownMarkerResetFailed, "the vault-migrated marker cannot be retired: %s", quote(err.Error()))
		}

		done = append(done, "retired the vault-migrated marker as "+filepath.Base(to))
	}

	for _, r := range pinned {
		err = x.repoint(ctx, r, inception)
		if err != nil {
			return "", 0, err
		}
	}

	if len(pinned) > 0 {
		done = append(done, fmt.Sprintf("pointed %s at %s", names(pinnedNames), inception))
	}

	return strings.Join(done, ", and "), 0, nil
}

// repoint has genesis point the repository's secrets provider at target,
// checks that it does, and commits .genesis/config when the repository is
// a git checkout. Nothing is ever pushed.
func (x *teardownRun) repoint(ctx context.Context, r migrateRepo, target string) error {
	code, err := x.genesisIn(ctx, tdStepResetMarker, r.dir, "secrets-provider", nil, target)
	if err != nil {
		return err
	}

	if code != 0 {
		return mgmtenv.Refuse(codeTeardownMarkerResetFailed, "genesis secrets-provider %s exited %d in the %s repository", target, code, r.name)
	}

	alias, err := repoAlias(r.dir)
	if err != nil || alias != target {
		return mgmtenv.Refuse(codeTeardownMarkerResetFailed, "the %s repository's secrets provider does not name %s after genesis secrets-provider", r.name, target)
	}

	git, err := fileExists(filepath.Join(r.dir, ".git"))
	if err != nil || !git || x.d.commit == nil {
		return nil //nolint:nilerr // a repository that cannot be read as a checkout is not one
	}

	err = x.d.commit(ctx, r.dir, filepath.Join(".genesis", "config"))
	if err != nil {
		return mgmtenv.Refuse(codeTeardownMarkerResetFailed, "the %s repository's secrets provider moved to %s but was not committed: %s", r.name, target, quote(err.Error()))
	}

	return nil
}

// sweepMgmtDirector deletes the mgmt director's orphaned disks, once the
// OCF director and the vault are gone, through the bosh CLI and the
// rescued exodus data. With no disk of the old vault left, it then moves
// that vault's shares and deployment record aside in the inception vault.
func (t teardownDeploy) sweepMgmtDirector(ctx context.Context, j Job) (int, error) {
	x := t.newRun(verbTeardownSweepMgmtDirector, j)

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, x.render)},
		{blocStepPreflight, tdCoded(codeTeardownPreflightFailed, func(ctx context.Context) (string, int, error) {
			err := x.mgmtPreflight(ctx, true)
			if err == nil {
				err = x.checkOrder()
			}

			if err != nil {
				return "", 0, err
			}

			if x.inv.deleted {
				return "the mgmt director is gone already, so nothing is left for " + x.verb, 0, nil
			}

			return fmt.Sprintf("every verb before %s has finished, and the mgmt director lists %d orphaned disks", x.verb, len(x.inv.mgmtOrphans)), 0, nil
		})},
		{tdStepSweep, tdCoded(codeTeardownSweepFailed, func(ctx context.Context) (string, int, error) {
			return x.sweep(ctx, x.mgmtDirector())
		})},
		{tdStepVerify, tdCoded(codeTeardownVerifyFailed, func(ctx context.Context) (string, int, error) {
			return x.verifySwept(ctx, x.mgmtDirector())
		})},
		{tdStepRetireRecord, tdCoded(codeTeardownRecordFailed, x.retireRecord)},
	})
}

// tdEnvState is what the verify reads of a create-env state file.
type tdEnvState struct {
	VM        string            `json:"current_vm_cid"`
	Disk      string            `json:"current_disk_id"`
	Disks     []json.RawMessage `json:"disks"`
	Stemcells []json.RawMessage `json:"stemcells"`
}

// holdsResources reports whether the state names a VM or a disk.
func (s *tdEnvState) holdsResources() bool {
	return s != nil && (s.VM != "" || s.Disk != "" || len(s.Disks) > 0)
}

// mgmtBosh deletes the mgmt director with bosh delete-env and the rescued
// state, vars, and manifest, checks that the state names no VM and no
// disk and that the director's address no longer answers, and records that
// the mgmt director is gone.
func (t teardownDeploy) mgmtBosh(ctx context.Context, j Job) (int, error) {
	x := t.newRun(verbTeardownMgmtBosh, j)

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, x.render)},
		{blocStepPreflight, tdCoded(codeTeardownPreflightFailed, x.mgmtBoshPreflight)},
		{tdStepDeleteEnv, tdCoded(codeTeardownDeleteEnvFailed, x.deleteEnv)},
		{tdStepVerify, tdCoded(codeTeardownVerifyFailed, x.verifyDeleted)},
	})
}

// workDir is where delete-env runs, and workFile a file in it.
func (x *teardownRun) workDir() string { return filepath.Join(x.dir, tdDeleteEnvDir) }

func (x *teardownRun) workFile(name string) string { return filepath.Join(x.workDir(), name) }

// mgmtBoshPreflight takes the lock and finds what is left. A mgmt director
// recorded as deleted leaves nothing to do. Otherwise it reads the rescue,
// which says how to reach the director, and what the director lists. When
// the director does not answer after a delete-env of an earlier run, the run
// goes on from that run's working state, but only once a dial shows the
// director gone.
func (x *teardownRun) mgmtBoshPreflight(ctx context.Context) (string, int, error) {
	err := x.claim()
	if err != nil {
		return "", 0, err
	}

	deleted, err := fileExists(filepath.Join(x.dir, tdMgmtDeletedName))
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if deleted {
		x.inv = tdInventory{deleted: true, ocfGone: true, orphansRead: true}

		return "the mgmt director is recorded as deleted already, so every step skips", 0, nil
	}

	err = x.checkRecordMove()
	if err != nil {
		return "", 0, err
	}

	err = x.loadRescue(codeTeardownRescueMissing)
	if err != nil {
		return "", 0, err
	}

	started, err := fileExists(x.workDir())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	err = x.gather(ctx, blocStepPreflight, codeTeardownDirectorDown, true)

	var refusal *mgmtenv.Refusal

	found := "the mgmt director lists no deployment and no orphaned disk"

	switch {
	case err == nil:
	case started && errors.As(err, &refusal) && refusal.Code == codeTeardownDirectorDown:
		seen, err := x.directorGone(ctx)
		if err != nil {
			return "", 0, err
		}

		x.inv = tdInventory{ocfGone: true, orphansRead: true}
		found = "the mgmt director is gone, as an earlier bosh delete-env of this verb left it"

		err = x.j.Log("stdout", "the mgmt director is gone, since "+seen+"; an earlier bosh delete-env of this verb left it so, and this run goes on from that run's working state")
		if err != nil {
			return "", 0, err
		}
	default:
		return "", 0, err
	}

	err = x.checkOrder()
	if err != nil {
		return "", 0, err
	}

	return "the rescue in " + x.rescue.Dir + " is whole, and " + found, 0, nil
}

// directorGone dials the mgmt director's address once, after a delete-env
// has begun and the director's lists could not be read. It returns what
// shows the director gone, and refuses when nothing does.
//
// A refused connection and an address without a host show it. A connection
// that times out may come from the network between, so it counts only once
// the working state names no VM, which bosh clears as soon as it has
// deleted the VM. None of the refusals is codeTeardownDirectorDown, which
// means a director that is down before any delete-env.
func (x *teardownRun) directorGone(ctx context.Context) (string, error) {
	addr, err := x.directorAddr()
	if err != nil {
		return "", err
	}

	dialed, err := x.dialOnce(ctx, addr)
	if err != nil {
		return "", err
	}

	var unresolved *net.DNSError

	switch {
	case dialed == nil:
		return "", mgmtenv.Refuse(codeTeardownPreflightFailed, "something answers at %s, the mgmt director's address, but the director's lists can't be read, so %s can't tell what is left; repair the director, or find out what else uses that address, then retry", addr, x.verb)
	case errors.Is(dialed, syscall.ECONNREFUSED):
		return addr + " refuses the connection", nil
	case errors.Is(dialed, syscall.EHOSTUNREACH):
		return "no host is at " + addr, nil
	case !errors.As(dialed, &unresolved) && dialTimedOut(dialed):
		return x.timedOutGone(addr)
	default:
		return "", mgmtenv.Refuse(codeTeardownPreflightFailed, "the dial of %s, the mgmt director's address, failed (%s), and that doesn't show that the director is gone; check this host's network and name resolution, then retry", addr, quote(dialed.Error()))
	}
}

// dialTimedOut reports whether err, a dial's error, says that nothing
// answered in time. EAGAIN also calls itself a timeout, but it says that
// this host has no port left to dial from.
func dialTimedOut(err error) bool {
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, syscall.ETIMEDOUT)
}

// timedOutGone is directorGone for a dial of addr that timed out.
func (x *teardownRun) timedOutGone(addr string) (string, error) {
	st, err := x.workState()
	if err != nil {
		return "", mgmtenv.Refuse(codeTeardownPreflightFailed, "nothing answers at %s in time, and the working state in %s can't be read, so %s can't tell whether the director's VM is deleted; check on the IaaS whether that VM is still there, repair the working state, then retry", addr, x.workDir(), x.verb)
	}

	if st != nil && st.VM != "" {
		return "", mgmtenv.Refuse(codeTeardownPreflightFailed, "nothing answers at %s in time, but the working state in %s still names the director's VM %s, so that VM may still be there; check it on the IaaS and check the network between this host and the director, then retry", addr, x.workDir(), st.VM)
	}

	return "nothing answers at " + addr + " in time and the working state names no VM", nil
}

// directorAddr is the host and port of the rescued director URL.
func (x *teardownRun) directorAddr() (string, error) {
	u, err := url.Parse(x.direct.url)
	if err != nil || u.Hostname() == "" {
		return "", mgmtenv.Refuse(codeTeardownPreflightFailed, "the rescued director URL has no host, so nothing can show whether the mgmt director is gone; repair the rescue in %s, then retry", x.rescue.Dir)
	}

	return net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), mgmtDirectorPort)), nil
}

// dialOnce dials addr once and returns the dial's own error, nil when
// something answers. Its second error is a cancel of the job or an end of
// ctx, which stops the dial and says nothing about addr.
func (x *teardownRun) dialOnce(ctx context.Context, addr string) (error, error) { //nolint:revive,staticcheck // the first error is the result
	dctx, stop := context.WithCancel(ctx)
	defer stop()

	go func() {
		select {
		case <-x.j.Done():
			stop()
		case <-dctx.Done():
		}
	}()

	dialed := x.t.dial(dctx, addr)

	err := x.j.Checkpoint()
	if err != nil {
		return nil, err
	}

	if ctx.Err() != nil {
		return nil, fmt.Errorf("dial the mgmt director: %w", ctx.Err())
	}

	return dialed, nil
}

// deleteEnv copies the rescued create-env files to its working directory,
// once, and runs bosh delete-env there. When delete-env fails but leaves a
// state that names no VM and no disk, only the stemcell is left, which the
// IaaS may no longer hold, so it clears the state's stemcells and runs once
// more. It refuses while the state still names a VM or a disk.
func (x *teardownRun) deleteEnv(ctx context.Context) (string, int, error) {
	if x.inv.deleted {
		return "skipped, since the mgmt director is recorded as deleted", 0, nil
	}

	if x.dry {
		return fmt.Sprintf("dry run: would delete %s with bosh delete-env and the rescued state, vars, and manifest in %s, and changed nothing", x.mgmt, x.rescue.Dir), 0, nil
	}

	err := x.prepareWork()
	if err != nil {
		return "", 0, err
	}

	st, err := x.workState()
	if err != nil {
		return "", 0, err
	}

	if st == nil {
		return "skipped, since an earlier bosh delete-env removed the working state, as it does once it succeeds", 0, nil
	}

	exit, err := x.runDeleteEnv(ctx)
	if err != nil {
		return "", 0, err
	}

	st, err = x.workState()
	if err != nil {
		return "", 0, err
	}

	if exit != 0 && st != nil && !st.holdsResources() && len(st.Stemcells) > 0 {
		err = x.clearStemcells()
		if err != nil {
			return "", 0, err
		}

		err = x.j.Log("stdout", fmt.Sprintf("bosh delete-env exited %d with the VM and the disk deleted, so this run clears the state's stemcells, which the IaaS may no longer hold, and runs it once more", exit))
		if err != nil {
			return "", 0, err
		}

		exit, err = x.runDeleteEnv(ctx)
		if err != nil {
			return "", 0, err
		}

		st, err = x.workState()
		if err != nil {
			return "", 0, err
		}
	}

	if st.holdsResources() {
		return "", 0, mgmtenv.Refuse(codeTeardownDeleteEnvFailed, "bosh delete-env exited %d, and the state in %s still names the director's VM or disk; the job's log holds its output", exit, x.workDir())
	}

	if exit != 0 {
		return fmt.Sprintf("bosh delete-env exited %d, but the state names no VM and no disk", exit), 0, nil
	}

	return "deleted " + x.mgmt + " with bosh delete-env", 0, nil
}

// prepareWork copies the rescued create-env files to the working
// directory, unless an earlier run did: that run's state is newer than the
// rescue's.
func (x *teardownRun) prepareWork() error {
	held, err := fileExists(x.workDir())
	if err != nil {
		return stepFailed(err)
	}

	if held {
		return nil
	}

	tmp := x.workDir() + ".tmp"

	err = os.RemoveAll(tmp)
	if err == nil {
		err = os.Mkdir(tmp, 0o700)
	}

	if err != nil {
		return stepFailed(fmt.Errorf("make the working directory of delete-env: %w", err))
	}

	for _, n := range x.createEnvNames() {
		from, ok := x.rescue.file(n.name)
		if !ok {
			continue
		}

		b, err := readCapped(from)
		if err == nil {
			err = writeNew(filepath.Join(tmp, n.name), b)
		}

		if err != nil {
			return stepFailed(err)
		}
	}

	err = os.Rename(tmp, x.workDir())
	if err != nil {
		return stepFailed(fmt.Errorf("make the working directory of delete-env: %w", err))
	}

	return nil
}

// runDeleteEnv runs bosh delete-env in the working directory, with no
// director in its environment.
func (x *teardownRun) runDeleteEnv(ctx context.Context) (int, error) {
	args := []string{"delete-env", x.workFile(x.mgmt + ".yml"), "--state", x.workFile(x.mgmt + "-state.json")}

	for _, o := range []struct{ name, flag string }{{x.mgmt + ".vars", "--vars-file"}, {x.mgmt + "-store.yml", "--vars-store"}} {
		held, err := fileExists(x.workFile(o.name))
		if err != nil {
			return 0, stepFailed(err)
		}

		if held {
			args = append(args, o.flag, x.workFile(o.name))
		}
	}

	return x.boshDirect(ctx, tdStepDeleteEnv, nil, x.workDir(), nil, args...)
}

// workState reads the working state, which is nil once bosh delete-env has
// removed it.
func (x *teardownRun) workState() (*tdEnvState, error) {
	b, err := os.ReadFile(x.workFile(x.mgmt + "-state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // no state is a state that names nothing
	}

	if err != nil {
		return nil, stepFailed(fmt.Errorf("read the working state: %w", err))
	}

	var st tdEnvState

	err = json.Unmarshal(b, &st)
	if err != nil {
		return nil, mgmtenv.Refuse(codeTeardownDeleteEnvFailed, "the working state in %s does not parse", x.workDir())
	}

	return &st, nil
}

// clearStemcells empties the working state's list of stemcells.
func (x *teardownRun) clearStemcells() error {
	p := x.workFile(x.mgmt + "-state.json")

	b, err := os.ReadFile(p) //nolint:gosec // the verb's own working state
	if err != nil {
		return stepFailed(fmt.Errorf("read the working state: %w", err))
	}

	var st map[string]any

	err = json.Unmarshal(b, &st)
	if err != nil {
		return stepFailed(errors.New("the working state does not parse"))
	}

	st["stemcells"] = []any{}
	st["current_stemcell_id"] = ""

	b, err = json.Marshal(st)
	if err == nil {
		err = writeWhole(p, b)
	}

	if err != nil {
		return stepFailed(fmt.Errorf("write the working state: %w", err))
	}

	return nil
}

// verifyDeleted checks that the working state names no VM and no disk and
// that the director's address answers on none of its ports, then retires
// the mgmt director's records and records that it is gone.
func (x *teardownRun) verifyDeleted(ctx context.Context) (string, int, error) {
	if x.inv.deleted {
		return "the mgmt director was recorded as deleted already", 0, nil
	}

	if x.dry {
		return x.finish("", nil, nil)
	}

	st, err := x.workState()
	if err != nil {
		return "", 0, err
	}

	if st.holdsResources() {
		return "", 0, mgmtenv.Refuse(codeTeardownVerifyFailed, "the working state in %s still names the director's VM or disk", x.workDir())
	}

	u, err := url.Parse(x.direct.url)
	if err != nil || u.Hostname() == "" {
		return "", 0, mgmtenv.Refuse(codeTeardownVerifyFailed, "the rescued director URL has no host")
	}

	for _, port := range tdDirectorPorts {
		addr := net.JoinHostPort(u.Hostname(), port)
		if x.d.probe(ctx, addr) {
			return "", 0, mgmtenv.Refuse(codeTeardownVerifyFailed, "something still answers at %s, the mgmt director's address", addr)
		}
	}

	// Before finish, which retires the director's records.
	err = x.checkLeftoverVM(ctx)
	if err != nil {
		return "", 0, err
	}

	msg, code, err := x.finish("the state names no VM and no disk, and "+u.Hostname()+" answers on neither port 25555 nor port 22", nil,
		[]string{mgmtStateDir(x.d.stateHome, x.mgmt)})
	if err != nil {
		return "", 0, err
	}

	rec, err := json.Marshal(map[string]string{"deleted": x.t.now().UTC().Format(tdTimeFormat), "rescue": x.rescue.Dir})
	if err == nil {
		err = writeWhole(filepath.Join(x.dir, tdMgmtDeletedName), rec)
	}

	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("record that the mgmt director is gone: %w", err))
	}

	return msg + "; recorded that the mgmt director is gone", code, nil
}
