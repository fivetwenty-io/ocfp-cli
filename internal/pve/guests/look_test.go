package guests

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// look looks for vmid in f, whose bloc is the one of labIdentity.
func look(t *testing.T, f *fakePVE, vmid int) (Sight, bool, error) {
	t.Helper()

	got, proved, err := Look(t.Context(), dialed(t, f), labIdentity(), vmid)
	if strings.Contains(fmt.Sprint(got, err), fixtureSecret) {
		t.Errorf("the sight or its error repeats a secret: %v, %v", got, err)
	}

	return got, proved, err
}

// stoppedPVE is labPVE with the guest 3201 stopped for some seconds, which
// the cluster's list does not say yet.
func stoppedPVE() *fakePVE {
	f := labPVE()
	f.paths["/nodes/pve2/qemu/3201/status/current"] = `{"status":"stopped","vmid":3201,"qmpstatus":"stopped","uptime":0}`
	f.paths["/cluster/resources"] = strings.Replace(f.paths["/cluster/resources"], "index--1;", "index--1;bosh-cid--4e5f6a7b;", 1)

	return f
}

func TestLookReadsTheGuestAfresh(t *testing.T) {
	t.Parallel()

	got, proved, err := look(t, stoppedPVE(), 3201)
	if err != nil || !proved {
		t.Fatalf("proved %t, %v", proved, err)
	}

	if got.State != StateStopped || got.Kind != KindBosh || got.Director != "lab-ocf" || got.Token != "4e5f6a7b" || got.Busy {
		t.Errorf("the guest is %+v", got)
	}

	// What the list shows once it has caught up is what this read saw.
	f := stoppedPVE()
	f.paths["/cluster/resources"] = strings.Replace(f.paths["/cluster/resources"], `"node":"pve2","status":"running"`, `"node":"pve2","status":"stopped"`, 1)

	if listed := mustRead(t, f).Guests[2].Seen; listed == "" || listed != got.Seen {
		t.Errorf("the list's digest is %q, and the fresh one is %q", listed, got.Seen)
	}
}

func TestLookSaysWhenAGuestIsLockedOrBusy(t *testing.T) {
	t.Parallel()

	f := labPVE()
	f.paths["/nodes/pve1/qemu/3100/status/current"] = `{"status":"stopped","lock":"backup"}`

	got, proved, err := look(t, f, 3100)
	if err != nil || !proved || got.Lock != "backup" || !got.Busy {
		t.Errorf("the guest is %+v, proved %t, %v", got, proved, err)
	}
}

func TestLookProvesNoGuestOfSomebodyElse(t *testing.T) {
	t.Parallel()

	for name, vmid := range map[string]int{"another bloc's": 8001, "an unclear one": 7001, "a container": 8002, "none": 4242} {
		f := labPVE()

		got, proved, err := look(t, f, vmid)
		if err != nil || proved || got.VMID != 0 {
			t.Errorf("%s: %+v, proved %t, %v", name, got, proved, err)
		}

		for _, path := range f.reads {
			if strings.Contains(path, fmt.Sprintf("/%d/", vmid)) {
				t.Errorf("%s: the look asked for %s", name, path)
			}
		}
	}
}

// TestLookFailsOnAPartItCannotRead covers each read that a change depends
// on, since nothing may be changed on a guess.
func TestLookFailsOnAPartItCannotRead(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		path, body string
		want       Code
	}{
		"the list":              {"/cluster/resources", "", CodeReadFailed},
		"its state":             {"/nodes/pve2/qemu/3201/status/current", "", CodeReadFailed},
		"a state without one":   {"/nodes/pve2/qemu/3201/status/current", "{}", CodeAnswerUnreadable},
		"its config":            {"/nodes/pve2/qemu/3201/config", "", CodeReadFailed},
		"a config sans digest":  {"/nodes/pve2/qemu/3201/config", "{}", CodeReadFailed},
		"the tasks":             {"/cluster/tasks", "", CodeReadFailed},
		"tasks that are no set": {"/cluster/tasks", "null", CodeAnswerUnreadable},
	} {
		f := stoppedPVE()

		delete(f.paths, c.path)

		if c.body != "" {
			f.paths[c.path] = c.body
		}

		var coded *Error
		if _, proved, err := look(t, f, 3201); proved || !errors.As(err, &coded) || coded.Code != c.want {
			t.Errorf("without %s: proved %t, %v", name, proved, err)
		}
	}
}

func TestNowGivesTheStateAndTheUptime(t *testing.T) {
	t.Parallel()

	f := labPVE()
	f.paths["/nodes/pve2/qemu/3201/status/current"] = `{"status":"running","uptime":7}`

	state, uptime, err := Now(t.Context(), dialed(t, f), "pve2", 3201)
	if err != nil || state != StateRunning || uptime != 7 {
		t.Errorf("state %s after %d s, %v", state, uptime, err)
	}
}
