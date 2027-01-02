package jobexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// codeEnvironmentBusy is an environment that another job or a genesis
// process is changing. It is part of the verbs' contract with whoever reads
// their output, so it never changes.
const codeEnvironmentBusy = "ENVIRONMENT_BUSY"

// environmentsState is the directory of the state home that holds the locks
// of single environments, by deployment type and then by name.
const environmentsState = "environments"

// envLocks takes the lock of an environment for a verb that changes it, so
// that two jobs never change one environment at once.
//
// The environments of a bloc have the same name in the repository of every
// kit, so a lock belongs to one environment of one deployment type. The
// verbs that build and update a bloc hold older locks, some of which cover
// several deployments. A change of one environment takes a shared hold on
// each older lock that covers it, so it and such a verb exclude each other,
// and changes of two deployments that the lock covers do not.
type envLocks struct {
	// stateHome is ocfp's state home.
	stateHome string

	// procs lists the processes on the host.
	procs func() ([]mgmtProc, error)

	// aside reports whether a listed process only reads, so that it does
	// not count. Nil passes over none.
	aside func(pid int) bool

	// self is this process's pid, which does not count.
	self int
}

// hostEnvLocks takes the locks of the host it runs on.
func hostEnvLocks() envLocks {
	return envLocks{stateHome: config.StateHome(), procs: hostProcs, aside: hostAside, self: os.Getpid()}
}

// claim takes the lock of t, and returns what gives it back. It refuses
// with ENVIRONMENT_BUSY while another verb changes t, while a teardown of
// its bloc runs, and while a genesis process that a person may have started
// acts on it. A verb that was killed holds no lock, and the check for a
// process covers a genesis it left behind.
func (l envLocks) claim(ctx context.Context, t genesisTarget) (func(), error) {
	where := t.name + " in the " + filepath.Base(t.dir) + " repository"
	kind := deploymentType(t.dir)

	var held []*os.File

	release := func() {
		for _, f := range slices.Backward(held) {
			unlockClose(f)
		}
	}

	take := func(dir string, lock func(*os.File) error, reason string) error {
		f, err := l.open(dir)
		if err != nil {
			return err
		}

		err = tryLock(ctx, f, lock)
		if err != nil {
			_ = f.Close()

			return mgmtenv.Refuse(codeEnvironmentBusy, "%s, so this run left %s alone; try again when it ends", reason, where)
		}

		held = append(held, f)

		return nil
	}

	err := take(filepath.Join(l.stateHome, environmentsState, kind, t.name), lockOut, "another job is changing the environment")
	if err == nil {
		for _, dir := range l.covering(kind, t.name) {
			err = take(dir, lockShared, "a job that builds, updates, or tears down the bloc is running")
			if err != nil {
				break
			}
		}
	}

	if err == nil {
		err = l.checkProcs(t, where)
	}

	if err != nil {
		release()

		return nil, err
	}

	return release, nil
}

// claimFile takes the locks of every environment that a change of the file
// at path reaches, and returns what gives them back. path is a repository
// under deployments and a file in it. Genesis builds an environment from
// the files whose names begin its own, so an environment's file also reaches
// the ones named under it, and an ops file may reach any of the repository.
func (l envLocks) claimFile(ctx context.Context, deployments, path string) (func(), error) {
	repo, file, _ := strings.Cut(path, "/")
	name, atTop := strings.CutSuffix(file, ".yml")
	atTop = atTop && !strings.Contains(name, "/")

	targets, err := genesisInfo{deployments: deployments}.targets()
	if err != nil {
		return nil, stepFailed(fmt.Errorf("list the environments: %w", err))
	}

	var releases []func()

	release := func() {
		for _, r := range slices.Backward(releases) {
			r()
		}
	}

	for _, t := range targets {
		if filepath.Base(t.dir) != repo || atTop && t.name != name && !strings.HasPrefix(t.name, name+"-") {
			continue
		}

		r, err := l.claim(ctx, t)
		if err != nil {
			release()

			return nil, err
		}

		releases = append(releases, r)
	}

	return release, nil
}

// claimHosts takes the lock of the VMs that ocfp made for bloc, and returns
// what gives it back. It refuses with ENVIRONMENT_BUSY while another job
// changes one of them, and while a teardown of the bloc runs, which deletes
// them.
func (l envLocks) claimHosts(ctx context.Context, bloc string) (func(), error) {
	var held []*os.File

	release := func() {
		for _, f := range slices.Backward(held) {
			unlockClose(f)
		}
	}

	for _, c := range []struct {
		dir  string
		lock func(*os.File) error
		busy string
	}{
		{pvePowerPath(l.stateHome, bloc), lockOut, "another job is changing one of the bloc's own VMs"},
		{filepath.Join(l.stateHome, tdState, bloc), lockShared, "a teardown of the bloc is running"},
	} {
		f, err := l.open(c.dir)
		if err != nil {
			release()

			return nil, err
		}

		err = tryLock(ctx, f, c.lock)
		if err != nil {
			_ = f.Close()

			release()

			return nil, mgmtenv.Refuse(codeEnvironmentBusy, "%s, so this run left the VMs of %s alone; try again when it ends", c.busy, bloc)
		}

		held = append(held, f)
	}

	return release, nil
}

// covering lists the directories of the older locks that cover the
// environment name of the deployment type kind.
func (l envLocks) covering(kind, name string) []string {
	var dirs []string

	ocf := strings.HasSuffix(name, blocenv.OCFSuffix)
	mgmt := strings.HasSuffix(name, blocenv.MgmtSuffix)

	switch {
	case kind == directorKind && ocf:
		dirs = append(dirs, filepath.Join(l.stateHome, "ocf", name))
	case kind == directorKind && mgmt:
		// The directory marks a director that a create began and that is
		// not there to read yet, so it is never made here.
		dir := mgmtStateDir(l.stateHome, name)
		if _, err := os.Stat(dir); err == nil {
			dirs = append(dirs, dir)
		}
	case kind == directorKind:
	case kind == "cf":
		dirs = append(dirs, filepath.Join(l.stateHome, cfState, name))
	case kind == "vault", kind == "openbao":
		dirs = append(dirs, filepath.Join(l.stateHome, vaultState, name))
	case ocf, mgmt:
		dirs = append(dirs, filepath.Join(l.stateHome, servicesState, name))
	}

	if ocf || mgmt {
		bloc := strings.TrimSuffix(strings.TrimSuffix(name, blocenv.OCFSuffix), blocenv.MgmtSuffix)
		dirs = append(dirs, filepath.Join(l.stateHome, tdState, bloc))
	}

	return dirs
}

// open opens the lock file in dir, which it makes.
func (l envLocks) open(dir string) (*os.File, error) {
	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return nil, stepFailed(fmt.Errorf("make the directory of the environment's lock: %w", err))
	}

	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // an environment's lock under ocfp's own state home
	if err != nil {
		return nil, stepFailed(fmt.Errorf("open the environment's lock: %w", err))
	}

	return f, nil
}

// checkProcs refuses while a genesis process acts on t. Its reason names
// the process by its id alone, since the arguments may hold a secret.
func (l envLocks) checkProcs(t genesisTarget, where string) error {
	procs, err := l.procs()
	if err != nil {
		return stepFailed(fmt.Errorf("list the host's processes: %w", err))
	}

	// A process reports its directory with every link resolved.
	dirs := []string{t.dir}

	resolved, err := filepath.EvalSymlinks(t.dir)
	if err == nil && resolved != t.dir {
		dirs = append(dirs, resolved)
	}

	for _, p := range procs {
		if p.pid == l.self || !slices.ContainsFunc(dirs, func(dir string) bool { return actsOnEnv(p, t.name, dir) }) {
			continue
		}

		if l.aside == nil || !l.aside(p.pid) {
			return mgmtenv.Refuse(codeEnvironmentBusy, "genesis is running for %s as process %d, so this run left it alone; try again when it ends", where, p.pid)
		}
	}

	return nil
}

// deploymentType is the deployment type of the repository at dir, or the
// repository's own name when its config gives none.
func deploymentType(dir string) string {
	kind, ok := boshinventory.RepoType(dir)
	if !ok {
		return filepath.Base(dir)
	}

	return kind
}

// tryLock takes the lock on f with lock, trying again briefly while it is
// held, as every claim of an environment's lock does. A process that a run
// forked holds a copy of the lock until it runs its program.
func tryLock(ctx context.Context, f *os.File, lock func(*os.File) error) error {
	var err error

	for range servicesLockTries {
		err = lock(f)
		if err == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the lock: %w", ctx.Err())
		case <-time.After(servicesLockPause):
		}
	}

	return err
}
