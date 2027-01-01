package jobexec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// blocDeploy is what the vault.mgmt.create and bosh.ocf.create verbs read
// from the host they run on, made explicit. Both deploy one env of the
// bloc through its mgmt director.
type blocDeploy struct {
	// genesis is the template of each genesis run: its executable, the
	// deployments directory, the environment it inherits, the cancel budget
	// and margin, and how a cancel interrupts it.
	genesis genesisRun

	// stateHome is ocfp's state home. Each env's own state goes under a
	// directory of its kind in it.
	stateHome string

	// bloc reads the bloc this host serves from its enrollment.
	bloc func() (string, error)

	// inputs gathers what the env file is rendered from, for the bloc.
	inputs func(bloc string) (blocenv.Inputs, error)

	// probe reports whether something answers at addr.
	probe func(ctx context.Context, addr string) bool

	// procs lists the host's processes.
	procs func() ([]mgmtProc, error)

	// boshProcs lists them for the check for a running create-env.
	boshProcs func() ([]mgmtProc, error)

	// aside reports whether a listed process stays out of the env's way,
	// such as a read of the BOSH inventory, so that the busy check passes
	// it over. Nil passes over none.
	aside func(pid int) bool

	// commit commits the file, named relative to repo, to repo's git
	// checkout. It is called only when repo is one.
	commit func(ctx context.Context, repo, file string) error

	// self is this process's pid.
	self int
}

// blocKind is what tells the two verbs apart in the steps they share.
type blocKind struct {
	// verb is the verb's name, and state the directory of the state home
	// that holds its envs' state.
	verb, state string

	// render renders the env file.
	render func(blocenv.Inputs) (blocenv.Rendered, error)

	// envFile is where the bloc's env file sits under the deployments
	// directory, set for a verb whose render keeps the stemcell pool
	// that the file names.
	envFile func(bloc string) string

	// The codes the shared steps refuse with.
	configMissing, handEdited, busy, mgmtDown, deployFailed string
}

// blocRun is one run of either verb, and what its steps hand on to the
// later ones.
type blocRun struct {
	d blocDeploy
	k blocKind
	j Job

	// in is what the env file was rendered from, and rendered the env file.
	in       blocenv.Inputs
	rendered blocenv.Rendered

	// repo is the deployment repository's directory, and state the env's
	// state directory.
	repo, state string

	// unlock gives back the env's lock, which the preflight step takes for
	// the rest of the run.
	unlock func()

	// listFatal holds the FATAL lines that the last boshList run wrote on
	// its standard error, one to a line, or nothing.
	listFatal string
}

// blocStep is one step of a verb.
type blocStep struct {
	name string
	run  func(context.Context) (string, int, error)
}

// newBlocRun starts a run of the verb of kind k.
func newBlocRun(d blocDeploy, k blocKind, j Job) *blocRun {
	return &blocRun{d: d, k: k, j: j, unlock: func() {}}
}

// runSteps runs steps in order, and stops at the first one that does not
// succeed. The env's lock, once taken, is given back at the end.
func (x *blocRun) runSteps(ctx context.Context, steps []blocStep) (int, error) {
	defer func() { x.unlock() }()

	for _, s := range steps {
		err := x.j.Checkpoint()
		if err != nil {
			return 0, err
		}

		code, err := x.step(s.name, func() (string, int, error) { return s.run(ctx) })
		if err != nil || code != 0 {
			return code, err
		}
	}

	return 0, nil
}

// step runs fn between the step's step_started and step_finished records.
// fn returns the finished record's message and the step's exit code. A
// refusal is reported as a warning, a line on stderr, and the failed
// step's message, all reading "CODE: reason", and the job ends with exit
// code 1. Any other error ends the job as it is.
func (x *blocRun) step(name string, fn func() (string, int, error)) (int, error) {
	err := x.j.Emit(progress.Event{Kind: progress.EventStepStarted, Step: name})
	if err != nil {
		return 0, err
	}

	msg, code, err := fn()

	var (
		refusal *mgmtenv.Refusal
		failure *mgmtStepError
	)

	switch {
	case errors.As(err, &refusal):
		msg, code = refusal.Error(), 1

		err = x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: name, Message: msg})
		if err == nil {
			err = x.j.Log("stderr", msg)
		}
	case errors.As(err, &failure):
		msg, code = failure.Error(), 1
		err = x.j.Log("stderr", msg)
	}

	if err != nil {
		return 0, err
	}

	outcome := outcomeSucceeded
	if code != 0 {
		outcome = outcomeFailed
	}

	err = x.j.Emit(progress.Event{Kind: progress.EventStepFinished, Step: name, Outcome: outcome, Message: msg})
	if err != nil {
		return 0, err
	}

	return code, nil
}

// render renders the env file in memory, from the bloc config and vault.
// The preflight step writes it, once it knows nothing else acts on the env.
func (x *blocRun) render(context.Context) (string, int, error) {
	bloc, err := x.d.bloc()
	if err != nil {
		return "", 0, mgmtenv.Refuse(x.k.configMissing, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	in, err := x.d.inputs(bloc)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if x.k.envFile != nil && enroll.ValidBloc(bloc) {
		in.Written, err = mgmtenv.WrittenPool(filepath.Join(x.d.genesis.deployments, x.k.envFile(bloc)))
		if err != nil {
			return "", 0, stepFailed(err)
		}
	}

	x.in = in

	x.rendered, err = x.k.render(in)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	x.repo = filepath.Join(x.d.genesis.deployments, x.rendered.Repo)

	info, err := os.Stat(filepath.Join(x.repo, ".genesis"))
	if err != nil || !info.IsDir() {
		return "", 0, mgmtenv.Refuse(x.k.configMissing, "the deployments directory has no %s repository, a directory with a .genesis directory in it, to hold the env file", x.rendered.Repo)
	}

	x.state = filepath.Join(x.d.stateHome, x.k.state, x.rendered.Env)

	msg := fmt.Sprintf("rendered %s.yml in the %s repository from the bloc config and vault", x.rendered.Env, x.rendered.Repo)

	return msg + x.rendered.StemcellPoolNote, 0, nil
}

// envFile is the env file's path.
func (x *blocRun) envFile() string { return filepath.Join(x.repo, x.rendered.Env+".yml") }

// gatePassed is the marker that the gate writes once it passes.
func (x *blocRun) gatePassed() string { return filepath.Join(x.state, "gate-passed") }

// updatePendingFile is the record an update verb writes, under the state
// directory of the env it updates, before it first changes the deployment.
// The gate of a create or an update removes it. While it exists, the
// deployment is partway through an update: an update that runs again
// finishes it, and create does not take the deployment for one it already
// built and checked.
const updatePendingFile = "update-pending"

// updatePending is the env's update record.
func (x *blocRun) updatePending() string { return filepath.Join(x.state, updatePendingFile) }

// writeUpdatePending writes the env's update record.
func (x *blocRun) writeUpdatePending() error {
	err := os.WriteFile(x.updatePending(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
	if err != nil {
		return stepFailed(fmt.Errorf("write the update record of %s: %w", x.rendered.Env, err))
	}

	return nil
}

// removeUpdatePending removes the env's update record, which a missing one
// leaves as it is.
func (x *blocRun) removeUpdatePending() error {
	err := os.Remove(x.updatePending())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return stepFailed(fmt.Errorf("remove the update record of %s: %w", x.rendered.Env, err))
	}

	return nil
}

// claim takes the env's lock, refuses while a genesis process acts on the
// env, passing over one that aside stands aside, and refuses unless the mgmt director answers, since both verbs
// deploy through it.
func (x *blocRun) claim(ctx context.Context) error {
	err := os.MkdirAll(x.state, 0o700)
	if err != nil {
		return stepFailed(fmt.Errorf("make the state directory of %s: %w", x.rendered.Env, err))
	}

	f, err := os.OpenFile(filepath.Join(x.state, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the env's own lock under ocfp's state home
	if err != nil {
		return stepFailed(fmt.Errorf("open the lock of %s: %w", x.rendered.Env, err))
	}

	err = lockOut(f)
	if err != nil {
		_ = f.Close()

		// The lock says nothing of its holder.
		return mgmtenv.Refuse(x.k.busy, "another job on this host holds the lock of %s, and this run can't tell which job", x.rendered.Env)
	}

	x.unlock = func() { unlockClose(f) }

	procs, err := x.d.procs()
	if err != nil {
		return stepFailed(fmt.Errorf("list the host's processes: %w", err))
	}

	for _, p := range procs {
		if p.pid != x.d.self && actsOnEnv(p, x.rendered.Env, x.repo) && (x.d.aside == nil || !x.d.aside(p.pid)) {
			return mgmtenv.Refuse(x.k.busy, "genesis is running for %s as process %d, so this run leaves the env alone", x.rendered.Env, p.pid)
		}
	}

	if !x.d.probe(ctx, net.JoinHostPort(x.rendered.MgmtDirectorIP, mgmtDirectorPort)) {
		return mgmtenv.Refuse(x.k.mgmtDown, "the mgmt director of the bloc does not answer on port %s, and %s deploys through it", mgmtDirectorPort, x.rendered.Env)
	}

	return nil
}

// writeEnvFile writes the env file and commits it to the repository when
// the repository is a git checkout. A commit that fails is a warning, since
// the env file is in place either way. Nothing is ever pushed. It returns
// how the step's summary ends. Every verb writes it in its preflight.
func (x *blocRun) writeEnvFile(ctx context.Context) (string, error) {
	fetched, err := x.ensureKit(ctx, blocStepPreflight, x.in.Kit, x.rendered.KitVersion)
	if err != nil {
		return "", err
	}

	wrote, err := x.writeEnv(ctx, blocStepPreflight)
	if err != nil {
		return "", err
	}

	if fetched != "" {
		wrote += fmt.Sprintf(", and genesis fetched kit %s into the %s repository", fetched, x.rendered.Repo)
	}

	return wrote, nil
}

// writeEnv is writeEnvFile without the kit.
func (x *blocRun) writeEnv(ctx context.Context, step string) (string, error) {
	if x.rendered.UnfitPool != nil {
		return "", stepFailed(x.rendered.UnfitPool)
	}

	changed, err := blocenv.Write(x.envFile(), x.rendered.Body, x.k.handEdited)
	if err != nil {
		return "", stepFailed(err)
	}

	if !changed {
		return "the env file is unchanged", nil
	}

	git, err := fileExists(filepath.Join(x.repo, ".git"))
	if err != nil || !git || x.d.commit == nil {
		return "the env file was written", nil //nolint:nilerr // a repository that cannot be read as a checkout is not one
	}

	err = x.d.commit(ctx, x.repo, filepath.Base(x.envFile()))
	if err != nil {
		err = x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: step, Message: fmt.Sprintf(
			"the env file was written but not committed to the %s repository: %s", x.rendered.Repo, quote(err.Error()))})
		if err != nil {
			return "", err
		}
	}

	return "the env file was written", nil
}

// secrets adds the secrets the env lacks to vault.
func (x *blocRun) secrets(ctx context.Context) (string, int, error) {
	code, err := x.runGenesis(ctx, blocStepSecrets, nil, "add-secrets")

	return "", code, err
}

// deploy deploys the env through the mgmt director.
func (x *blocRun) deploy(ctx context.Context) (string, int, error) {
	code, err := x.runGenesis(ctx, blocStepDeploy, nil, genesisDeployArgs()...)
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(x.k.deployFailed, "genesis deploy exited %d for %s; the job's log holds its output", code, x.rendered.Deployment)
	}

	return "", 0, nil
}

// The steps the two verbs share, by name.
const (
	blocStepRender    = "render"
	blocStepPreflight = "preflight"
	blocStepSecrets   = "secrets"
	blocStepDeploy    = "deploy"
	blocStepGate      = "gate"
)

// runGenesis runs `genesis <env> <args...>` in the env's own repository for
// the step, with its standard output going to stdout when that is set and
// to the job's log otherwise. It names the repository itself, because the
// mgmt vault's env shares its name with the mgmt director's.
func (x *blocRun) runGenesis(ctx context.Context, step string, stdout io.Writer, args ...string) (int, error) {
	return x.runGenesisTo(ctx, step, stdout, nil, args...)
}

// runGenesisTo is runGenesis with genesis's standard error going to stderr
// when that is set, and to the job's log otherwise.
func (x *blocRun) runGenesisTo(ctx context.Context, step string, stdout, stderr io.Writer, args ...string) (int, error) {
	r := x.d.genesis
	r.step, r.args, r.env, r.stdout, r.stderr = step, args, x.rendered.Env, stdout, stderr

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

	return r.runGenesis(ctx, x.j, path, genesisTarget{name: x.rendered.Env, dir: x.repo})
}

// boshRead runs `genesis <env> <args...>` for the step and returns what it
// wrote on its standard output, which goes to no log.
func (x *blocRun) boshRead(ctx context.Context, step string, args ...string) (*boundedBuffer, int, error) {
	buf := &boundedBuffer{}

	// The job's log still gets every line genesis writes on its standard
	// error, and a failed run keeps its FATAL lines for the refusal.
	out := &genesisOutput{j: x.j, step: step}
	fatal := &fatalLines{}

	code, err := x.runGenesisTo(ctx, step, buf, io.MultiWriter(out.stream("stderr"), fatal), args...)
	out.flush()

	x.listFatal = fatal.String()

	return buf, code, err
}

// boshList runs `genesis <env> bosh <args...>` for the step and returns the
// rows of its --json output. A run that exits other than 0 returns its
// exit code and no rows.
func (x *blocRun) boshList(ctx context.Context, step string, args ...string) ([]map[string]any, int, error) {
	buf, code, err := x.boshRead(ctx, step, append(append([]string{"bosh"}, args...), "--json")...)
	if err != nil || code != 0 {
		return nil, code, err
	}

	if buf.over {
		return nil, 0, stepFailed(fmt.Errorf("the output of bosh %s is larger than the step reads", args[len(args)-1]))
	}

	rows, err := boshRows(buf.Bytes())
	if err != nil {
		return nil, 0, stepFailed(err)
	}

	return rows, 0, nil
}

// checkAbsent asks the director for the run's deployment by name, once its
// list has left that deployment out, and refuses unless the director says
// that it has none. A list leaves out what the login may not read, so a
// create that took its word could deploy over something that works. target is
// what HeldArgs takes. A director that does not let the login ask gives the
// code hidden, and any other answer gives unread.
func (x *blocRun) checkAbsent(ctx context.Context, director, hidden, unread string, target ...string) error {
	out, exit, err := x.boshRead(ctx, blocStepPreflight, boshinventory.HeldArgs(x.rendered.Deployment, target...)...)
	if err != nil {
		return err
	}

	switch boshinventory.HeldFrom(exit, out.Bytes()) {
	case boshinventory.HeldNot:
		return nil
	case boshinventory.HeldHidden:
		return mgmtenv.Refuse(hidden, "the %s director does not list %s, but it says that the login genesis uses may not read it, so one that works may be there and nothing was deployed; give that login the right to read every deployment on the director, and run %s again", director, x.rendered.Deployment, x.k.verb)
	case boshinventory.HeldUnread:
	}

	return mgmtenv.Refuse(unread, "the %s director does not list %s, and its answer to a request for it by name does not say that it is not there (genesis exited %d%s), so nothing was deployed; run %s again once the director answers", director, x.rendered.Deployment, exit, x.fatalNote(), x.k.verb)
}

// stemcellName names the pinned stemcell by its OS and version.
func (x *blocRun) stemcellName() string {
	return x.rendered.StemcellOS + "/" + x.rendered.StemcellVersion
}

// isPinnedStemcell reports whether a row of bosh stemcells is the pinned
// stemcell, matched on its OS and version. The version of a stemcell that
// a deployment uses carries a trailing star, which is dropped.
func (x *blocRun) isPinnedStemcell(r map[string]any) bool {
	return rowString(r, "os") == x.rendered.StemcellOS &&
		strings.TrimRight(rowString(r, "version"), "*") == x.rendered.StemcellVersion
}

// listsPinnedStemcell reports whether the director that genesis reaches with
// the bosh flags lists the pinned stemcell. A run that fails returns its exit
// code.
func (x *blocRun) listsPinnedStemcell(ctx context.Context, step string, flags ...string) (bool, int, error) {
	rows, code, err := x.boshList(ctx, step, append(flags, "stemcells")...)
	if err != nil || code != 0 {
		return false, code, err
	}

	return slices.ContainsFunc(rows, x.isPinnedStemcell), 0, nil
}

// ensureStemcell gives the director that genesis reaches with the bosh flags
// the pinned stemcell, which it asks the director to fetch by its URL with the
// SHA-1 to check, unless the director lists it already. A list that fails is
// the refusal of loadFailed, and an upload that fails is a refusal with code.
// It returns the step's summary.
func (x *blocRun) ensureStemcell(ctx context.Context, step, who, code string, flags ...string) (string, error) {
	listed, exit, err := x.listsPinnedStemcell(ctx, step, flags...)
	if err != nil {
		return "", err
	}

	if exit != 0 {
		return "", x.loadFailed(exit)
	}

	if listed {
		return who + " already has stemcell " + x.stemcellName(), nil
	}

	exit, err = x.runGenesis(ctx, step, nil,
		append(append([]string{"bosh"}, flags...), "upload-stemcell", "--sha1="+x.rendered.StemcellSHA1, x.rendered.StemcellURL)...)
	if err != nil {
		return "", err
	}

	if exit != 0 {
		return "", mgmtenv.Refuse(code, "genesis bosh upload-stemcell exited %d while giving %s stemcell %s for %s; the job's log holds its output", exit, who, x.stemcellName(), x.rendered.Env)
	}

	return who + " fetched stemcell " + x.stemcellName() + " and checked its SHA-1", nil
}

// fatalNote ends a refusal for a genesis list that failed with genesis's
// FATAL lines, or with nothing when it wrote none.
func (x *blocRun) fatalNote() string {
	if x.listFatal == "" {
		return ""
	}

	return ", and genesis said " + x.listFatal
}

// infoFailure ends the refusal for a genesis info that failed. It gives
// genesis's FATAL lines when it wrote any, since the rest of its output,
// which holds the director's credentials, never reaches the job.
func infoFailure(fatal *fatalLines) string {
	said := fatal.String()
	if said == "" {
		return "; its output is withheld, since it holds the director's credentials"
	}

	return ", and genesis said " + said
}

// loadFailed is the refusal for a genesis run that listed from the director
// and exited with code. It gives genesis's FATAL lines when it wrote any, and
// otherwise points at the job's log.
func (x *blocRun) loadFailed(code int) error {
	if x.listFatal == "" {
		return mgmtenv.Refuse(mgmtenv.CodeEnvLoadFailed, "genesis exited %d for %s while it read the director; the job's log holds its output", code, x.rendered.Env)
	}

	return mgmtenv.Refuse(mgmtenv.CodeEnvLoadFailed, "genesis exited %d for %s while it read the director, and said %s", code, x.rendered.Env, x.listFatal)
}

// fatalLines collects the lines of genesis's standard error that start with
// FATAL, up to a few, each cut short, joined with a semicolon.
type fatalLines struct {
	line  []byte
	found []string

	// ended is set once the line held is as long as it may get, and was
	// taken, so the rest of it is dropped.
	ended bool

	// mask withholds the values that a failed secret check quotes, since a
	// refusal that gives these lines is the job's error and result.
	mask secretMask
}

const (
	maxFatalLines = 4
	maxFatalBytes = 300
)

func (f *fatalLines) Write(p []byte) (int, error) {
	n := len(p)

	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')

		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}

		take := 0
		if !f.ended {
			take = min(len(chunk), 4*maxFatalBytes-len(f.line))
			f.line = append(f.line, chunk[:take]...)
		}

		if take < len(chunk) {
			// The mask reads the part that fits before the part that
			// does not.
			if !f.ended {
				f.end()
				f.ended = true
			}

			f.mask.dropped(chunk[take:])
		}

		if i < 0 {
			break
		}

		if !f.ended {
			f.end()
		}

		f.ended = false
		p = p[i+1:]
	}

	return n, nil
}

// end takes the line held so far.
func (f *fatalLines) end() {
	line, kept := f.mask.line(string(f.line))
	f.line = f.line[:0]

	if !kept {
		return
	}

	line = strings.TrimSpace(line)

	i := strings.Index(line, "[FATAL]")
	if i < 0 || len(f.found) >= maxFatalLines {
		return
	}

	line = strings.TrimSpace(line[i+len("[FATAL]"):])
	if len(line) > maxFatalBytes {
		line = line[:maxFatalBytes] + "..."
	}

	if line != "" {
		f.found = append(f.found, quote(line))
	}
}

// String returns the lines found, so far as the last full line.
func (f *fatalLines) String() string {
	if len(f.line) > 0 {
		f.end()
	}

	return strings.Join(f.found, "; ")
}

// unrunning splits the rows of `bosh instances --ps` into those that
// belong to the deployment's long-running instance groups, which it returns,
// and a description of each that is not running. An errand never stays
// running, so the rows of an instance group with lifecycle errand are left
// out. The deployment's manifest is read only when a row is not running,
// because it alone says which groups are errands.
func (x *blocRun) unrunning(ctx context.Context, step, code string, rows []map[string]any) ([]map[string]any, []string, error) {
	var notRunning bool

	for _, r := range rows {
		if rowString(r, "process_state") != "running" {
			notRunning = true

			break
		}
	}

	if !notRunning {
		return rows, nil, nil
	}

	errands, err := x.errandGroups(ctx, step, code)
	if err != nil {
		return nil, nil, err
	}

	var (
		kept []map[string]any
		down []string
	)

	for _, r := range rows {
		group, _, _ := strings.Cut(rowString(r, "instance"), "/")
		if errands[group] {
			continue
		}

		kept = append(kept, r)

		if rowString(r, "process_state") != "running" {
			down = append(down, strings.TrimSpace(rowString(r, "instance")+" "+rowString(r, "process"))+" is "+rowString(r, "process_state"))
		}
	}

	return kept, down, nil
}

// errandGroups is the set of instance groups of the deployment's manifest
// that have lifecycle errand.
func (x *blocRun) errandGroups(ctx context.Context, step, code string) (map[string]bool, error) {
	groups, err := x.manifestGroups(ctx, step, code)
	if err != nil {
		return nil, err
	}

	errands := map[string]bool{}

	for _, g := range groups {
		if g.Lifecycle == "errand" {
			errands[g.Name] = true
		}
	}

	return errands, nil
}

// instanceGroup is what the verbs read of a manifest's instance group.
type instanceGroup struct {
	Name      string `yaml:"name"`
	Lifecycle string `yaml:"lifecycle"`
}

// manifestGroups lists the instance groups of the manifest that the director
// holds of the deployment. It reads `genesis <env> bosh manifest`, whose
// output can hold credentials, so it goes to no log. The director holds a
// manifest only once a deploy has updated every instance group.
func (x *blocRun) manifestGroups(ctx context.Context, step, code string) ([]instanceGroup, error) {
	var buf boundedBuffer

	exit, err := x.runGenesis(ctx, step, &buf, "bosh", "manifest", "--json")
	if err != nil {
		return nil, err
	}

	if exit != 0 {
		return nil, mgmtenv.Refuse(code, "genesis bosh manifest exited %d for %s; the job's log holds its output", exit, x.rendered.Deployment)
	}

	out := buf.Bytes()

	i := bytes.IndexByte(out, '{')
	if i < 0 || buf.over {
		return nil, mgmtenv.Refuse(code, "the manifest of %s is not one the step reads", x.rendered.Deployment)
	}

	var doc struct {
		Blocks []string `json:"Blocks"`
	}

	err = json.Unmarshal(out[i:], &doc)
	if err != nil {
		return nil, mgmtenv.Refuse(code, "the manifest of %s is not one the step reads: %s", x.rendered.Deployment, quote(err.Error()))
	}

	var manifest struct {
		Groups []instanceGroup `yaml:"instance_groups"`
	}

	err = yaml.Unmarshal([]byte(strings.Join(doc.Blocks, "\n")), &manifest)
	if err != nil {
		return nil, mgmtenv.Refuse(code, "the manifest of %s is not one the step reads: %s", x.rendered.Deployment, quote(err.Error()))
	}

	return manifest.Groups, nil
}

// blocConfigMap is the map at entry.<key> of the bloc config's deployments
// map, or nil when the config has none. A value that is no map with string
// keys is a refusal with code.
func blocConfigMap(cfg *config.Config, entryName, key, code string) (map[string]any, error) {
	if cfg == nil {
		return nil, nil
	}

	entry := cfg.Deployments.Entry(entryName)
	if entry == nil || entry.Raw[key] == nil {
		return nil, nil
	}

	name := "deployments." + entryName + "." + key

	switch m := entry.Raw[key].(type) {
	case map[string]any:
		return m, nil
	case map[any]any:
		out := make(map[string]any, len(m))
		for k, v := range m {
			s, ok := k.(string)
			if !ok {
				return nil, mgmtenv.Refuse(code, "%s has a key that is not a string", name)
			}

			out[s] = v
		}

		return out, nil
	}

	return nil, mgmtenv.Refuse(code, "%s in the bloc config is not a map", name)
}

// hostBlocDeploy is what either verb reads from the host it runs on, with
// the verb's cancel budget and the gathering of its inputs.
func hostBlocDeploy(budget time.Duration, inputs func(string) (blocenv.Inputs, error)) blocDeploy {
	return blocDeploy{
		genesis:   hostGenesisRun("", nil, budget),
		stateHome: config.StateHome(),
		bloc:      func() (string, error) { return blocAt(workerunit.EtcDir) },
		inputs:    inputs,
		probe:     probeTCP,
		procs:     hostProcs,
		boshProcs: hostBoshProcs,
		aside:     hostAside,
		commit:    gitCommit,
		self:      os.Getpid(),
	}
}

// hostBlocInputs gathers what an env file is rendered from: the bloc
// config's deployment mode for repo and the overrides at
// deployments.<entry>.<key>, when key is set, the bloc's vault, and the
// PVE stemcell pins. Its refusals never carry the errors of the config or
// vault, which could quote what those hold. repo of "" names the bloc's
// secrets backend.
func hostBlocInputs(bloc, repo, entry, key, code string) (blocenv.Inputs, error) {
	cfg, err := config.LoadWithParams("", bloc)
	if err != nil {
		return blocenv.Inputs{}, mgmtenv.Refuse(code, "the bloc config of %s cannot be loaded", bloc)
	}

	if repo == "" {
		repo = cfg.SecretsBackendName()
	}

	var overrides map[string]any

	if key != "" {
		overrides, err = blocConfigMap(cfg, entry, key, code)
		if err != nil {
			return blocenv.Inputs{}, err
		}
	}

	// The mgmt env's map holds the stemcell that every director of the
	// bloc runs.
	mgmtOverrides, err := blocConfigMap(cfg, "bosh", "mgmt", code)
	if err != nil {
		return blocenv.Inputs{}, err
	}

	client, err := vault.NewClientForBloc(bloc)
	if err != nil {
		return blocenv.Inputs{}, vaultRefusal(err, mgmtenv.Refuse(code, "the vault of bloc %s cannot be reached with the host's credentials", bloc))
	}

	kit := repo
	if cfg.GetDeploymentMode(repo) == config.DeploymentModeDev {
		kit = "dev"
	}

	return blocenv.Inputs{
		Bloc: bloc, Kit: kit, Repo: repo, Vault: vault.NewSafe(client), FromInception: client.ReadsInceptionOf(bloc),
		Overrides: overrides, MgmtOverrides: mgmtOverrides, Pins: mgmtenv.PVEPins(), Pools: pvepool.List,
	}, nil
}

// splitIPs splits the ips column of `bosh vms`, which lists an instance's
// addresses apart by commas, spaces, or newlines.
func splitIPs(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' })
}
