package jobexec

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// ErrCanceled is what Checkpoint returns once the job has been asked to stop.
// A verb returns it unchanged, and the runtime then runs the undo hooks.
var ErrCanceled = errors.New("job canceled")

// errSignaled is what Checkpoint returns once a signal has asked the job to
// stop. It matches ErrCanceled, since the job stops the same way, and its text
// names no cancel, since nobody canceled the job.
var errSignaled error = signaledError{}

type signaledError struct{}

func (signaledError) Error() string { return "job stopped by a signal" }

func (signaledError) Is(target error) bool { return target == ErrCanceled }

// stepUndo is the step that the start and end of each undo hook appear under.
const stepUndo = "undo"

// undoMargin is how much of the remaining cancel budget the runtime keeps back
// from the undo hooks, so that the verb can report and exit before the budget
// passes.
const undoMargin = 250 * time.Millisecond

// Job is what a verb gets from the runtime.
type Job interface {
	// Checkpoint marks a safe point. It returns an error that matches
	// ErrCanceled once a cancel has arrived, or a signal that stops the job
	// as a cancel does, and nil otherwise. A verb returns that error
	// unchanged.
	Checkpoint() error

	// Done is closed when a cancel or such a signal arrives, for a verb that
	// waits on a channel and wants to reach its next safe point sooner.
	Done() <-chan struct{}

	// OnCancel registers undo for work, which the verb has started outside
	// the job. The runtime calls undo at most once, in reverse order of
	// registration, and only when the verb returns ErrCanceled or fails
	// with any error once a cancel has come. The returned settle removes the
	// hook once the verb has cleaned up the work on its own, with nil, or
	// could not, with the error, and the work then counts as left undone.
	OnCancel(work progress.WorkRef, undo func(ctx context.Context) error) (settle func(err error))

	// Cleanup runs clean. While it runs, Emit and Log drop a record that
	// cannot be written and return nil, so that a lost wrapper does not stop
	// the cleanup. Undo hooks run this way.
	Cleanup(clean func())

	// Emit writes an event record. A write that fails once a cancel has
	// come returns an error that matches ErrCanceled as well as the
	// write's own error, since the wrapper may have gone.
	Emit(ev progress.Event) error

	// Log writes a log record on the named stream. It fails as Emit does.
	Log(stream, line string) error
}

// undoHook is one registered undo.
type undoHook struct {
	id   int
	work progress.WorkRef
	undo func(ctx context.Context) error
}

// recordEncoder writes the records a verb makes.
type recordEncoder interface {
	Encode(kind progress.Kind, body any) error
}

// undoReporter is a recordEncoder that also tells the wrapper which undo hooks
// are registered, and which are done, and that the verb has stopped.
type undoReporter interface {
	undoState(work progress.WorkRef, state string) error
	stopped() error
}

// jobRuntime is the Job a verb runs against. It holds the cancel signal and
// the undo hooks, and it writes the verb's records with enc.
type jobRuntime struct {
	enc recordEncoder

	done       chan struct{}
	cancelOnce sync.Once

	mu      sync.Mutex
	hooks   []undoHook
	nextID  int
	undoRan bool

	// cleaning counts the cleanups that are running, and lost is the error
	// of the first record that one of them could not write.
	cleaning int
	lost     error

	// signaled says that a signal asked the job to stop, and no cancel had.
	signaled bool

	// cancelAt is when the cancel arrived, and remaining how much of the
	// cancel budget was left then.
	cancelAt  time.Time
	remaining time.Duration

	// input is the input line of a verb that takes one, and nil for any
	// other verb.
	input []byte
}

// Input is the input line the job's request carried for a verb that takes
// one, and nil for any other verb. A verb never writes it to a record.
func (r *jobRuntime) Input() []byte { return r.input }

// inputJob is a Job that carries its verb's input line.
type inputJob interface {
	Input() []byte
}

// jobInput is the input line of j, and nil when j carries none.
func jobInput(j Job) []byte {
	if ij, ok := j.(inputJob); ok {
		return ij.Input()
	}

	return nil
}

// newJobRuntime returns a jobRuntime that writes records with enc.
func newJobRuntime(enc recordEncoder) *jobRuntime {
	return &jobRuntime{enc: enc, done: make(chan struct{})}
}

// cancel tells the verb to stop at its next safe point, with nothing of the
// cancel budget left. It is safe to call more than once and from any
// goroutine.
func (r *jobRuntime) cancel() {
	r.cancelWithin(0)
}

// cancelWithin tells the verb to stop at its next safe point, with remaining
// left of the cancel budget from now. Only the first call of cancelWithin or
// signalWithin counts, and both are safe to call from any goroutine.
func (r *jobRuntime) cancelWithin(remaining time.Duration) {
	r.stopWithin(remaining, false)
}

// signalWithin is cancelWithin for a signal, which stops the job the same way.
func (r *jobRuntime) signalWithin(remaining time.Duration) {
	r.stopWithin(remaining, true)
}

func (r *jobRuntime) stopWithin(remaining time.Duration, signaled bool) {
	r.cancelOnce.Do(func() {
		r.mu.Lock()
		r.cancelAt = time.Now()
		r.remaining = remaining
		r.signaled = signaled
		r.mu.Unlock()

		close(r.done)
	})
}

// budgetLeft is how much of the cancel budget is left now. A verb that stops
// although no cancel arrived has the whole of budget.
func (r *jobRuntime) budgetLeft(budget time.Duration) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cancelAt.IsZero() {
		return budget
	}

	return max(r.remaining-time.Since(r.cancelAt), 0)
}

// Checkpoint implements Job.
func (r *jobRuntime) Checkpoint() error {
	select {
	case <-r.done:
	default:
		return nil
	}

	if r.stoppedBySignal() {
		return errSignaled
	}

	return ErrCanceled
}

// stoppedBySignal says that the job stops for a signal and not for a cancel.
func (r *jobRuntime) stoppedBySignal() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.signaled
}

// stopCause names what stops j, for a line in its log.
func stopCause(j Job) string {
	if s, ok := j.(interface{ stoppedBySignal() bool }); ok && s.stoppedBySignal() {
		return "signal"
	}

	return "cancel"
}

// Done implements Job.
func (r *jobRuntime) Done() <-chan struct{} {
	return r.done
}

// OnCancel implements Job.
func (r *jobRuntime) OnCancel(work progress.WorkRef, undo func(ctx context.Context) error) (settle func(err error)) {
	r.mu.Lock()
	r.nextID++
	id := r.nextID
	r.hooks = append(r.hooks, undoHook{id: id, work: work, undo: undo})
	r.mu.Unlock()

	r.report(work, undoRegistered)

	return func(err error) {
		r.mu.Lock()

		found := false

		for i, h := range r.hooks {
			if h.id == id {
				r.hooks = append(r.hooks[:i:i], r.hooks[i+1:]...)
				found = true

				break
			}
		}

		r.mu.Unlock()

		if !found {
			return
		}

		if err != nil {
			r.report(work, undoFailed)
		} else {
			r.report(work, undoDone)
		}
	}
}

// Cleanup implements Job.
func (r *jobRuntime) Cleanup(clean func()) {
	add := func(n int) {
		r.mu.Lock()
		r.cleaning += n
		r.mu.Unlock()
	}

	add(1)
	defer add(-1)

	clean()
}

// drop reports whether a cleanup is running, in which case the record that
// err kept from being written is dropped, and keeps the first such error.
func (r *jobRuntime) drop(err error) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cleaning == 0 {
		return false
	}

	if r.lost == nil {
		r.lost = err
	}

	return true
}

// lostRecord is the error of the first record that a cleanup dropped.
func (r *jobRuntime) lostRecord() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.lost
}

// report tells the wrapper of a hook's state when enc can. A report that
// cannot be written means the wrapper has gone, and the verb learns that from
// its next record.
func (r *jobRuntime) report(work progress.WorkRef, state string) {
	if rep, ok := r.enc.(undoReporter); ok {
		_ = rep.undoState(work, state)
	}
}

// stopped writes the mark that the verb stopped after a cancel, when enc can.
func (r *jobRuntime) stopped() error {
	if rep, ok := r.enc.(undoReporter); ok {
		return rep.stopped()
	}

	return nil
}

// Emit implements Job.
func (r *jobRuntime) Emit(ev progress.Event) error {
	return r.write(progress.KindEvent, ev)
}

// Log implements Job.
func (r *jobRuntime) Log(stream, line string) error {
	return r.write(progress.KindLog, progress.LogBody{Stream: stream, Line: line})
}

// write writes one record. A write that fails during a cleanup drops the
// record. Any other that fails once a cancel has come also matches
// ErrCanceled.
func (r *jobRuntime) write(kind progress.Kind, body any) error {
	err := r.enc.Encode(kind, body)
	if err == nil || r.drop(err) {
		return nil
	}

	stop := r.Checkpoint()
	if stop != nil {
		return fmt.Errorf("%w: %w", stop, err)
	}

	return err //nolint:wrapcheck // the encoder's errors name what failed
}

// pendingHooks returns the work of the hooks that are registered and have not
// run, oldest first.
func (r *jobRuntime) pendingHooks() []progress.WorkRef {
	r.mu.Lock()
	defer r.mu.Unlock()

	work := make([]progress.WorkRef, len(r.hooks))
	for i, h := range r.hooks {
		work[i] = h.work
	}

	return work
}

// runUndo runs the registered hooks, newest first, once. Each hook gets a
// context that ends remaining less undoMargin from now, and its start and end
// appear as step_started and step_finished events for the step undo, with the
// hook's work as the message. A hook that fails finishes with the outcome
// failed, is reported to the wrapper as failed rather than done, and the
// others still run. A record that cannot be written stops no hook. A second
// call runs nothing. The error joins every failed hook's error and that of the
// first record that could not be written.
func (r *jobRuntime) runUndo(ctx context.Context, remaining time.Duration) error {
	r.mu.Lock()

	if r.undoRan {
		r.mu.Unlock()

		return nil
	}

	r.undoRan = true
	hooks := r.hooks
	r.hooks = nil

	r.mu.Unlock()

	ctx, stop := context.WithTimeout(ctx, max(remaining-undoMargin, 0))
	defer stop()

	var errs []error

	r.Cleanup(func() {
		for i := len(hooks) - 1; i >= 0; i-- {
			err := r.undo(ctx, hooks[i])
			if err != nil {
				errs = append(errs, err)
			}
		}
	})

	return errors.Join(append(errs, r.lostRecord())...)
}

// undo runs one hook during the cleanup that runUndo is, which drops a record
// that cannot be written.
func (r *jobRuntime) undo(ctx context.Context, h undoHook) error {
	_ = r.Emit(progress.Event{Kind: progress.EventStepStarted, Step: stepUndo, Message: h.work.String()})

	outcome, state := outcomeSucceeded, undoDone

	err := h.undo(ctx)
	if err != nil {
		outcome, state = outcomeFailed, undoFailed
		err = fmt.Errorf("undo %s: %w", quote(h.work.String()), err)
	}

	_ = r.Emit(progress.Event{Kind: progress.EventStepFinished, Step: stepUndo, Message: h.work.String(), Outcome: outcome})

	r.report(h.work, state)

	return err
}
