package jobexec

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// attachRequest is goodRequest as an attach, which names no verb and no env.
func attachRequest() Request {
	req := goodRequest()
	req.Action, req.Verb, req.Env = ActionAttach, "", nil

	return req
}

// startedJob runs a job to its end in root and then loses its spool, as a
// worker that is retired and enrolled again does: the owner record stands,
// and the spool root is new and empty.
func startedJob(t *testing.T, store ownerrecord.Store, root string) {
	t.Helper()

	must(t, newRun(t, store, root, signedRequest(t, goodRequest())).run(t))
	must(t, os.Rename(root, root+"-retired"))
	must(t, os.Mkdir(root, 0o700))
}

// A run request says nothing about whether its job already started, so one
// for a job whose spool is gone starts the job a second time. An attach
// request for the same job starts nothing: it is refused with JOB_NOT_FOUND
// and leaves no spool behind.
func TestOnlyAnAttachIsSafeForAJobWhoseSpoolIsGone(t *testing.T) {
	t.Parallel()

	t.Run("a run starts the job again", func(t *testing.T) {
		t.Parallel()

		root := spoolRoot(t)
		store := storeWith(t, liveRecord())
		startedJob(t, store, root)

		must(t, newRun(t, store, root, signedRequest(t, goodRequest())).run(t))

		if _, ok, err := (Spool{Dir: filepath.Join(root, "job-0001")}).readExit(); err != nil || !ok {
			t.Fatalf("readExit = %v, %v; want the exit of a second run", ok, err)
		}
	})

	t.Run("an attach is refused", func(t *testing.T) {
		t.Parallel()

		root := spoolRoot(t)
		store := storeWith(t, liveRecord())
		startedJob(t, store, root)

		rc := newRun(t, store, root, signedRequest(t, attachRequest()))

		r := wantRefusal(t, rc.run(t), progress.CodeJobNotFound)
		if r.Message != "job job-0001 has no spool on this host" {
			t.Fatalf("message = %q", r.Message)
		}

		wantRefusalStream(t, rc.stdout.Bytes(), progress.CodeJobNotFound, "job-0001")
		wantNoPath(t, filepath.Join(root, "job-0001"))
		wantUnlocked(t, store)
	})

	t.Run("an attach makes no root", func(t *testing.T) {
		t.Parallel()

		root := filepath.Join(t.TempDir(), "spool")
		rc := newRun(t, storeWith(t, liveRecord()), root, signedRequest(t, attachRequest()))

		wantRefusal(t, rc.run(t), progress.CodeJobNotFound)
		wantNoPath(t, root)
	})
}

// An attach to a finished job gets the replay that a repeated run request
// gets, and one to a running job follows it to its end. Neither writes a
// cancel marker or anything else into the spool.
func TestAnAttachFollowsTheJob(t *testing.T) {
	t.Parallel()

	t.Run("finished", func(t *testing.T) {
		t.Parallel()

		root := spoolRoot(t)
		store := storeWith(t, liveRecord())
		must(t, newRun(t, store, root, signedRequest(t, goodRequest())).run(t))

		repeat := newRun(t, store, root, signedRequest(t, goodRequest()))
		must(t, repeat.run(t))

		rc := newRun(t, store, root, signedRequest(t, attachRequest()))
		must(t, rc.run(t))

		if !bytes.Equal(rc.stdout.Bytes(), repeat.stdout.Bytes()) {
			t.Fatalf("the attach's reply differs from a repeated run's\nrun:\n%s\nattach:\n%s", repeat.stdout, rc.stdout)
		}
	})

	t.Run("running", func(t *testing.T) {
		t.Parallel()

		root := spoolRoot(t)
		store := storeWith(t, liveRecord())
		s, finish := liveSpool(t, root)

		rc := newRun(t, store, root, signedRequest(t, attachRequest()))
		rc.opts.held = outHeld
		rc.clock.onWait = func(n int) {
			if n != 1 {
				return
			}

			// The attach gave the owner lock back before it polls.
			wantUnlocked(t, store)
			wantNoPath(t, filepath.Join(s.Dir, cancelFile))
			finish()
		}

		must(t, rc.run(t))

		if !bytes.HasSuffix(rc.stdout.Bytes(), []byte(resultLine)) {
			t.Fatalf("the attach does not end in the job's result:\n%s", rc.stdout)
		}
	})
}

// An attach request is checked exactly as a run request is, so each fault of
// the owner check's table draws the same refusal stream for both.
func TestAnAttachRequestNeedsTheOwnersSignature(t *testing.T) {
	t.Parallel()

	for _, f := range faults() {
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()

			streams := map[string][]byte{}

			for _, action := range []string{ActionRun, ActionAttach} {
				s := baseScenario()
				if action == ActionAttach {
					s.request = attachRequest()
				}

				f.apply(s)

				root := spoolRoot(t)
				rc := newRun(t, s.store(t), root, s.signed(t))

				wantRefusal(t, rc.run(t), f.code)
				wantNoPath(t, filepath.Join(root, "job-0001"))

				streams[action] = rc.stdout.Bytes()
			}

			if !bytes.Equal(streams[ActionRun], streams[ActionAttach]) {
				t.Fatalf("the refusal streams differ\nrun:\n%s\nattach:\n%s", streams[ActionRun], streams[ActionAttach])
			}
		})
	}
}

// An attach that names a verb, an env, or interactive is refused, so what it
// does never depends on a field it ignores.
func TestAnAttachNamesNoJob(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*Request){
		"verb":        func(r *Request) { r.Verb = "noop" },
		"env":         func(r *Request) { r.Env = map[string]string{"A": "b"} },
		"interactive": func(r *Request) { r.Interactive = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			req := attachRequest()
			change(&req)

			root := spoolRoot(t)
			rc := newRun(t, storeWith(t, liveRecord()), root, signedRequest(t, req))

			wantRefusal(t, rc.run(t), progress.CodeJobRequestInvalid)
			wantNoPath(t, filepath.Join(root, "job-0001"))
		})
	}
}

// An attach outside the issue window is refused as a run is, so a captured
// request cannot be replayed later to read a job's stream.
func TestAnAttachExpires(t *testing.T) {
	t.Parallel()

	req := attachRequest()
	req.IssuedAt = testNow.Add(-issuedBefore - time.Second)

	rc := newRun(t, storeWith(t, liveRecord()), spoolRoot(t), signedRequest(t, req))
	wantRefusal(t, rc.run(t), progress.CodeJobRequestInvalid)
}
