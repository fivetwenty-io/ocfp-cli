package jobexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// verbMgmtCreate is the verb that builds a bloc's mgmt BOSH director.
const verbMgmtCreate = "bosh.mgmt.create"

// mgmtDirectorPort is the port the BOSH director's API answers on.
const mgmtDirectorPort = "25555"

// mgmtAgentPort is the port the director VM's agent answers create-env on,
// before the director itself is up.
const mgmtAgentPort = "6868"

// mgmtProbeTimeout is how long a probe of the director's ports waits.
const mgmtProbeTimeout = 3 * time.Second

// mgmtAttemptPrefix opens the name of each attempt's directory.
const mgmtAttemptPrefix = "attempt-"

// mgmtLockWait is how long a run waits for the env's lock, which a check
// such as the inventory's holds only for a moment to look at it.
const mgmtLockWait = 500 * time.Millisecond

// mgmtLockPoll is how often a run that waits for the env's lock tries it.
const mgmtLockPoll = 25 * time.Millisecond

// mgmtPaths are the files of one mgmt env: in the deployment repository
// that holds it, and in its own directory under the state home.
type mgmtPaths struct {
	// env is the env's name.
	env string

	// repo is the deployment repository that holds the env file.
	repo string

	// state is the env's directory under the state home.
	state string
}

// mgmtStateDir is the directory under stateHome that holds the lock and
// the attempts of the mgmt env named env.
func mgmtStateDir(stateHome, env string) string { return filepath.Join(stateHome, "mgmt", env) }

// MgmtPending returns a check, for the BOSH inventory, of whether the env
// named env in the repository at repo is a mgmt env whose director is not
// there to read yet. That is one this verb has acted on, with stateHome as
// its state home, before a deploy step of it succeeded, or while a run
// holds its lock. Reading such an env only fails, or puts a
// genesis beside the build.
func MgmtPending(stateHome string) func(repo, env string) bool {
	return func(repo, env string) bool {
		return mgmtPaths{env: env, repo: repo, state: mgmtStateDir(stateHome, env)}.pending()
	}
}

// pending is MgmtPending for the env of p. Anything it cannot read counts
// as pending, so the inventory leaves the env alone.
func (p mgmtPaths) pending() bool {
	info, err := os.Stat(p.state)
	if err != nil || !info.IsDir() {
		return false
	}

	deployed, err := fileExists(p.deployed())
	if err != nil || !deployed {
		return true
	}

	f, err := os.Open(p.lock())

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false
	case err != nil:
		return true
	}

	defer func() { _ = f.Close() }()

	held, err := outHeld(f)

	return held || err != nil
}

// envFile is the env file.
func (p mgmtPaths) envFile() string { return filepath.Join(p.repo, p.env+".yml") }

// manifest is the manifest Genesis keeps of the env's last good deploy.
func (p mgmtPaths) manifest() string {
	return filepath.Join(p.repo, ".genesis", "manifests", p.env+".yml")
}

// manifestStates are the create-env state files Genesis keeps beside the
// manifest, in the name it uses now and the one it used before.
func (p mgmtPaths) manifestStates() []string {
	dir := filepath.Join(p.repo, ".genesis", "manifests")

	return []string{filepath.Join(dir, p.env+"-state.json"), filepath.Join(dir, p.env+"-state.yml")}
}

// cache is the directory a running deploy keeps its files in.
func (p mgmtPaths) cache() string {
	return filepath.Join(p.repo, ".genesis", "deploy-cache", p.env)
}

// stateName and storeName are the names of the create-env state and store
// files, in the deploy cache and in an attempt's directory alike.
func (p mgmtPaths) stateName() string { return p.env + "-state.json" }
func (p mgmtPaths) storeName() string { return p.env + "-store.yml" }

// lock is the file whose lock a run holds while it acts on the env.
func (p mgmtPaths) lock() string { return filepath.Join(p.state, "lock") }

// deployed is the marker the deploy step writes once genesis deploy has
// succeeded, post-deploy hooks and all. Genesis's own manifest is no such
// sign: it keeps one once create-env succeeds even when a hook fails after
// it, and keeps none on disk when it stores its manifests in vault.
func (p mgmtPaths) deployed() string { return filepath.Join(p.state, "deployed") }

// gatePassed is the marker the gate step writes once the director passes.
func (p mgmtPaths) gatePassed() string { return filepath.Join(p.state, "gate-passed") }

// mgmtProc is one process the busy check reads.
type mgmtProc struct {
	pid  int
	args []string

	// cwd is the process's working directory, or empty when the host
	// does not say.
	cwd string
}

// mgmtPreflight decides how a run goes on from what an earlier run left: a
// fresh deploy, a deploy from the create-env state that an earlier attempt
// left, a resume at the stemcell step, or a refusal.
type mgmtPreflight struct {
	paths mgmtPaths

	// directorIP is the director's address.
	directorIP string

	// probe reports whether something answers at addr.
	probe func(ctx context.Context, addr string) bool

	// procs lists the processes on the host.
	procs func() ([]mgmtProc, error)

	// aside reports whether a listed process stays out of the env's way,
	// so that the busy check passes it over. Nil passes over none.
	aside func(pid int) bool

	// self is this process's pid, which the busy check passes over.
	self int

	// boshProcs lists the processes that the check for a running
	// create-env reads. It fails rather than list less than the host runs.
	boshProcs func() ([]mgmtProc, error)

	// records are the deploy records Genesis keeps in the bloc's vault.
	// Nil has none.
	records deployRecords

	// pve opens a reader of the Proxmox VE API that the director is built
	// on.
	pve func() (leftover.Getter, error)
}

// mgmtPlan is what preflight decided.
type mgmtPlan struct {
	// resume is set when an earlier run deployed the director, which
	// answers, and the run goes on at the stemcell step.
	resume bool

	// attempt is this run's directory under the env's state directory,
	// which holds the rescue copies of create-env's state. It is empty on a
	// resume.
	attempt string

	// deployArgs follow `deploy --yes --redact` on genesis's command line.
	deployArgs []string

	// summary says in one sentence what preflight decided.
	summary string

	// warning is what the run could not check before it went on, and is
	// empty when it checked everything.
	warning string
}

// lockEnv takes the env's lock, and refuses with MGMT_ENV_BUSY when another
// run still holds it after mgmtLockWait. The release gives the lock back.
func (p mgmtPreflight) lockEnv() (func(), error) {
	err := os.MkdirAll(p.paths.state, 0o700)
	if err != nil {
		return nil, fmt.Errorf("make the state directory of %s: %w", p.paths.env, err)
	}

	f, err := os.OpenFile(p.paths.lock(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the lock of %s: %w", p.paths.env, err)
	}

	err = lockOut(f)
	for deadline := time.Now().Add(mgmtLockWait); err != nil && time.Now().Before(deadline); {
		time.Sleep(mgmtLockPoll)

		err = lockOut(f)
	}

	if err != nil {
		_ = f.Close()

		// The lock says nothing of its holder.
		return nil, mgmtenv.Refuse(mgmtenv.CodeEnvBusy, "another job on this host holds the lock of %s, and this run can't tell which job", p.paths.env)
	}

	return func() { unlockClose(f) }, nil
}

// checkBusy refuses with MGMT_ENV_BUSY when a genesis process acts on the
// env, which another operator or a run outside this verb may have started.
// A genesis that aside stands aside, such as a read the BOSH inventory
// marked read-only, does not count. It also refuses while a create-env, a
// delete-env, or a CPI of the env runs.
func (p mgmtPreflight) checkBusy() error {
	procs, err := p.procs()
	if err != nil {
		return fmt.Errorf("list the host's processes: %w", err)
	}

	for _, proc := range procs {
		if proc.pid != p.self && actsOnEnv(proc, p.paths.env, p.paths.repo) && (p.aside == nil || !p.aside(proc.pid)) {
			return mgmtenv.Refuse(mgmtenv.CodeEnvBusy, "genesis is running for %s as process %d, so this run leaves the env alone", p.paths.env, proc.pid)
		}
	}

	return checkNoCreateEnv(mgmtenv.CodeEnvBusy, p.boshProcs, p.self, p.aside, p.paths)
}

// actsOnEnv reports whether proc runs genesis on env in the deployment
// directory repo. The same env file name exists in several deployment
// directories, so a genesis process counts only where it works in repo, as its
// -C or --cwd argument or its working directory says, or where the env file
// it names is in repo. A process whose directory is unknown counts, since
// it may be in repo.
func actsOnEnv(proc mgmtProc, env, repo string) bool {
	var named string

	for _, a := range proc.args {
		switch {
		case a == env, a == env+".yml":
			named = a
		case strings.HasSuffix(a, "/"+env+".yml"):
			named = a
		}
	}

	if named == "" || !isGenesisArgv(proc.args) {
		return false
	}

	where := proc.cwd

	if dir, ok := cwdArg(proc.args); ok {
		where = absAgainst(proc.cwd, dir)
	}

	if strings.Contains(named, "/") {
		return sameOrBelow(filepath.Dir(absAgainst(where, named)), repo)
	}

	return where == "" || sameOrBelow(where, repo)
}

// isGenesisArgv reports whether args begin a genesis command, as a genesis
// program or as perl running the genesis script. One argument that holds
// genesis and more words, such as a wrapper's quoted command, is not one.
func isGenesisArgv(args []string) bool {
	if len(args) == 0 {
		return false
	}

	if filepath.Base(args[0]) == "genesis" {
		return true
	}

	if !strings.HasPrefix(filepath.Base(args[0]), "perl") {
		return false
	}

	for _, a := range args[1:] {
		if !strings.HasPrefix(a, "-") {
			return filepath.Base(a) == "genesis"
		}
	}

	return false
}

// cwdArg returns the directory a genesis command line names with -C or
// --cwd, before the first word that is not a flag.
func cwdArg(args []string) (string, bool) {
	for i := 1; i < len(args); i++ {
		a := args[i]

		switch {
		case (a == "-C" || a == "--cwd") && i+1 < len(args):
			return args[i+1], true
		case strings.HasPrefix(a, "--cwd="):
			return strings.TrimPrefix(a, "--cwd="), true
		}
	}

	return "", false
}

// absAgainst makes p absolute against base, and leaves it relative when
// base is empty.
func absAgainst(base, p string) string {
	if filepath.IsAbs(p) || base == "" {
		return filepath.Clean(p)
	}

	return filepath.Join(base, p)
}

// sameOrBelow reports whether dir is repo or lies below it.
func sameOrBelow(dir, repo string) bool {
	if !filepath.IsAbs(dir) {
		return true
	}

	for _, a := range []string{dir, resolved(dir)} {
		for _, b := range []string{repo, resolved(repo)} {
			if a == b || strings.HasPrefix(a, strings.TrimRight(b, "/")+"/") {
				return true
			}
		}
	}

	return false
}

// resolved follows the symlinks of dir, and returns dir when it cannot.
func resolved(dir string) string {
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}

	return r
}

// plan decides how the run goes on, once the run holds the env's lock and
// no genesis acts on the env. On a deploy it makes the attempt's directory
// and copies into it the create-env state that the deploy cache holds.
func (p mgmtPreflight) plan(ctx context.Context) (mgmtPlan, error) {
	err := p.checkBusy()
	if err != nil {
		return mgmtPlan{}, err
	}

	director := p.probe(ctx, net.JoinHostPort(p.directorIP, mgmtDirectorPort))

	passed, err := fileExists(p.paths.gatePassed())
	if err != nil {
		return mgmtPlan{}, err
	}

	if passed && director {
		return mgmtPlan{}, mgmtenv.Refuse(mgmtenv.CodeDirectorExists, "%s already built and checked the director of %s, and it answers on port %s", verbMgmtCreate, p.paths.env, mgmtDirectorPort)
	}

	deployed, err := fileExists(p.paths.deployed())
	if err != nil {
		return mgmtPlan{}, err
	}

	if deployed && director {
		return mgmtPlan{resume: true, summary: fmt.Sprintf(
			"the director of %s is deployed and answers on port %s, so the run goes on at the stemcell step", p.paths.env, mgmtDirectorPort)}, nil
	}

	return p.planDeploy(ctx, director)
}

// planDeploy plans a deploy, from the newest create-env state that a cache,
// an earlier attempt, or Genesis's own manifest store, in the repository or
// in its deploy records in vault, holds. A director that
// answers while none of them holds any state is refused with
// MGMT_STATE_LOST, since create-env would build a second one beside it. One
// that is silent is looked for on Proxmox VE, through checkNoDirectorVM.
func (p mgmtPreflight) planDeploy(ctx context.Context, director bool) (mgmtPlan, error) {
	cached, err := fileExists(filepath.Join(p.paths.cache(), p.paths.stateName()))
	if err != nil {
		return mgmtPlan{}, err
	}

	earlier, err := p.newestRescue()
	if err != nil {
		return mgmtPlan{}, err
	}

	keptTime, kept, err := p.keptState()
	if err != nil {
		return mgmtPlan{}, err
	}

	var warning string

	if !cached && earlier.path == "" && !kept {
		if director || p.probe(ctx, net.JoinHostPort(p.directorIP, mgmtAgentPort)) {
			return mgmtPlan{}, mgmtenv.Refuse(mgmtenv.CodeStateLost,
				"the director's address of %s answers, but no create-env state for it is in its repository, Genesis's deploy records in vault, its deploy cache, or an earlier attempt, so create-env would build a second director", p.paths.env)
		}

		warning, err = p.checkNoDirectorVM(ctx)
		if err != nil {
			return mgmtPlan{}, err
		}
	}

	// The markers vouch for a deploy that this one replaces: either its
	// director no longer answers, or its deploy step never succeeded.
	for _, marker := range []string{p.paths.gatePassed(), p.paths.deployed()} {
		err = os.Remove(marker)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return mgmtPlan{}, fmt.Errorf("remove the %s marker of %s: %w", filepath.Base(marker), p.paths.env, err)
		}
	}

	err = os.MkdirAll(p.paths.state, 0o700)
	if err != nil {
		return mgmtPlan{}, fmt.Errorf("make the state directory of %s: %w", p.paths.env, err)
	}

	attempt, err := os.MkdirTemp(p.paths.state, mgmtAttemptPrefix)
	if err != nil {
		return mgmtPlan{}, fmt.Errorf("make the attempt directory of %s: %w", p.paths.env, err)
	}

	plan, err := p.startFrom(attempt, cached, earlier, keptTime, kept)
	if err != nil {
		return mgmtPlan{}, err
	}

	plan.warning = warning

	held, err := dirHasFiles(p.paths.cache())
	if err != nil {
		return mgmtPlan{}, err
	}

	if held {
		// The deploy cache's state was copied out above, and Genesis will
		// not reuse the cache under --yes without --clear.
		plan.deployArgs = append([]string{"--clear"}, plan.deployArgs...)
	}

	return plan, nil
}

// keptState reports whether Genesis keeps a create-env state of the env,
// in the repository or in its deploy records in vault, with the time of
// the newest it keeps.
func (p mgmtPreflight) keptState() (time.Time, bool, error) {
	file, fileTime, err := newestFile(p.paths.manifestStates())
	if err != nil {
		return time.Time{}, false, err
	}

	recordTime, recorded, err := p.recordedState()
	if err != nil {
		return time.Time{}, false, err
	}

	if recorded && (file == "" || recordTime.After(fileTime)) {
		return recordTime, true, nil
	}

	return fileTime, file != "", nil
}

// startFrom plans which create-env state the deploy starts from: the deploy
// cache's, copied into attempt, when it holds any, and otherwise the
// newest earlier rescue when it is newer than the state Genesis kept.
// Otherwise Genesis picks the state itself.
func (p mgmtPreflight) startFrom(attempt string, cached bool, earlier rescued, keptTime time.Time, kept bool) (mgmtPlan, error) {
	plan := mgmtPlan{attempt: attempt, summary: "create-env starts from the state of the last good deploy, if there is one"}

	switch {
	case cached:
		err := p.rescue(attempt)
		if err != nil {
			return mgmtPlan{}, err
		}

		plan.deployArgs = []string{"--STATE-FILE-PATH", filepath.Join(attempt, p.paths.stateName())}
		plan.summary = "create-env starts from the state that an interrupted deploy left in the deploy cache, copied to " + filepath.Base(attempt)
	case earlier.path != "" && (!kept || earlier.mod.After(keptTime)):
		plan.deployArgs = []string{"--STATE-FILE-PATH", earlier.path}
		plan.summary = "create-env starts from the state an earlier attempt rescued in " + filepath.Base(filepath.Dir(earlier.path))
	}

	return plan, nil
}

// rescued is one rescue copy of create-env's state.
type rescued struct {
	path string
	mod  time.Time
}

// newestRescue finds the newest state that an earlier attempt rescued.
func (p mgmtPreflight) newestRescue() (rescued, error) {
	dirs, err := os.ReadDir(p.paths.state)
	if errors.Is(err, fs.ErrNotExist) {
		return rescued{}, nil
	}

	if err != nil {
		return rescued{}, fmt.Errorf("read the state directory of %s: %w", p.paths.env, err)
	}

	var paths []string

	for _, d := range dirs {
		if d.IsDir() && strings.HasPrefix(d.Name(), mgmtAttemptPrefix) {
			paths = append(paths, filepath.Join(p.paths.state, d.Name(), p.paths.stateName()))
		}
	}

	path, mod, err := newestFile(paths)

	return rescued{path: path, mod: mod}, err
}

// rescue copies the create-env state and store that the deploy cache holds
// into attempt, keeping their times, so that a later attempt can start from
// them whatever Genesis does with its cache.
func (p mgmtPreflight) rescue(attempt string) error {
	for _, name := range []string{p.paths.stateName(), p.paths.storeName()} {
		_, err := copyKeepingTime(filepath.Join(p.paths.cache(), name), filepath.Join(attempt, name))
		if err != nil {
			return fmt.Errorf("rescue %s of %s: %w", name, p.paths.env, err)
		}
	}

	return nil
}

// copyKeepingTime copies the regular file src to dst at mode 0600 with
// src's modification time. It reports false when src does not exist.
func copyKeepingTime(src, dst string) (bool, error) {
	info, err := os.Lstat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err //nolint:wrapcheck // the caller names the file
	}

	if !info.Mode().IsRegular() || info.Size() == 0 {
		return false, nil
	}

	in, err := os.Open(src) //nolint:gosec // a file of the env's own deploy cache
	if err != nil {
		return false, err //nolint:wrapcheck // the caller names the file
	}
	defer func() { _ = in.Close() }()

	tmp := dst + ".tmp"

	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // a file in the run's own attempt directory
	if err != nil {
		return false, err //nolint:wrapcheck // the caller names the file
	}

	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}

	if closeErr := out.Close(); err == nil {
		err = closeErr
	}

	if err == nil {
		err = os.Chtimes(tmp, info.ModTime(), info.ModTime())
	}

	if err == nil {
		err = os.Rename(tmp, dst)
	}

	if err != nil {
		_ = os.Remove(tmp)

		return false, err //nolint:wrapcheck // the caller names the file
	}

	return true, nil
}

// newestFile returns the newest of paths that is a non-empty regular file,
// with its modification time, or "" when none is.
func newestFile(paths []string) (string, time.Time, error) {
	var (
		newest string
		mod    time.Time
	)

	for _, p := range paths {
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return "", time.Time{}, fmt.Errorf("read %s: %w", filepath.Base(p), err)
		}

		if info.Mode().IsRegular() && info.Size() > 0 && (newest == "" || info.ModTime().After(mod)) {
			newest, mod = p, info.ModTime()
		}
	}

	return newest, mod, nil
}

// fileExists reports whether path exists.
func fileExists(path string) (bool, error) {
	_, err := os.Lstat(path)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
}

// dirHasFiles reports whether dir holds anything.
func dirHasFiles(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read the deploy cache: %w", err)
	default:
		return len(entries) > 0, nil
	}
}

// parseProcs reads ps's pid and args columns.
func parseProcs(out []byte) []mgmtProc {
	var procs []mgmtProc

	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)

	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}

		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}

		procs = append(procs, mgmtProc{pid: pid, args: fields[1:]})
	}

	return procs
}

// probeTCP reports whether something accepts a TCP connection at addr.
func probeTCP(ctx context.Context, addr string) bool {
	d := net.Dialer{Timeout: mgmtProbeTimeout}

	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}

	_ = conn.Close()

	return true
}

// hostProcs lists the host's processes. Where the host has /proc it reads
// each process's argv, which /proc/<pid>/cmdline holds NUL-separated, so a
// quoted argument that holds several words stays one argument, and reads its
// working directory. Elsewhere it falls back to ps, which cannot tell the
// arguments apart or give a directory.
func hostProcs() ([]mgmtProc, error) {
	_, err := os.Stat("/proc/self/cmdline")
	if err == nil {
		return procsAt("/proc")
	}

	out, err := exec.Command("ps", "-Ao", "pid=,args=").Output() //nolint:noctx // ps returns at once
	if err != nil {
		return nil, fmt.Errorf("run ps: %w", err)
	}

	return parseProcs(out), nil
}

// procsAt lists the processes that the proc file system mounted at root
// holds. A process that ends while it is read, or that has no command line,
// is passed over. A working directory the caller may not read stays empty.
func procsAt(root string) ([]mgmtProc, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", root, err)
	}

	var procs []mgmtProc

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}

		raw, err := os.ReadFile(filepath.Join(root, e.Name(), "cmdline")) //nolint:gosec // a fixed file of the proc file system
		if err != nil {
			continue
		}

		args := parseCmdline(raw)
		if len(args) == 0 {
			continue
		}

		cwd, _ := os.Readlink(filepath.Join(root, e.Name(), "cwd"))

		procs = append(procs, mgmtProc{pid: pid, args: args, cwd: cwd})
	}

	return procs, nil
}

// parseCmdline splits the contents of /proc/<pid>/cmdline into arguments.
func parseCmdline(raw []byte) []string {
	raw = bytes.TrimSuffix(raw, []byte{0})
	if len(raw) == 0 {
		return nil
	}

	var args []string

	for _, a := range bytes.Split(raw, []byte{0}) {
		args = append(args, string(a))
	}

	return args
}
