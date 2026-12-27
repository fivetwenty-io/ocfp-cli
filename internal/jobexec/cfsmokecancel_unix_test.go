//go:build unix

package jobexec

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

// cancelSmoke runs the smoke test as job exec does, in a verb process that
// leads its own group, and cancels it while cf push runs. The cf on its PATH
// notes the verb's pid and each command it starts and ends, and its
// delete-org runs the shell line deleteOrg first. It returns the job's
// records, the notes, and the verb's pid.
func cancelSmoke(t *testing.T, clock func(notes string) progress.Clock, deleteOrg string) ([]progress.Record, []string, int) {
	t.Helper()

	dir := t.TempDir()
	notes := filepath.Join(dir, "notes")

	must(t, os.Mkdir(notes, 0o700))

	writeFake(t, filepath.Join(dir, "cf"), `#!/bin/sh
cd '`+notes+`' || exit 9
echo "start $1" >> calls
case "$1" in
push) echo "$PPID" > verb.tmp && mv verb.tmp verb; exec sleep 30 ;;
delete-org) : > deleting; `+deleteOrg+` ;;
esac
echo "end $*" >> calls
`)

	root := spoolRoot(t)
	store := storeWith(t, liveRecord())

	rc := newRun(t, store, root, signedRequest(t, goodRequest()))
	rc.opts.Clock = clock(notes)
	rc.opts.start = reexec{env: []string{
		helperVerbEnv + "=smoke",
		helperStateEnv + "=" + dir,
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
	}}.start

	cancel := cancelRun(t, store, root)
	canceled := make(chan struct{})

	go func() {
		defer close(canceled)

		waitFor(t, func() bool { return exists(notes, "verb") })

		_ = cancel.run(t)
	}()

	if err := rc.run(t); err == nil {
		t.Error("the canceled job reported success")
	}

	<-canceled

	b, err := os.ReadFile(filepath.Join(notes, "verb")) //nolint:gosec // a file in the test's own directory
	must(t, err)

	var verb int

	_, err = fmt.Sscanf(string(b), "%d", &verb)
	must(t, err)

	calls, err := os.ReadFile(filepath.Join(notes, "calls")) //nolint:gosec // a file in the test's own directory
	must(t, err)

	return records(t, rc.stdout.Bytes()), strings.Split(strings.TrimSpace(string(calls)), "\n"), verb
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

// A cancel interrupts the verb's whole process group, the verb included, and
// that interrupt must not cut off the undo that deletes the smoke test's org.
func TestCancelInterruptSparesTheSmokeTestsUndo(t *testing.T) {
	t.Parallel()

	recs, calls, _ := cancelSmoke(t, func(string) progress.Clock { return fixedClock{testNow} }, "sleep 0.2")

	want := []string{
		"start create-org", "end create-org ocfp-smoke-helper",
		"start create-space", "end create-space smoke -o ocfp-smoke-helper",
		"start target", "end target -o ocfp-smoke-helper -s smoke",
		"start push",
		"start delete-org", "end delete-org ocfp-smoke-helper -f",
	}
	if !slices.Equal(calls, want) {
		t.Errorf("cf calls %q, want %q", calls, want)
	}

	undo, undone, result := endOf(t, recs)
	if !slices.Equal(undo, []string{outcomeSucceeded}) || len(undone) > 0 {
		t.Errorf("the undo ended as %q and left %v undone", undo, undone)
	}

	if result.Cancel != progress.CancelStopped {
		t.Errorf("result = %+v, want a cancel that stopped the job", result)
	}
}

// An undo that outlives the interrupt still ends with the cancel budget: the
// run kills the verb's whole group, the cf of the undo with it.
func TestCancelBudgetKillsTheSmokeTestsUndo(t *testing.T) {
	t.Parallel()

	recs, calls, verb := cancelSmoke(t, func(notes string) progress.Clock {
		return lateClock{filepath.Join(notes, "deleting")}
	}, "exec sleep 30")

	if last := calls[len(calls)-1]; last != "start delete-org" {
		t.Errorf("cf calls %q, want them to stop in delete-org", calls)
	}

	undo, undone, result := endOf(t, recs)
	if want := []progress.UndoneWork{{WorkRef: progress.WorkRef{Kind: "cf-org", ID: "ocfp-smoke-helper"}, State: progress.UndoNotRun}}; len(undo) > 0 || !slices.Equal(undone, want) {
		t.Errorf("the undo ended as %q and left %#v undone, want only %#v", undo, undone, want)
	}

	if result.Cancel != progress.CancelKilled {
		t.Errorf("result = %+v, want a cancel that killed the job", result)
	}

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
