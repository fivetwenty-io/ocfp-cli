package jobexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// envFixOnDeploy is the Genesis setting for what a deploy does with secrets
// that need fixing. A bastion sets fix_on_deploy to ask, and a question with
// nobody to answer it would end a deploy with a fatal prompt, so a verb's
// genesis always gets never.
const envFixOnDeploy = "GENESIS_FIX_ON_DEPLOY"

// These settings make genesis, or a tool that it or a kit starts, write out
// the values they handle, credentials included. A job's output is kept, so a
// verb's genesis never gets them, whatever the shell or the host has set.
//
// GENESIS_DEV_MODE turns redaction off as well. It still reaches genesis,
// because it also decides whether Genesis accepts development builds of its
// tools, and a host may run those.
const (
	// envDebug makes safe write each vault request and answer to stderr,
	// and envTrace makes spruce write the merged data there.
	envDebug = "DEBUG"
	envTrace = "TRACE"

	// envHookXtrace makes a kit's Bash hooks trace every command they run.
	envHookXtrace = "GENESIS_HOOK_XTRACE"

	// envTraceSecrets lifts the redaction in Genesis's traces and in its
	// stack traces.
	envTraceSecrets = "GENESIS_TRACE_SECRETS"
)

// genesisStopMargin is how much of the cancel budget a Genesis verb keeps
// back after it interrupts genesis, to kill genesis if it has not stopped,
// close its output, and report before the wrapper's own kill.
const genesisStopMargin = 3 * time.Second

// genesisPipeGrace is how long a verb reads a command's output after the
// command exits. A process that the command left behind can hold the output
// open, and the verb closes it once this passes. Where the verb reads through
// pipeOutput, only the time that it waits with nothing to read counts.
const genesisPipeGrace = 2 * time.Second

// genesisRun is one run of genesis for one environment, which the
// genesis.deploy and genesis.diff verbs share, with what it reads from its
// host made explicit.
type genesisRun struct {
	// step is the verb's name, which its step records carry.
	step string

	// args follow the environment's name on genesis's command line.
	args []string

	// budget is the verb's cancel budget, and margin how much of what is
	// left of it the run keeps back from genesis after an interrupt.
	budget time.Duration
	margin time.Duration

	// lookPath finds the genesis executable.
	lookPath func(string) (string, error)

	// deployments is the directory that holds the deployment repositories.
	deployments string

	// env is the environment to act on, which must not be empty.
	env string

	// kind, when set, is the deployment type of the one repository to act
	// in, for an environment that repositories of several types hold.
	kind string

	// environ is the environment this process runs with, which genesis
	// inherits less the entries that genesisChildEnv takes out.
	environ []string

	// interrupter readies the interrupt that a cancel sends genesis. It
	// returns the interrupt and a release to call once genesis has exited.
	interrupter func() (interrupt func(p *os.Process) error, release func())

	// stdout, when set, takes genesis's standard output in place of the
	// job's log, for a run whose output the verb reads rather than relays.
	stdout io.Writer

	// stderr, when set, takes genesis's standard error in place of the
	// job's log.
	stderr io.Writer

	// tidy, when set, deletes the safe targets that would make genesis
	// refuse to run, before genesis starts.
	tidy safeTidy

	// claim, when set, takes the environment for the length of the run, and
	// refuses one that something else is changing. A run that only reads
	// takes none.
	claim func(ctx context.Context, t genesisTarget) (release func(), err error)

	// check, when set, runs once the run holds the environment and before
	// genesis changes anything. A *mgmtenv.Refusal from it ends the run.
	check func(ctx context.Context, ask genesisAsk) error

	// explain, when set, is given the exit code of a genesis that finished
	// on its own. A *mgmtenv.Refusal from it fails the run and says why,
	// and nil leaves the exit code as it is. So does any other error of a
	// run that failed, except a cancel, which ends the run.
	explain func(ctx context.Context, code int, ask genesisAsk) error

	// heard, when set, is given each line that genesis writes to the job's
	// log, as the log has it, one at a time.
	heard func(line string)

	// readOnly is set for a run that starts no BOSH task, so that a cancel
	// does not warn of one.
	readOnly bool

	// interrupted, when set, ends the line that says what interrupted
	// genesis, in place of what a run says about its changes or a BOSH task.
	interrupted string
}

// genesisAsk runs genesis for the run's environment to read something, with
// args after the environment's name. It returns what genesis wrote on its
// standard output, which goes to no log, and its exit code. Its standard
// error goes to stderr when that is set, and to the job's log otherwise.
type genesisAsk func(ctx context.Context, stderr io.Writer, args ...string) (*boundedBuffer, int, error)

// hostGenesisRun returns a run of step, with args after the environment's
// name, against the host it runs on: genesis from PATH, the repositories
// under DEPLOYMENTS_DIR or ~/ocfp/deployments, and the environment that
// OCFP_GENESIS_ENV names.
func hostGenesisRun(step string, args []string, budget time.Duration) genesisRun {
	return genesisRun{
		step:        step,
		args:        args,
		budget:      budget,
		margin:      genesisStopMargin,
		lookPath:    exec.LookPath,
		deployments: hostDeploymentsDir(),
		env:         os.Getenv(envGenesisEnv),
		environ:     os.Environ(),
		interrupter: interruptGenesisGroup,
		tidy:        hostSafeTidy,
	}
}

// hostDeploymentsDir is the directory that holds the host's deployment
// repositories: DEPLOYMENTS_DIR when the host sets it, and ~/ocfp/deployments
// otherwise. It is empty when neither can be found, and the run then refuses.
func hostDeploymentsDir() string {
	dir := os.Getenv(envDeploymentsDir)
	if dir != "" {
		return dir
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	return filepath.Join(home, "ocfp", "deployments")
}

// interruptGenesisAlone readies an interrupt that reaches the genesis
// process alone, and not the processes that genesis started.
func interruptGenesisAlone() (func(p *os.Process) error, func()) {
	return func(p *os.Process) error { return p.Signal(os.Interrupt) }, func() {} //nolint:wrapcheck // the caller quotes it whole
}

// genesisChildEnv returns environ as genesis gets it: with no entry for the
// environment's name, the deployment's, the deploy's mode, the verb process's
// mark, or a debug setting that writes out credentials, and with
// fix_on_deploy set to never in place of whatever the host set.
func genesisChildEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+1)

	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")

		switch name {
		case envFixOnDeploy, envGenesisEnv, envGenesisDeployment, envGenesisDeployMode, VerbChildEnv,
			envDebug, envTrace, envHookXtrace, envTraceSecrets:
			continue
		}

		out = append(out, kv)
	}

	return append(out, envFixOnDeploy+"=never")
}

// run runs `genesis <env> <args...>` in the one repository that holds the
// environment, between step_started and step_finished records for the
// step. The second record gives a refusal as "CODE: reason", so that the
// job's failure keeps its code. Genesis's output goes through j as log lines on the stream it was
// written to. It returns genesis's exit code, or 1 with a line on stderr
// when it refused or could not run genesis at all. Its error is ErrCanceled
// when a cancel stopped it, and otherwise is set only when a record could
// not be written.
func (r genesisRun) run(ctx context.Context, j Job) (int, error) {
	err := j.Emit(progress.Event{Kind: progress.EventStepStarted, Step: r.step})
	if err != nil {
		return 0, err
	}

	code, msg, err := r.attempt(ctx, j)
	if err != nil {
		return 0, err
	}

	outcome := outcomeSucceeded
	if code != 0 {
		outcome = outcomeFailed
	}

	err = j.Emit(progress.Event{Kind: progress.EventStepFinished, Step: r.step, Outcome: outcome, Message: msg})
	if err != nil {
		return 0, err
	}

	return code, nil
}

// deploy does the work of run with no records around it.
func (r genesisRun) deploy(ctx context.Context, j Job) (int, error) {
	code, _, err := r.attempt(ctx, j)

	return code, err
}

// attempt does the work of run, between its two records. Its second result
// is the refusal that ended the run, as "CODE: reason", or "" for none.
func (r genesisRun) attempt(ctx context.Context, j Job) (int, string, error) {
	refuse := func(format string, args ...any) (int, string, error) {
		return 1, "", j.Log("stderr", fmt.Sprintf(format, args...))
	}

	switch {
	case r.env == "":
		return refuse("%s needs the environment to act on in %s, and the request named none", r.step, envGenesisEnv)
	case !genesisEnvName.MatchString(r.env):
		return refuse("%s is not the name of a Genesis environment", quote(r.env))
	}

	path, err := r.lookPath("genesis")
	if err != nil {
		return refuse("genesis is not on this host's PATH: %s", quote(err.Error()))
	}

	target, reason := r.repo()
	if reason != "" {
		return refuse("%s", reason)
	}

	if r.claim != nil {
		release, err := r.claim(ctx, target)
		if err != nil {
			return r.refused(j, err)
		}
		defer release()
	}

	err = tidySafeTargets(ctx, j, r.step, r.tidy)
	if err != nil {
		return 0, "", err
	}

	ask := r.asker(j, path, target)

	if r.check != nil {
		err = r.check(ctx, ask)
		if err != nil {
			return r.judged(j, err)
		}
	}

	// The last safe point before genesis starts. After it, a cancel has to
	// stop genesis itself.
	err = j.Checkpoint()
	if err != nil {
		return 0, "", err
	}

	code, err := r.runGenesis(ctx, j, path, target)
	if err != nil || r.explain == nil {
		return code, "", err
	}

	return r.explained(ctx, j, ask, code)
}

// explained ends a run of genesis that ended with code, as explain judges
// it. A run that failed keeps its code when the reason can't be read.
func (r genesisRun) explained(ctx context.Context, j Job, ask genesisAsk, code int) (int, string, error) {
	err := r.explain(ctx, code, ask)

	var refusal *mgmtenv.Refusal
	if code != 0 && err != nil && ctx.Err() == nil && !errors.Is(err, ErrCanceled) && !errors.As(err, &refusal) {
		// Genesis failed, and that is what the run reports. Only the reason
		// is missing.
		return code, "", j.Log("stderr", r.step+": what BOSH refused could not be read: "+quote(err.Error()))
	}

	if err != nil {
		return r.judged(j, err)
	}

	return code, "", nil
}

// asker returns what the run's check and explain read through.
func (r genesisRun) asker(j Job, path string, t genesisTarget) genesisAsk {
	r.interrupted = "while it read what the director holds"

	return func(ctx context.Context, stderr io.Writer, args ...string) (*boundedBuffer, int, error) {
		err := j.Checkpoint()
		if err != nil {
			return nil, 0, err
		}

		buf := &boundedBuffer{}
		q := r
		q.args, q.stdout, q.stderr, q.heard = args, buf, stderr, nil

		code, err := q.runGenesis(ctx, j, path, t)

		return buf, code, err
	}
}

// errNothingToRun is the answer of a check that found the work done already,
// so the run ends well and genesis does not start.
var errNothingToRun = errors.New("the work is already done")

// judged reports the error of a check or an explain. A refusal is an answer,
// and so is errNothingToRun. Any other error, such as a cancel, ends the run
// as it is.
func (r genesisRun) judged(j Job, err error) (int, string, error) {
	if errors.Is(err, errNothingToRun) {
		return 0, "", nil
	}

	var refusal *mgmtenv.Refusal
	if !errors.As(err, &refusal) {
		return 0, "", err
	}

	return r.refused(j, refusal)
}

// refused reports err, for which the run failed or did not start genesis. A
// refusal is a warning and a line on stderr that both read "CODE: reason",
// and refused returns that text too.
func (r genesisRun) refused(j Job, err error) (int, string, error) {
	var refusal *mgmtenv.Refusal
	if !errors.As(err, &refusal) {
		return 1, "", j.Log("stderr", r.step+": "+quote(err.Error()))
	}

	msg := refusal.Error()

	err = j.Emit(progress.Event{Kind: progress.EventWarning, Step: r.step, Message: msg})
	if err != nil {
		return 0, "", err
	}

	return 1, msg, j.Log("stderr", msg)
}

// repo finds the one repository under the deployments directory that holds
// the environment. When it finds none, or more than one, or cannot read the
// directory, it returns the reason, which names no value but the
// environment's and the repositories'.
func (r genesisRun) repo() (genesisTarget, string) {
	targets, err := genesisInfo{deployments: r.deployments}.targets()
	if err != nil {
		return genesisTarget{}, "read the deployments directory: " + quote(err.Error())
	}

	var repos []string

	for _, t := range targets {
		if t.name == r.env && (r.kind == "" || boshinventory.RepoIs(t.dir, r.kind)) {
			repos = append(repos, t.dir)
		}
	}

	switch len(repos) {
	case 0:
		if r.kind != "" {
			return genesisTarget{}, fmt.Sprintf("no environment %s in a repository of the type %s under the deployments directory", quote(r.env), quote(r.kind))
		}

		return genesisTarget{}, fmt.Sprintf("no environment %s under the deployments directory", quote(r.env))
	case 1:
		return genesisTarget{name: r.env, dir: repos[0]}, ""
	default:
		names := make([]string, len(repos))
		for i, dir := range repos {
			names[i] = quote(filepath.Base(dir))
		}

		return genesisTarget{}, fmt.Sprintf("the environment %s is in more than one repository, %s, so %s cannot tell which to act on", quote(r.env), strings.Join(names, " and "), r.step)
	}
}

// genesisStop is what a cancel did to a running genesis.
type genesisStop struct {
	// interrupted is set once the interrupt was sent, and interruptErr when
	// it could not be.
	interrupted  bool
	interruptErr error

	// killed is set when genesis did not exit in time and was killed.
	killed bool

	// grace is how long genesis was given after the interrupt.
	grace time.Duration
}

// runGenesis runs genesis for t, with no shell between, and relays its
// output. A cancel interrupts genesis, waits what is left of the budget less
// the margin for it to exit, and kills it if it has not, and the error then
// is ErrCanceled. An end of ctx stops genesis the same way, and the error
// then is ctx's.
func (r genesisRun) runGenesis(ctx context.Context, j Job, path string, t genesisTarget) (int, error) {
	out := &genesisOutput{j: j, step: r.step, heard: r.heard}

	var stdout io.Writer = out.stream("stdout")
	if r.stdout != nil {
		stdout = r.stdout
	}

	var stderr io.Writer = out.stream("stderr")
	if r.stderr != nil {
		stderr = r.stderr
	}

	cmd := exec.Command(path, append([]string{t.name}, r.args...)...) //nolint:gosec,noctx // the host's genesis and a name checked against genesisEnvName; a cancel stops it below
	cmd.Dir = t.dir
	cmd.Env = genesisChildEnv(r.environ)

	pipes, err := pipeOutput(cmd, stdout, stderr)
	if err != nil {
		return 1, j.Log("stderr", "start genesis: "+quote(err.Error()))
	}

	interrupt, release := r.interrupter()
	defer release()

	err = cmd.Start()

	pipes.started()

	if err != nil {
		pipes.close()

		return 1, j.Log("stderr", "start genesis: "+quote(err.Error()))
	}

	// exited ends the watch for a cancel. A genesis that has exited
	// finished on its own, however long its output then takes to log.
	exited := make(chan struct{})
	stopped := make(chan genesisStop, 1)

	go func() { stopped <- r.watch(ctx, j, cmd.Process, interrupt, exited) }()

	var stop genesisStop

	ends, waitErr := r.waitRelayed(ctx, j, cmd, pipes, exited, func() bool {
		stop = <-stopped

		return stop.interrupted
	})

	out.flush()

	if logErr := out.failed(); logErr != nil {
		return 0, logErr
	}

	err = reportOutput(j, "genesis", ends, stop.interrupted)
	if err != nil {
		return 0, err
	}

	if stop.interrupted {
		return 0, r.reportStop(ctx, j, stop)
	}

	return genesisExitCode(j, cmd, waitErr)
}

// watch waits for genesis to exit, or for a cancel or the end of ctx. On a
// cancel it interrupts genesis, and kills it when it has not exited within
// the grace that the budget leaves. It returns what it did.
func (r genesisRun) watch(ctx context.Context, j Job, p *os.Process, interrupt func(*os.Process) error, exited <-chan struct{}) genesisStop {
	select {
	case <-exited:
		return genesisStop{}
	case <-j.Done():
	case <-ctx.Done():
	}

	// A genesis that has exited by now finished on its own, and the job
	// ends as if no cancel had come.
	select {
	case <-exited:
		return genesisStop{}
	default:
	}

	stop := genesisStop{interrupted: true, grace: r.grace(j)}

	stop.interruptErr = interrupt(p)
	if stop.interruptErr != nil {
		// Genesis cannot hear an interrupt that was never sent, so
		// waiting for it to stop on its own is pointless.
		stop.grace = 0
	}

	timer := time.NewTimer(stop.grace)
	defer timer.Stop()

	select {
	case <-exited:
	case <-timer.C:
		stop.killed = true

		// A genesis that exited at this moment has been waited for, and
		// the kill then does nothing.
		_ = p.Kill()
	}

	return stop
}

// waitRelayed waits for a started command whose output pipes relays, and
// then for that output. It closes exited once the command has exited, and
// then asks stopped whether a cancel or the end of ctx stopped the command.
// It returns how each stream ended, and the error of the wait.
func (r genesisRun) waitRelayed(ctx context.Context, j Job, cmd *exec.Cmd, pipes *genesisPipes, exited chan struct{}, stopped func() bool) ([]outputEnd, error) {
	cut := make(chan struct{})
	relayed := pipes.relay(exited, cut)
	err := cmd.Wait()

	close(exited)

	drained := make(chan struct{})

	go r.cutOutput(ctx, j, stopped(), cut, drained)

	ends := <-relayed

	close(drained)

	return ends, err
}

// reportOutput logs why the output of the command name may not all be in the
// log. stopped says that a cancel or the end of ctx stopped the command.
func reportOutput(j Job, name string, ends []outputEnd, stopped bool) error {
	silent := slices.Contains(ends, outputSilent)
	bound := slices.Contains(ends, outputBound)

	var lines []string

	// A command that a cancel stopped also has this said of output that
	// stayed open and silent, which no other line would.
	if slices.Contains(ends, outputCut) || stopped && silent {
		lines = append(lines, "the "+stopCause(j)+" closed "+name+"'s output before its end, so the log may not hold all of it")
	}

	if bound {
		lines = append(lines, fmt.Sprintf("a process that %s left running kept writing to its output, which was closed after %d MiB that came after %s exited, so the log does not hold all of it", name, genesisPipeBound>>20, name))
	}

	// The line for the bound names the same process, and says more.
	if silent && !stopped && !bound {
		lines = append(lines, fmt.Sprintf("a process that %s left running held its output open, which was closed %s after %s exited", name, genesisPipeGrace, name))
	}

	for _, line := range lines {
		err := j.Log("stderr", line)
		if err != nil {
			return err
		}
	}

	return nil
}

// cutOutput closes cut when the output of a command that has exited has to
// be closed by the clock, so that the job still ends in its time. When a
// cancel or the end of ctx stopped the command, that is genesisPipeGrace after
// the exit, which genesisStopMargin allows for. When one comes only after
// the exit, it is what the cancel budget leaves, and never less than
// genesisPipeGrace. drained ends the wait.
func (r genesisRun) cutOutput(ctx context.Context, j Job, stopped bool, cut chan<- struct{}, drained <-chan struct{}) {
	wait := genesisPipeGrace

	if !stopped {
		select {
		case <-drained:
			return
		case <-j.Done():
		case <-ctx.Done():
		}

		wait = max(r.grace(j), genesisPipeGrace)
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-drained:
	case <-timer.C:
		close(cut)
	}
}

// grace is how long genesis has to stop after an interrupt: what is left of
// the cancel budget, less the margin.
func (r genesisRun) grace(j Job) time.Duration {
	left := r.budget

	if b, ok := j.(interface {
		budgetLeft(budget time.Duration) time.Duration
	}); ok {
		left = b.budgetLeft(r.budget)
	}

	return max(left-r.margin, 0)
}

// reportStop logs what a cancel or a signal did to genesis, and returns
// ErrCanceled, or ctx's error when it was the end of ctx that stopped genesis,
// or the error of a line that could not be written.
func (r genesisRun) reportStop(ctx context.Context, j Job, stop genesisStop) error {
	var lines []string

	if stop.interruptErr != nil {
		lines = append(lines, "interrupt genesis: "+quote(stop.interruptErr.Error()))
	}

	if stop.killed {
		lines = append(lines, fmt.Sprintf("genesis did not stop within %s of the interrupt, so it was killed", stop.grace))
	}

	switch {
	case r.interrupted != "":
		lines = append(lines, "the "+stopCause(j)+" interrupted genesis, "+r.interrupted)
	case r.readOnly:
		lines = append(lines, "the "+stopCause(j)+" interrupted genesis, which had changed nothing")
	default:
		lines = append(lines, fmt.Sprintf(
			"the %s interrupted genesis, and a BOSH task that it started on the director for %s may still be running; `genesis %s b tasks` shows it",
			stopCause(j), r.env, r.env))
	}

	for _, l := range lines {
		err := j.Log("stderr", l)
		if err != nil {
			return err
		}
	}

	if j.Checkpoint() == nil && ctx.Err() != nil {
		return fmt.Errorf("stop genesis: %w", ctx.Err())
	}

	return ErrCanceled
}

// genesisExitCode turns how genesis exited into the job's exit code: its own
// code, or 1 with a line on stderr when a signal ended it or its exit could
// not be read.
func genesisExitCode(j Job, cmd *exec.Cmd, waitErr error) (int, error) {
	var exitErr *exec.ExitError

	switch {
	case cmd.ProcessState == nil:
		return 1, j.Log("stderr", "wait for genesis: "+quote(fmt.Sprint(waitErr)))
	case cmd.ProcessState.ExitCode() >= 0:
		return cmd.ProcessState.ExitCode(), nil
	case errors.As(waitErr, &exitErr):
		return 1, j.Log("stderr", "genesis ended without an exit code: "+quote(exitErr.Error()))
	default:
		return 1, j.Log("stderr", "genesis ended without an exit code: "+quote(cmd.ProcessState.String()))
	}
}

// GenesisLineCut opens the message of the warning that a Genesis verb writes
// for each line of genesis's output that was longer than maxGenesisLine. The
// warning gives the line's length and stream, and nothing of its content.
const GenesisLineCut = "GENESIS_LINE_CUT"

// genesisOutput relays genesis's two output streams to a job as log lines.
// A line longer than maxGenesisLine is cut there, the rest of it is dropped,
// and a warning gives its full length once it ends. Once a record cannot be
// written, the rest of the output is read and dropped, so that genesis
// never blocks on a full pipe.
type genesisOutput struct {
	j    Job
	step string

	// heard, when set, is given each line that is logged, under mu.
	heard func(line string)

	mu      sync.Mutex
	err     error
	streams []*genesisStream
}

// genesisStream is one of genesis's output streams.
type genesisStream struct {
	out  *genesisOutput
	name string

	// line holds the part of a line written so far. cut is set while the
	// rest of a line that was cut is dropped, and length counts the bytes
	// of that line so far.
	line   []byte
	cut    bool
	length int64

	// mask withholds the values that a failed secret check quotes.
	mask secretMask
}

// stream returns the writer for the named stream.
func (o *genesisOutput) stream(name string) *genesisStream {
	s := &genesisStream{out: o, name: name}

	o.mu.Lock()
	o.streams = append(o.streams, s)
	o.mu.Unlock()

	return s
}

// flush ends the last line of each stream, which genesis ended without a
// newline. It is called once genesis's output has been read to its end.
func (o *genesisOutput) flush() {
	o.mu.Lock()
	streams := o.streams
	o.mu.Unlock()

	for _, s := range streams {
		switch {
		case s.cut:
			s.endCut()
		case len(s.line) > 0:
			s.emit()
		}
	}
}

// failed returns the first record that could not be written.
func (o *genesisOutput) failed() error {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.err
}

// write writes one record with w, unless an earlier record could not be
// written.
func (o *genesisOutput) write(w func() error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.err == nil {
		o.err = w()
	}
}

// Write splits p into lines and logs each one that it completes. It never
// fails, so that the copy from genesis's pipe never stops.
func (s *genesisStream) Write(p []byte) (int, error) {
	n := len(p)

	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')

		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}

		switch room := maxGenesisLine - len(s.line); {
		case s.cut:
			s.length += int64(len(chunk))
			s.mask.dropped(chunk)
		case len(chunk) > room:
			s.line = append(s.line, chunk[:room]...)
			s.length = int64(len(s.line) + len(chunk) - room)
			s.cut = true

			// The part that fits is logged now, so a line that never
			// ends still shows its start.
			s.line = wholeRunes(s.line)
			s.emit()
			s.mask.dropped(chunk[room:])
		default:
			s.line = append(s.line, chunk...)
		}

		if i < 0 {
			break
		}

		if s.cut {
			s.endCut()
		} else {
			s.emit()
		}

		p = p[i+1:]
	}

	return n, nil
}

// emit logs the line held so far, without the carriage return of a line
// that ended with CRLF, and without the values of a failed secret check or
// the credentials of a cf command that the line writes out.
func (s *genesisStream) emit() {
	line, kept := s.mask.line(string(bytes.TrimSuffix(s.line, []byte("\r"))))
	s.line = s.line[:0]

	if !kept {
		return
	}

	line = withholdCommandCredentials(line)

	s.out.write(func() error {
		if s.out.heard != nil {
			s.out.heard(line)
		}

		return s.out.j.Log(s.name, line)
	})
}

// endCut ends a line that was cut, with the warning that gives its length.
func (s *genesisStream) endCut() {
	msg := fmt.Sprintf("%s: genesis wrote a line of %d bytes on %s, and the log keeps at most its first %d bytes", GenesisLineCut, s.length, s.name, maxGenesisLine)
	s.cut, s.length = false, 0

	s.out.write(func() error {
		return s.out.j.Emit(progress.Event{Kind: progress.EventWarning, Step: s.out.step, Message: msg})
	})
}

// wholeRunes returns b without a UTF-8 character that its end split.
func wholeRunes(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}

			return b
		}
	}

	return b
}
