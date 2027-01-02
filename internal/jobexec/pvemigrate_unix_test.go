//go:build unix

package jobexec

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshaccess"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestpower"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
)

// newMoveBench is a bench whose guest vmid can go from pve1 to pve2, and
// whose directors are idle.
func newMoveBench(t *testing.T, vmid int) *powerBench {
	t.Helper()

	b := newPowerBench(t, guestpower.Migrate, vmid)
	b.s.target = "pve2"
	b.s.idle = func(context.Context, string, string) (bool, error) { return true, nil }

	read := b.s.config
	b.s.config = func(bloc string) (*config.Config, error) {
		cfg, err := read(bloc)
		if cfg != nil {
			cfg.Region = "pve1"
		}

		return cfg, err
	}

	b.pve.says = map[string]string{
		"/nodes": `[{"node":"pve1","status":"online","maxcpu":8,"mem":0,"maxmem":68719476736},
			{"node":"pve2","status":"online","maxcpu":8,"mem":0,"maxmem":68719476736}]`,
		"/cluster/ha/resources":                          `[]`,
		fmt.Sprintf("/nodes/pve1/qemu/%d/migrate", vmid): `{"local_disks":[],"local_resources":[]}`,
	}

	for _, node := range []string{"pve1", "pve2"} {
		b.pve.says["/nodes/"+node+"/storage"] = `[{"storage":"fast","shared":1,"active":1,"enabled":1}]`
		b.pve.says["/nodes/"+node+"/network"] = `[{"iface":"vmbr0"}]`
	}

	return b
}

func TestPVEMigrateMovesAGuestAndReadsItOnItsNewNode(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		vmid        int
		state, last string
		online      string
		asked       []string
	}{
		"a running BOSH VM":        {3201, "running", "VM 3201 is on node pve2 and running", "online=1&", []string{"lab-ocf lab-ocf-cf"}},
		"a stopped BOSH VM":        {3201, "stopped", "VM 3201 is on node pve2 and stopped", "", []string{"lab-ocf lab-ocf-cf"}},
		"the running director":     {3100, "running", "VM 3100 is on node pve2 and running", "online=1&", []string{"lab-mgmt "}},
		"the stopped director":     {3100, "stopped", "VM 3100 is on node pve2 and stopped", "", nil},
		"the running artifacts VM": {101, "running", "VM 101 is on node pve2 and running", "online=1&", nil},
		"the stopped artifacts VM": {101, "stopped", "VM 101 is on node pve2 and stopped", "", nil},
		"the bastion it runs on":   {100, "running", "VM 100 is on node pve2 and running; set region to pve2 in the bloc's config", "online=1&", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newMoveBench(t, c.vmid)
			b.pve.guests[c.vmid].state = c.state
			b.see(t, c.vmid)

			var asked []string

			b.s.idle = func(_ context.Context, director, deployment string) (bool, error) {
				asked = append(asked, director+" "+deployment)

				return true, nil
			}

			exit, rec := b.run(t)
			if last := rec.finished("verify").Message; exit != 0 || !strings.HasPrefix(last, c.last) || strings.Contains(last, "region") != strings.Contains(c.last, "region") {
				t.Errorf("exit %d, at last %q, and the steps %q", exit, last, rec.steps())
			}

			if got, want := b.pve.sent(), fmt.Sprintf("migrate %d %starget=pve2", c.vmid, c.online); len(got) != 1 || got[0] != want {
				t.Errorf("Proxmox VE was asked for %q, want %q", got, want)
			}

			if !slices.Equal(asked, c.asked) {
				t.Errorf("the directors were asked about %q, want %q", asked, c.asked)
			}

			if _, err := os.Stat(b.recordPath(c.vmid)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the record stays: %v", err)
			}
		})
	}
}

// see makes the guest vmid as it is now the one that the requester saw.
func (b *powerBench) see(t *testing.T, vmid int) {
	t.Helper()

	id, err := b.s.identity(t.Context(), "lab")
	must(t, err)

	client, err := b.s.open(nil)
	must(t, err)

	sight, proved, err := guests.Look(t.Context(), client, id, vmid)
	if err != nil || !proved {
		t.Fatalf("the guest %d: proved %t, %v", vmid, proved, err)
	}

	b.s.seen = sight.Seen
}

// TestPVEMigrateSaysNothingOfARegionThatIsRight moves the bastion to
// the node that the bloc's config names.
func TestPVEMigrateSaysNothingOfARegionThatIsRight(t *testing.T) {
	t.Parallel()

	b := newMoveBench(t, 100)
	b.s.config = func(string) (*config.Config, error) { return &config.Config{Region: "pve2"}, nil }

	exit, rec := b.run(t)
	if last := rec.finished("verify").Message; exit != 0 || last != "VM 100 is on node pve2 and running" {
		t.Errorf("exit %d, %q", exit, last)
	}
}

// TestPVEMigrateRefusesBeforeItAsks covers each reason to leave a guest
// where it is. None of them sends a request.
func TestPVEMigrateRefusesBeforeItAsks(t *testing.T) {
	t.Parallel()

	says := func(path, body string) func(*powerBench) {
		return func(b *powerBench) { b.pve.says[path] = body }
	}
	standing := func(vm boshaccess.VMStanding, orphaned bool, err error) func(*powerBench) {
		return func(b *powerBench) {
			b.s.vm = func(context.Context, string, func(string) bool) (boshaccess.VMStanding, bool, error) {
				return vm, orphaned, err
			}
		}
	}
	idle := func(idle bool, err error) func(*powerBench) {
		return func(b *powerBench) {
			b.s.idle = func(context.Context, string, string) (bool, error) { return idle, err }
		}
	}

	for name, c := range map[string]struct {
		vmid int
		with func(*powerBench)
		code string
		says string
	}{
		"no target":                {100, func(b *powerBench) { b.s.target = "" }, codePVERequestInvalid, "node"},
		"a target that is a path":  {100, func(b *powerBench) { b.s.target = "../pve2" }, codePVERequestInvalid, "node"},
		"no name":                  {100, func(b *powerBench) { b.s.name = "" }, codePVERequestInvalid, "name"},
		"another name":             {100, func(b *powerBench) { b.s.name = "vm102" }, codePVENameMismatch, ""},
		"another bloc's guest":     {8001, nil, codePVEGuestNotOwned, ""},
		"a guest that has changed": {100, func(b *powerBench) { b.s.seen = strings.Repeat("f", 32) }, codePVEGuestChanged, ""},
		"a guest that is locked":   {100, func(b *powerBench) { b.pve.guests[100].lock = "migrate" }, codePVEGuestLocked, ""},

		"the node it is on":       {100, func(b *powerBench) { b.s.target = "pve1" }, codePVETargetRefused, "already"},
		"a node of no cluster":    {100, func(b *powerBench) { b.s.target = "pve9" }, codePVETargetRefused, "no node pve9"},
		"a node that is down":     {100, says("/nodes", `[{"node":"pve2","status":"offline"}]`), codePVETargetRefused, "isn't online"},
		"a node with no room":     {100, says("/nodes", `[{"node":"pve2","status":"online","maxcpu":8,"mem":68719476735,"maxmem":68719476736}]`), codePVETargetRefused, "no room"},
		"a node with no storage":  {100, says("/nodes/pve2/storage", `[]`), codePVETargetRefused, "storage"},
		"a disk of its own node":  {100, says("/nodes/pve1/storage", `[{"storage":"fast","shared":0,"active":1,"enabled":1}]`), codePVETargetRefused, "only its node has"},
		"a guest that HA manages": {100, says("/cluster/ha/resources", `[{"sid":"vm:100"}]`), codePVEGuestProtected, "high availability"},
		"HA that can't be read":   {100, says("/cluster/ha/resources", `7`), "PVE_ANSWER_UNREADABLE", ""},

		"a BOSH VM nobody uses":        {3201, standing(boshaccess.VMStanding{}, false, nil), codePVEVMNotCurrent, "replaced or orphaned"},
		"a BOSH VM nobody knows of":    {3201, standing(boshaccess.VMStanding{}, false, errors.New(powerSecret)), codePVEDirectorUnread, "left it where it is"},
		"a BOSH VM during a deploy":    {3201, idle(false, nil), codePVEDirectorBusy, "lab-ocf"},
		"a director nobody can ask":    {3201, idle(false, errors.New(powerSecret)), codePVEDirectorUnread, "at work"},
		"the director during a deploy": {3100, func(b *powerBench) { b.pve.guests[3100].state = "running"; idle(false, nil)(b) }, codePVEDirectorBusy, "lab-mgmt"},
		"the director with another VM": {3100, func(b *powerBench) {
			b.writeState(t, strings.Replace(pveMgmtState, "3100-", "3101-", 1))
		}, codePVEVMNotCurrent, ""},

		"the artifacts VM in a teardown": {101, func(b *powerBench) { b.host.holdLock(t, "teardown", "lab") }, codeEnvironmentBusy, ""},
		"the bastion in a teardown":      {100, func(b *powerBench) { b.host.holdLock(t, "teardown", "lab") }, codeEnvironmentBusy, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newMoveBench(t, c.vmid)
			if c.with != nil {
				c.with(b)
			}

			if b.pve.guests[3100].state == "running" {
				b.see(t, 3100)
			}

			if msg := b.wantRefused(t, "check", c.code); !strings.Contains(msg, c.says) {
				t.Errorf("the refusal is %q, which doesn't say %q", msg, c.says)
			}

			if got := b.pve.sent(); len(got) != 0 {
				t.Errorf("Proxmox VE was asked for %q", got)
			}
		})
	}
}

// TestOnlyAMoveTakesATarget holds the other verbs to a request without one.
func TestOnlyAMoveTakesATarget(t *testing.T) {
	t.Parallel()

	for action, vmid := range map[guestpower.Action]int{guestpower.Start: 3201, guestpower.Shutdown: 101, guestpower.Reboot: 101} {
		b := newPowerBench(t, action, vmid)
		b.s.target = "pve2"
		b.wantRefused(t, "check", codePVERequestInvalid)
	}
}

// TestPVEMigrateSaysWhereAGuestIsAfterABadEnd covers each end that leaves
// somebody to look for the guest.
func TestPVEMigrateSaysWhereAGuestIsAfterABadEnd(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		with             func(*powerBench)
		step, code, says string
		recorded         bool
	}{
		"the work fails":                  {func(b *powerBench) { b.pve.exit, b.pve.idle = "aborted "+powerSecret, true }, "wait", "PVE_TASK_FAILED", "now shows it on node pve1", false},
		"the work fails after the switch": {func(b *powerBench) { b.pve.exit = "aborted " + powerSecret }, "wait", "PVE_TASK_FAILED", "now shows it on node pve2", false},
		"the work goes on":                {func(b *powerBench) { b.pve.exit, b.pve.idle, b.s.wait.For = "", true, 50*time.Millisecond }, "wait", "PVE_OUTCOME_UNKNOWN", "now shows it on node pve1", true},
		"a proxy gives up":                {func(b *powerBench) { b.pve.refuse = http.StatusGatewayTimeout }, "request", "PVE_OUTCOME_UNKNOWN", "now shows it on node pve1", true},
		"it never arrives":                {func(b *powerBench) { b.pve.idle, b.s.verify.For = true, 100*time.Millisecond }, "verify", "PVE_OUTCOME_UNKNOWN", "now shows it on node pve1", false},
		"nobody can tell": {func(b *powerBench) {
			b.pve.refuse = http.StatusGatewayTimeout
			b.pve.onPost = func() { b.pve.says["/cluster/resources"] = `7` }
		}, "request", "PVE_OUTCOME_UNKNOWN", "was on node pve1 before", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newMoveBench(t, 100)
			c.with(b)

			if msg := b.wantRefused(t, c.step, c.code); !strings.Contains(msg, c.says) {
				t.Errorf("the refusal is %q, which doesn't say %q", msg, c.says)
			}

			if n := len(b.pve.sent()); n != 1 {
				t.Errorf("the request was sent %d times", n)
			}

			if _, err := os.Stat(b.recordPath(100)); (err == nil) != c.recorded {
				t.Errorf("the record: %v", err)
			}
		})
	}
}

// TestPVEMigrateFollowsOnlyAMoveToTheSameNode runs after a run that died
// while Proxmox VE still moves the guest to pve2.
func TestPVEMigrateFollowsOnlyAMoveToTheSameNode(t *testing.T) {
	t.Parallel()

	for target, follows := range map[string]bool{"pve2": true, "pve3": false} {
		b := newMoveBench(t, 100)
		b.s.target = target
		b.pve.exit, b.pve.left = "", 3
		b.pve.tasks = `[{"upid":"UPID:1","id":"100","type":"qmigrate"}]`

		must(t, os.MkdirAll(filepath.Dir(b.recordPath(100)), 0o700))
		must(t, os.WriteFile(b.recordPath(100), []byte(`{"action":"migrate","target":"pve2","upid":"`+fmt.Sprintf(pveWorkFmt, "qmigrate", 100)+`"}`), 0o600))

		if !follows {
			b.wantRefused(t, "check", codePVEGuestLocked)

			if _, err := os.Stat(b.recordPath(100)); err != nil {
				t.Errorf("the record of the move to pve2: %v", err)
			}
		} else {
			// The guest arrives when the work ends, which this run waits for.
			b.pve.left = 2
			b.pve.done = func() { b.pve.guests[100].node = "pve2" }

			if exit, rec := b.run(t); exit != 0 || !strings.Contains(rec.finished("check").Message, "earlier run") {
				t.Errorf("exit %d, %q", exit, rec.finished("check").Message)
			}
		}

		if got := b.pve.sent(); len(got) != 0 {
			t.Errorf("to %s: Proxmox VE was asked for %q", target, got)
		}
	}
}

// TestAskIdleNeedsTheDirectorItWasAskedAbout reads one director, and then
// one whose environment nobody finds.
func TestAskIdleNeedsTheDirectorItWasAskedAbout(t *testing.T) {
	t.Parallel()

	var asked []string

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"bearer","expires_in":600}`))
		default:
			asked = append(asked, r.Method+" "+r.URL.Path)
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	b := newPowerBench(t, guestpower.Start, 3201)
	o := boshaccess.Options{DeploymentsDir: b.s.deployments, Reader: exodusOf(srv)}

	if idle, err := askIdle(t.Context(), o, "lab-ocf", ""); err != nil || !idle || !slices.Equal(asked, []string{"GET /locks", "GET /tasks"}) {
		t.Errorf("%t, %v, and the director was asked %q", idle, err, asked)
	}

	if idle, err := askIdle(t.Context(), o, "lab-mgmt", ""); idle || !errors.Is(err, boshaccess.ErrDirectorUnread) {
		t.Errorf("another director: %t, %v", idle, err)
	}
}
