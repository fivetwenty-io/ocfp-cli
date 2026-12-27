//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// lateClock reads testNow until the file late exists, and an hour later from
// then on, which is past every cancel budget.
type lateClock struct{ late string }

func (c lateClock) Now() time.Time {
	if _, err := os.Stat(c.late); err == nil {
		return testNow.Add(time.Hour)
	}

	return testNow
}

// smokeCase is one run of the smoke test in a verb process that leads its own
// group. The cf on the process's PATH notes the verb's pid and each command
// it starts and ends, and its push and its delete-org run a shell line of the
// test's.
type smokeCase struct {
	notes string
	env   []string
}

func newSmokeCase(t *testing.T, push, deleteOrg string) smokeCase {
	t.Helper()

	dir := t.TempDir()
	c := smokeCase{notes: filepath.Join(dir, "notes")}

	must(t, os.Mkdir(c.notes, 0o700))

	writeFake(t, filepath.Join(dir, "cf"), `#!/bin/sh
cd '`+c.notes+`' || exit 9
echo "start $1" >> calls
case "$1" in
push) echo "$PPID" > verb.tmp && mv verb.tmp verb; `+push+` ;;
delete-org) echo "$$" > deleting.tmp && mv deleting.tmp deleting; `+deleteOrg+` ;;
esac
echo "end $*" >> calls
`)

	c.env = []string{
		helperVerbEnv + "=smoke",
		helperStateEnv + "=" + dir,
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
	}

	return c
}

// job runs the smoke test as job exec does. Once cf push runs, it calls act
// with the verb's pid. It returns the job's records.
func (c smokeCase) job(t *testing.T, clock progress.Clock, act func(store ownerrecord.Store, root string, verb int)) []progress.Record {
	t.Helper()

	root := spoolRoot(t)
	store := storeWith(t, liveRecord())

	rc := newRun(t, store, root, signedRequest(t, goodRequest()))
	rc.opts.Clock = clock
	rc.opts.start = reexec{env: c.env}.start

	acted := make(chan struct{})

	go func() {
		defer close(acted)

		c.wait(t, "verb")
		act(store, root, c.verb(t))
	}()

	if err := rc.run(t); err == nil {
		t.Error("the job reported success")
	}

	<-acted

	return records(t, rc.stdout.Bytes())
}

// wait waits for the note of the given name.
func (c smokeCase) wait(t *testing.T, name string) {
	t.Helper()

	waitFor(t, func() bool { return exists(c.notes, name) })
}

// verb is the pid of the verb process, which is its group's id as well.
func (c smokeCase) verb(t *testing.T) int {
	t.Helper()

	return c.pid(t, "verb")
}

// pid is the pid that the note of the given name holds.
func (c smokeCase) pid(t *testing.T, name string) int {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(c.notes, name))
	if err != nil {
		t.Error(err)

		return 0
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Errorf("the note %s holds %q, want a pid", name, b)

		return 0
	}

	return pid
}

// signal sends sig to the process pid, or to the group -pid.
func (smokeCase) signal(t *testing.T, pid int, sig syscall.Signal) {
	t.Helper()

	if pid > 1 || pid < -1 {
		if err := syscall.Kill(pid, sig); err != nil {
			t.Error(err)
		}
	}
}

// calls are the notes of the cf commands that started and ended.
func (c smokeCase) calls(t *testing.T) []string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(c.notes, "calls"))
	must(t, err)

	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// wantLastCall checks the last note of a cf command.
func (c smokeCase) wantLastCall(t *testing.T, want string) {
	t.Helper()

	if calls := c.calls(t); calls[len(calls)-1] != want {
		t.Errorf("cf calls %q, want them to end with %q", calls, want)
	}
}

// wantGroupGone waits until no process of the verb's group is left.
func (c smokeCase) wantGroupGone(t *testing.T) {
	t.Helper()

	verb := c.verb(t)

	var live []string

	waitFor(t, func() bool {
		var err error

		live, err = liveGroupMembers(verb)

		return err == nil && len(live) == 0
	})

	if len(live) > 0 {
		t.Errorf("the verb's group %d still has live members %v", verb, live)
	}
}

// cancelSmoke cancels the job, as job cancel does.
func cancelSmoke(t *testing.T, store ownerrecord.Store, root string) {
	t.Helper()

	_ = cancelRun(t, store, root).run(t)
}

// smokeOrgDeleted is the last note of a delete-org that ended, and
// smokeOrgLeft the work that a job names when it left the org.
const smokeOrgDeleted = "end delete-org ocfp-smoke-helper -f"

func smokeOrgLeft(state progress.UndoState) []progress.UndoneWork {
	return []progress.UndoneWork{{WorkRef: progress.WorkRef{Kind: "cf-org", ID: "ocfp-smoke-helper"}, State: state}}
}

// endOf returns the outcomes of the undo step, the work that the job says it
// left undone, and the job's result.
func endOf(t *testing.T, recs []progress.Record) ([]string, []progress.UndoneWork, progress.ResultBody) {
	t.Helper()

	var (
		undo   []string
		undone []progress.UndoneWork
	)

	for _, r := range recs {
		if r.Kind != progress.KindEvent {
			continue
		}

		ev := bodyOf[progress.Event](t, r)
		undone = append(undone, ev.Undone...)

		if ev.Kind == progress.EventStepFinished && ev.Step == stepUndo {
			undo = append(undo, ev.Outcome)
		}
	}

	return undo, undone, bodyOf[progress.ResultBody](t, recs[len(recs)-1])
}

// wantEnd checks how the undo ended, what the job left undone, and how a
// cancel ended the job.
func wantEnd(t *testing.T, recs []progress.Record, undo []string, undone []progress.UndoneWork, cancel progress.CancelOutcome) {
	t.Helper()

	gotUndo, gotUndone, result := endOf(t, recs)
	if !slices.Equal(gotUndo, undo) {
		t.Errorf("the undo ended as %q, want %q", gotUndo, undo)
	}

	if !slices.Equal(gotUndone, undone) {
		t.Errorf("the job left %#v undone, want %#v", gotUndone, undone)
	}

	if result.Cancel != cancel || result.ExitCode != exitVerbFailed {
		t.Errorf("result = %+v, want the exit code %d and the cancel outcome %q", result, exitVerbFailed, cancel)
	}
}

// wantSignalSaid checks that the job says a signal stopped it, and that
// nothing in it speaks of a cancel.
func wantSignalSaid(t *testing.T, recs []progress.Record) {
	t.Helper()

	said := false

	for _, r := range recs {
		if r.Kind == progress.KindHeader {
			continue
		}

		if strings.Contains(string(r.Body), "cancel") {
			t.Errorf("a job that a signal stopped speaks of a cancel: %s", r.Body)
		}

		said = said || r.Kind == progress.KindLog && strings.Contains(string(r.Body), "signal")
	}

	if !said {
		t.Error("the job does not say that a signal stopped it")
	}
}

const sleepLong = "exec sleep 30"

// A cancel interrupts the verb's whole process group, the verb included, and
// that interrupt must not cut off the undo that deletes the smoke test's org.
// Neither does a second cancel, nor one signal, while the undo runs.
func TestCancelInterruptSparesTheSmokeTestsUndo(t *testing.T) {
	t.Parallel()

	during := map[string]func(t *testing.T, c smokeCase, store ownerrecord.Store, root string, verb int){
		"nothing more": func(*testing.T, smokeCase, ownerrecord.Store, string, int) {},
		"a second cancel": func(t *testing.T, _ smokeCase, store ownerrecord.Store, root string, _ int) {
			t.Helper()
			cancelSmoke(t, store, root)
		},
		"one signal": func(t *testing.T, c smokeCase, _ ownerrecord.Store, _ string, verb int) {
			t.Helper()
			c.signal(t, verb, syscall.SIGTERM)
		},
	}

	for name, act := range during {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := newSmokeCase(t, sleepLong, "sleep 0.5")

			recs := c.job(t, fixedClock{testNow}, func(store ownerrecord.Store, root string, verb int) {
				// The cancel follows the job to its end, so it runs beside
				// what comes during the undo.
				var wg sync.WaitGroup

				wg.Go(func() { cancelSmoke(t, store, root) })
				c.wait(t, "deleting")
				act(t, c, store, root, verb)
				wg.Wait()
			})

			want := []string{
				"start create-org", "end create-org ocfp-smoke-helper",
				"start create-space", "end create-space smoke -o ocfp-smoke-helper",
				"start target", "end target -o ocfp-smoke-helper -s smoke",
				"start push",
				"start delete-org", smokeOrgDeleted,
			}
			if calls := c.calls(t); !slices.Equal(calls, want) {
				t.Errorf("cf calls %q, want %q", calls, want)
			}

			wantEnd(t, recs, []string{outcomeSucceeded}, nil, progress.CancelStopped)
		})
	}
}

// An undo that outlives the interrupt still ends with the cancel budget: the
// run kills the verb's whole group, the cf of the undo with it.
func TestCancelBudgetKillsTheSmokeTestsUndo(t *testing.T) {
	t.Parallel()

	c := newSmokeCase(t, sleepLong, sleepLong)

	recs := c.job(t, lateClock{filepath.Join(c.notes, "deleting")}, func(store ownerrecord.Store, root string, _ int) {
		cancelSmoke(t, store, root)
	})

	c.wantLastCall(t, "start delete-org")
	wantEnd(t, recs, nil, smokeOrgLeft(progress.UndoNotRun), progress.CancelKilled)
	c.wantGroupGone(t)
}

// A signal stops the smoke test as a cancel does, whether it reaches the verb
// alone or every process of its group, and the job says that it was a signal.
func TestASignalRunsTheSmokeTestsUndo(t *testing.T) {
	t.Parallel()

	for name, sign := range map[string]int{"the verb": 1, "its group": -1} {
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
			t.Run(sig.String()+" to "+name, func(t *testing.T) {
				t.Parallel()

				c := newSmokeCase(t, sleepLong, "sleep 0.2")

				recs := c.job(t, fixedClock{testNow}, func(_ ownerrecord.Store, _ string, verb int) {
					c.signal(t, sign*verb, sig)
				})

				c.wantLastCall(t, smokeOrgDeleted)
				wantEnd(t, recs, []string{outcomeSucceeded}, nil, "")
				wantSignalSaid(t, recs)
				c.wantGroupGone(t)
			})
		}
	}
}

// With no cancel, no run counts the budget, so the verb process ends its own
// group once the budget has passed after a signal.
func TestTheBudgetEndsAnUndoThatASignalBegan(t *testing.T) {
	t.Parallel()

	// This cf hears no interrupt, and neither does its child.
	c := newSmokeCase(t, sleepLong, "trap '' INT TERM; sleep 30")

	recs := c.job(t, fixedClock{testNow}, func(_ ownerrecord.Store, _ string, verb int) {
		c.signal(t, verb, syscall.SIGTERM)
	})

	c.wantLastCall(t, "start delete-org")

	if _, undone, _ := endOf(t, recs); len(undone) != 1 {
		t.Errorf("the job left %v undone, want the org", undone)
	}

	wantSignalSaid(t, recs)
	c.wantGroupGone(t)
}

// A second signal ends the verb and all it started at once, and the job still
// names what it left.
func TestASecondSignalEndsTheSmokeTestsUndo(t *testing.T) {
	t.Parallel()

	c := newSmokeCase(t, sleepLong, sleepLong)

	recs := c.job(t, fixedClock{testNow}, func(_ ownerrecord.Store, _ string, verb int) {
		c.signal(t, verb, syscall.SIGTERM)
		c.wait(t, "deleting")
		c.signal(t, verb, syscall.SIGTERM)
	})

	c.wantLastCall(t, "start delete-org")
	wantEnd(t, recs, nil, smokeOrgLeft(progress.UndoNotRun), "")
	wantSignalSaid(t, recs)
	c.wantGroupGone(t)
}

// A wrapper that dies takes both ends of the verb's pipes with it. The undo
// can write no record then, and it deletes the org all the same. One that
// hangs ends with the budget, though no wrapper is left to kill it.
func TestTheSmokeTestsUndoOutlivesTheWrapper(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ deleteOrg, last string }{
		"the org goes":   {"sleep 0.2", smokeOrgDeleted},
		"the undo hangs": {"trap '' INT TERM; sleep 30", "start delete-org"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := newSmokeCase(t, sleepLong, tc.deleteOrg)

			p, err := reexec{env: c.env}.start(verbStart{jobID: "job-0001", verb: verbs[verbNoop]})
			must(t, err)
			must(t, writeControl(p.stdin, goodStart()))
			c.wait(t, "verb")

			_ = p.stdout.Close()
			_ = p.stderr.Close()
			_ = p.stdin.Close()

			select {
			case <-p.exited:
			case <-time.After(verbWait):
				t.Error("the verb outlived its wrapper")
			}

			// The reap sweeps the group, so the check that the verb left
			// nothing running comes before it.
			waitFor(t, func() bool { return processEnded(c.pid(t, "deleting")) })

			_, _ = p.reap()

			c.wantLastCall(t, tc.last)
			c.wantGroupGone(t)
		})
	}
}

// An org that the smoke test's own cleanup could not delete is left, so the
// job names it, though nothing stopped the job.
func TestAFailedCleanupLeavesTheSmokeTestsOrg(t *testing.T) {
	t.Parallel()

	c := newSmokeCase(t, "exit 1", "exit 1")

	recs := c.job(t, fixedClock{testNow}, func(ownerrecord.Store, string, int) {})

	wantEnd(t, recs, nil, smokeOrgLeft(progress.UndoFailed), "")
}

// A verb that hears no stop is ended with the budget and with all it started,
// though no cancel has the run kill it.
func TestTheBudgetEndsAVerbThatHearsNoStop(t *testing.T) {
	t.Parallel()

	// The verb ends on its own only after helperSelfTimeout.
	const limit = helperSelfTimeout * 2 / 3

	deaf := func(t *testing.T) smokeCase {
		t.Helper()

		c := newSmokeCase(t, "", "")
		c.env = append(c.env, helperVerbEnv+"=deaf")

		return c
	}

	t.Run("after a signal", func(t *testing.T) {
		t.Parallel()

		c := deaf(t)
		began := time.Now()

		recs := c.job(t, fixedClock{testNow}, func(_ ownerrecord.Store, _ string, verb int) {
			c.signal(t, verb, syscall.SIGTERM)
		})

		if took := time.Since(began); took > limit {
			t.Errorf("the verb ended after %s, want the budget to end it", took)
		}

		wantEnd(t, recs, nil, []progress.UndoneWork{{
			WorkRef: progress.WorkRef{Kind: "helper-undo", ID: "1"}, State: progress.UndoNotRun,
		}}, "")
		wantSignalSaid(t, recs)
		c.wantGroupGone(t)
	})

	t.Run("after its wrapper", func(t *testing.T) {
		t.Parallel()

		c := deaf(t)

		p, err := reexec{env: c.env}.start(verbStart{jobID: "job-0001", verb: verbs[verbNoop]})
		must(t, err)
		must(t, writeControl(p.stdin, goodStart()))
		c.wait(t, "verb")

		_ = p.stdout.Close()
		_ = p.stderr.Close()
		_ = p.stdin.Close()

		select {
		case <-p.exited:
		case <-time.After(limit):
			t.Error("the verb outlived its wrapper by more than the budget")
		}

		_, _ = p.reap()

		c.wantGroupGone(t)
	})
}
