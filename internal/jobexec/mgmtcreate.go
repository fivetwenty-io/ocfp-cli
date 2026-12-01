package jobexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// The steps of the mgmt director verb, in the order it runs them.
const (
	mgmtStepRender    = "render"
	mgmtStepPreflight = "preflight"
	mgmtStepSecrets   = "secrets"
	mgmtStepDeploy    = "deploy"
)

// mgmtCreateBudget is how long bosh.mgmt.create has to stop once a cancel
// arrives. Genesis gets an interrupt and most of it to stop create-env,
// which writes its state as it stops.
const mgmtCreateBudget = 90 * time.Second

// mgmtRepo is the deployment repository, under the deployments directory,
// that holds the bloc's BOSH director envs.
const mgmtRepo = "bosh"

// mgmtCreate is the bosh.mgmt.create verb, with what it reads from its host
// made explicit.
type mgmtCreate struct {
	// genesis is the template of each genesis run: its executable, the
	// deployments directory, the environment it inherits, the cancel budget
	// and margin, and how a cancel interrupts it.
	genesis genesisRun

	// stateHome is ocfp's state home. The env's own state goes under
	// mgmt/<env> in it.
	stateHome string

	// bloc reads the bloc this host serves from its enrollment.
	bloc func() (string, error)

	// inputs gathers what the env file is rendered from, for the bloc.
	inputs func(bloc string) (mgmtenv.Inputs, error)

	// probe reports whether something answers at addr.
	probe func(ctx context.Context, addr string) bool

	// procs lists the host's processes.
	procs func() ([]mgmtProc, error)

	// commit commits the file, named relative to repo, to repo's git
	// checkout. It is called only when repo is one.
	commit func(ctx context.Context, repo, file string) error

	// fetch writes what the stemcell's URL serves to w. When it is nil, the
	// step fetches over HTTP.
	fetch func(ctx context.Context, src string, w io.Writer) error

	// self is this process's pid.
	self int
}

// mgmtRun is one run of the verb, and what its steps hand on to the later
// ones.
type mgmtRun struct {
	m mgmtCreate
	j Job

	rendered mgmtenv.Rendered
	paths    mgmtPaths
	plan     mgmtPlan

	// unlock gives back the env's lock, which the preflight step takes for
	// the rest of the run.
	unlock func()
}

// mgmtStepError is a step that failed for a reason that is no refusal,
// such as a file that could not be written. The verb reports it on stderr
// and fails the step.
type mgmtStepError struct{ err error }

func (e *mgmtStepError) Error() string { return e.err.Error() }
func (e *mgmtStepError) Unwrap() error { return e.err }

// stepFailed wraps err as a failed step, or passes on a refusal as it is.
func stepFailed(err error) error {
	var r *mgmtenv.Refusal
	if errors.As(err, &r) {
		return err
	}

	return &mgmtStepError{err: err}
}

// create runs the verb's steps in order, and stops at the first one that
// does not succeed.
func (m mgmtCreate) create(ctx context.Context, j Job) (int, error) {
	x := &mgmtRun{m: m, j: j, unlock: func() {}}
	defer func() { x.unlock() }()

	for _, s := range []struct {
		name string
		run  func(context.Context) (string, int, error)
	}{
		{mgmtStepRender, x.render},
		{mgmtStepPreflight, x.preflight},
		{mgmtStepSecrets, x.secrets},
		{mgmtStepDeploy, x.deploy},
		{mgmtStepStemcell, x.stemcell},
		{mgmtStepGate, x.gate},
	} {
		err := j.Checkpoint()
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
func (x *mgmtRun) step(name string, fn func() (string, int, error)) (int, error) {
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
func (x *mgmtRun) render(context.Context) (string, int, error) {
	bloc, err := x.m.bloc()
	if err != nil {
		return "", 0, mgmtenv.Refuse(mgmtenv.CodeConfigMissing, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	in, err := x.m.inputs(bloc)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	x.rendered, err = mgmtenv.Render(in)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	repo := filepath.Join(x.m.genesis.deployments, mgmtRepo)

	info, err := os.Stat(filepath.Join(repo, ".genesis"))
	if err != nil || !info.IsDir() {
		return "", 0, mgmtenv.Refuse(mgmtenv.CodeConfigMissing, "the deployments directory has no %s repository, a directory with a .genesis directory in it, to hold the env file", mgmtRepo)
	}

	x.paths = mgmtPaths{env: x.rendered.Env, repo: repo, state: filepath.Join(x.m.stateHome, "mgmt", x.rendered.Env)}

	return fmt.Sprintf("rendered %s.yml from the bloc config and vault", x.rendered.Env), 0, nil
}

// preflight takes the env's lock, decides how the run goes on, and writes
// the env file unless the run resumes a deployed director.
func (x *mgmtRun) preflight(ctx context.Context) (string, int, error) {
	p := mgmtPreflight{paths: x.paths, directorIP: x.rendered.DirectorIP, probe: x.m.probe, procs: x.m.procs, self: x.m.self}

	unlock, err := p.lockEnv()
	if err != nil {
		return "", 0, stepFailed(err)
	}

	x.unlock = unlock

	x.plan, err = p.plan(ctx)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if x.plan.resume {
		return x.plan.summary + ", and the env file is left as it is", 0, nil
	}

	changed, err := mgmtenv.Write(x.paths.envFile(), x.rendered.Body)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if !changed {
		return x.plan.summary + ", and the env file is unchanged", 0, nil
	}

	err = x.commitEnvFile(ctx)
	if err != nil {
		return "", 0, err
	}

	return x.plan.summary + ", and the env file was written", 0, nil
}

// commitEnvFile commits the env file to the deployment repository when the
// repository is a git checkout. A commit that fails is a warning, since the
// env file is in place either way. Nothing is ever pushed.
func (x *mgmtRun) commitEnvFile(ctx context.Context) error {
	git, err := fileExists(filepath.Join(x.paths.repo, ".git"))
	if err != nil || !git || x.m.commit == nil {
		return nil //nolint:nilerr // a repository that cannot be read as a checkout is not one
	}

	err = x.m.commit(ctx, x.paths.repo, filepath.Base(x.paths.envFile()))
	if err == nil {
		return nil
	}

	return x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: mgmtStepPreflight, Message: fmt.Sprintf(
		"the env file was written but not committed to the %s repository: %s", mgmtRepo, quote(err.Error()))})
}

// secrets adds the secrets the env lacks to vault.
func (x *mgmtRun) secrets(ctx context.Context) (string, int, error) {
	if x.plan.resume {
		return "skipped, since the director is deployed", 0, nil
	}

	code, err := x.runGenesis(ctx, mgmtStepSecrets, nil, "add-secrets")

	return "", code, err
}

// deploy runs create-env through genesis. Whatever comes of it, the
// create-env state that the deploy cache then holds is copied into the
// attempt's directory, so that a later attempt can start from it.
func (x *mgmtRun) deploy(ctx context.Context) (string, int, error) {
	if x.plan.resume {
		return "skipped, since the director is deployed", 0, nil
	}

	code, err := x.runGenesis(ctx, mgmtStepDeploy, nil, append(genesisDeployArgs(), x.plan.deployArgs...)...)

	rescueErr := mgmtPreflight{paths: x.paths}.rescue(x.plan.attempt)
	if rescueErr != nil && err == nil {
		err = x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: mgmtStepDeploy, Message: "the deploy's create-env state could not be copied out of the deploy cache: " + quote(rescueErr.Error())})
	}

	return "", code, err
}

// runGenesis runs `genesis <env> <args...>` for the step, with its standard
// output going to stdout when that is set and to the job's log otherwise.
func (x *mgmtRun) runGenesis(ctx context.Context, step string, stdout io.Writer, args ...string) (int, error) {
	r := x.m.genesis
	r.step, r.args, r.env, r.stdout = step, args, x.paths.env, stdout

	return r.deploy(ctx, x.j)
}
