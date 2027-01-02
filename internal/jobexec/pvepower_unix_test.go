//go:build unix

package jobexec

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshaccess"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestpower"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// The marks of the guests on the fake Proxmox VE, and a secret that is in
// every answer that the verbs must not repeat.
const (
	pveOcfUUID   = "22222222-aaaa-4bbb-8ccc-000000000002"
	pveStateID   = "33333333-aaaa-4bbb-8ccc-000000000003"
	pveHostMAC   = "bc:24:11:00:00:01"
	powerSecret  = "fixture-secret-never-printed"
	pveWorkFmt   = "UPID:pve1:0000A1:0000B2:6975F0A1:%s:%d:ocfp@pve!cpi:"
	pveMgmtState = `{"director_id":"` + pveStateID + `","current_vm_cid":"3100-0a1b2c3d-4e5f6a7b"}`
)

// pveGuest is one guest of the fake Proxmox VE.
type pveGuest struct {
	tags, state, lock, digest string

	// name is vm and the VMID when it is empty, and node is pve1.
	name, node string

	uptime int64
}

// powerPVE is a fake Proxmox VE that does what it is asked for.
type powerPVE struct {
	mu     sync.Mutex
	guests map[int]*pveGuest

	// tasks is the cluster's list of work, and exit is how work ends. Work
	// goes on for as long as exit is empty.
	tasks, exit string

	// left is how many more times work that goes on is asked about before it
	// ends well. 0 is for ever. done is what that end changes.
	left int
	done func()

	// refuse is the status that a request for a change gets, when it isn't
	// 0. idle leaves the guest as it is, and onPost runs at each request for
	// a change.
	refuse int
	idle   bool
	onPost func()

	posts []string

	// says holds the answers to reads that no guest decides, by path.
	says map[string]string

	// places are the storages for backups that every node shares.
	places []string
}

func labPower() *powerPVE {
	return &powerPVE{
		tasks: `[]`, exit: "OK",
		guests: map[int]*pveGuest{
			100:  {tags: "bloc--lab;managed-by--ocfp;role--bastion", state: "running", digest: "a", uptime: 900},
			101:  {tags: "bloc--lab;managed-by--ocfp;ocfp_role--artifacts", state: "running", digest: "b", uptime: 900},
			3100: {tags: "bosh-owner--" + pveStateID + ";deployment--lab-mgmt-bosh;bosh-cid--4e5f6a7b", state: "stopped", digest: "c"},
			3201: {tags: "bosh-owner--" + pveOcfUUID + ";deployment--lab-ocf-cf;bosh-cid--11112222;instance-group--router;index--1", state: "stopped", digest: "d"},
			8001: {tags: "bosh-owner--99999999-aaaa-4bbb-8ccc-000000000009;deployment--prod-db", state: "stopped", digest: "e"},
		},
	}
}

func (f *powerPVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")

	if r.Method == http.MethodPost && f.onPost != nil {
		f.onPost()
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	_ = r.ParseForm()

	// A guest's path is /nodes/<node>/qemu/<vmid>/ and what is asked of it.
	var (
		out  any
		vmid int
	)

	if parts := strings.Split(path, "/"); len(parts) > 5 && parts[3] == "qemu" {
		vmid, _ = strconv.Atoi(parts[4])
		if g := f.guests[vmid]; g != nil && parts[2] != cmp.Or(g.node, "pve1") {
			vmid = 0
		}
	}

	g, action := f.guests[vmid], filepath.Base(path)

	switch {
	case r.Method == http.MethodGet && f.says[path] != "":
		out = json.RawMessage(f.says[path])
	case path == "/cluster/resources" && r.Form.Get("type") == "storage":
		rows := []map[string]any{}
		for _, name := range f.places {
			rows = append(rows, map[string]any{"type": "storage", "storage": name, "node": "pve1", "shared": 1, "content": "backup"})
		}

		out = rows
	case path == "/cluster/resources":
		var rows []map[string]any
		for id, g := range f.guests {
			rows = append(rows, map[string]any{"type": "qemu", "vmid": id, "name": cmp.Or(g.name, fmt.Sprint("vm", id)), "node": cmp.Or(g.node, "pve1"), "status": g.state, "tags": g.tags, "maxcpu": 2, "maxmem": 1 << 30})
		}

		out = rows
	case path == "/cluster/tasks":
		out = json.RawMessage(f.tasks)
	case strings.HasPrefix(path, "/nodes/pve1/tasks/UPID:"):
		out = map[string]any{"status": "stopped", "exitstatus": f.exit}
		if f.exit == "" {
			out = map[string]any{"status": "running"}

			f.left--
			if f.left == 0 {
				f.exit = "OK"

				if f.done != nil {
					f.done()
				}
			}
		}
	case path == "/nodes/pve1/vzdump" && r.Method == http.MethodPost:
		f.posts = append(f.posts, "vzdump "+r.Form.Encode())

		if f.refuse != 0 {
			w.WriteHeader(f.refuse)

			break
		}

		out = fmt.Sprintf(pveWorkFmt, "vzdump", 101)
	case g != nil && r.Method == http.MethodPost:
		sent := fmt.Sprintf("%s %d", action, vmid)
		if action == "migrate" {
			sent += " " + r.Form.Encode()
		}

		f.posts = append(f.posts, sent)

		if f.refuse != 0 {
			w.WriteHeader(f.refuse)

			break
		}

		switch {
		case f.idle:
		case action == "migrate":
			g.node = r.Form.Get("target")
		default:
			g.uptime, g.state = 0, "running"
			if action == "shutdown" {
				g.state = "stopped"
			}
		}

		out = fmt.Sprintf(pveWorkFmt, strings.Replace("qm"+action, "qmm", "qm", 1), vmid)
	case g != nil && action == "config":
		out = map[string]any{"digest": g.digest, "scsi0": "fast:disk,size=1G", "cipassword": powerSecret, "net0": map[bool]string{true: "virtio=" + pveHostMAC}[vmid == 100]}
	case g != nil:
		out = map[string]any{"status": g.state, "lock": g.lock, "uptime": g.uptime}
	default:
		w.WriteHeader(http.StatusInternalServerError)
	}

	answer := map[string]any{"data": out}
	if out == nil {
		answer["message"] = powerSecret
	}

	_ = json.NewEncoder(w).Encode(answer)
}

func (f *powerPVE) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.posts)
}

// powerBench is a bastion of the bloc lab and its fake Proxmox VE.
type powerBench struct {
	pve  *powerPVE
	host lockHost
	s    pvePower
}

func newPowerBench(t *testing.T, action guestpower.Action, vmid int) *powerBench {
	t.Helper()

	b := &powerBench{pve: labPower(), host: newLockHost(t)}
	b.writeState(t, pveMgmtState)

	// The bosh repository is one that holds directors.
	repo := filepath.Join(b.host.deployments, "bosh")
	must(t, os.WriteFile(filepath.Join(repo, ".genesis", "config"), []byte("---\ndeployment_type: bosh\n"), 0o600))

	for _, env := range []string{"lab-mgmt", "lab-ocf"} {
		must(t, os.WriteFile(filepath.Join(repo, env+".yml"), []byte("---\nkit:\n  name: bosh\ngenesis:\n  env: "+env+"\n"), 0o600))
	}

	srv := httptest.NewServer(b.pve)
	t.Cleanup(srv.Close)

	cfg := &config.Config{Provider: "pve", APIEndpoint: srv.URL, AuthToken: "ocfp@pve!cpi", TokenSecret: powerSecret}

	g, err := leftover.Dial(cfg)
	must(t, err)

	client, ok := g.(guestpower.Client)
	if !ok {
		t.Fatal("the client cannot ask for a change")
	}

	id := guests.Identity{
		Bloc:      "lab",
		Directors: []guests.Director{{Name: "lab-ocf", UUID: pveOcfUUID}},
		CreateEnv: []guests.Director{{Name: "lab-mgmt", UUID: pveStateID}},
		MACs:      []string{pveHostMAC},
	}

	b.s = pvePower{
		verb: "pve." + string(action), action: action, vmid: fmt.Sprint(vmid), seen: strings.Repeat("0", 32),
		bloc:     func() (string, error) { return "lab", nil },
		config:   func(string) (*config.Config, error) { return cfg, nil },
		open:     func(*config.Config) (guestpower.Client, error) { return client, nil },
		identity: func(context.Context, string) (guests.Identity, error) { return id, nil },
		vm: func(_ context.Context, _ string, is func(string) bool) (boshaccess.VMStanding, bool, error) {
			const cid = "3201-0a1b2c3d-11112222"

			return boshaccess.VMStanding{Deployment: "lab-ocf-cf", CID: cid, Current: is(cid)}, false, nil
		},
		deployments: b.host.deployments, locks: b.host.locks,
		wait:   guestpower.Pace{Every: time.Millisecond, For: 10 * time.Second},
		verify: guestpower.Pace{Every: time.Millisecond, For: 10 * time.Second},
		grace:  10 * time.Second, now: time.Now,
	}

	if action != guestpower.Start && action != guestpower.Backup {
		b.s.name = fmt.Sprint("vm", vmid)
	}

	if sight, proved, err := guests.Look(t.Context(), client, id, vmid); err == nil && proved {
		b.s.seen = sight.Seen
	}

	return b
}

// writeState makes body the create-env state of the management director, and
// an empty body leaves it without one.
func (b *powerBench) writeState(t *testing.T, body string) {
	t.Helper()

	path := filepath.Join(b.host.deployments, "bosh", ".genesis", "manifests", "lab-mgmt-state.json")
	must(t, os.MkdirAll(filepath.Dir(path), 0o750))

	if body == "" {
		must(t, os.Remove(path))

		return
	}

	must(t, os.WriteFile(path, []byte(body), 0o600))
}

func (b *powerBench) recordPath(vmid int) string {
	return filepath.Join(b.host.locks.stateHome, "pve-power", "lab", fmt.Sprintf("%d.json", vmid))
}

func (b *powerBench) run(t *testing.T) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := b.s.run(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}

	for _, never := range []string{powerSecret, "UPID", "ocfp@pve"} {
		if strings.Contains(buf.String(), never) {
			t.Errorf("the job's stream repeats %q: %s", never, buf)
		}
	}

	return code, mgmtRecordsOf(t, buf)
}

// wantRefused runs b and checks that step refuses with code.
func (b *powerBench) wantRefused(t *testing.T, step, code string) string {
	t.Helper()

	exit, rec := b.run(t)

	msg := rec.finished(step).Message
	if exit != 1 || !strings.HasPrefix(msg, code+": ") {
		t.Errorf("exit %d, and %s says %q, want %s", exit, step, msg, code)
	}

	return msg
}

func TestPVEPowerChangesAGuestAndReadsItAfterward(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		action guestpower.Action
		vmid   int
		last   string
	}{
		"a BOSH VM starts":              {guestpower.Start, 3201, "VM 3201 is running"},
		"the director's VM starts":      {guestpower.Start, 3100, "VM 3100 is running"},
		"the artifacts VM shuts down":   {guestpower.Shutdown, 101, "VM 101 is stopped"},
		"the artifacts VM is rebooted":  {guestpower.Reboot, 101, "VM 101 is running"},
		"and Proxmox VE warns about it": {guestpower.Reboot, 101, "VM 101 is running"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newPowerBench(t, c.action, c.vmid)
			warns := strings.Contains(name, "warns")

			if warns {
				b.pve.exit = "WARNINGS: 2 " + powerSecret
			}

			// The record is there by the time the request arrives, since the
			// run may die while it is on its way.
			b.pve.onPost = func() {
				if info, err := os.Stat(b.recordPath(c.vmid)); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("the record of the request: %v, %v", info, err)
				}
			}

			exit, rec := b.run(t)

			want := []string{
				"step_started check", "step_finished check succeeded", "step_started request", "step_finished request succeeded",
				"step_started wait", "step_finished wait succeeded", "step_started verify", "step_finished verify succeeded",
			}
			if exit != 0 || !slices.Equal(rec.steps(), want) || rec.finished("verify").Message != c.last {
				t.Errorf("exit %d, steps %q, at last %q", exit, rec.steps(), rec.finished("verify").Message)
			}

			if got, want := b.pve.sent(), fmt.Sprintf("%s %d", c.action, c.vmid); len(got) != 1 || got[0] != want {
				t.Errorf("Proxmox VE was asked for %q", got)
			}

			if (len(rec.warnings()) != 0) != warns {
				t.Errorf("the warnings are %q", rec.warnings())
			}

			if _, err := os.Stat(b.recordPath(c.vmid)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the record stays: %v", err)
			}
		})
	}
}

// TestPVEPowerRefusesBeforeItAsks covers each reason to leave a guest alone.
// None of them sends a request.
func TestPVEPowerRefusesBeforeItAsks(t *testing.T) {
	t.Parallel()

	standing := func(vm boshaccess.VMStanding, orphaned bool, err error) func(*testing.T, *powerBench) {
		return func(_ *testing.T, b *powerBench) {
			b.s.vm = func(context.Context, string, func(string) bool) (boshaccess.VMStanding, bool, error) {
				return vm, orphaned, err
			}
		}
	}
	current := boshaccess.VMStanding{Deployment: "lab-ocf-cf", Current: true}
	locked := current
	locked.Locked = true

	for name, c := range map[string]struct {
		action guestpower.Action
		vmid   int
		with   func(*testing.T, *powerBench)
		code   string
		says   string
	}{
		"a VMID that is no number":    {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) { b.s.vmid = "3201/../100" }, codePVERequestInvalid, ""},
		"a VMID too low":              {guestpower.Start, 99, nil, codePVERequestInvalid, ""},
		"nothing seen":                {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) { b.s.seen = "" }, codePVERequestInvalid, ""},
		"a shutdown nobody confirmed": {guestpower.Shutdown, 101, func(_ *testing.T, b *powerBench) { b.s.name = "" }, codePVERequestInvalid, "name"},
		"a reboot nobody confirmed":   {guestpower.Reboot, 101, func(_ *testing.T, b *powerBench) { b.s.name = "" }, codePVERequestInvalid, "name"},
		"a name of other characters":  {guestpower.Shutdown, 101, func(_ *testing.T, b *powerBench) { b.s.name = "vm101\n" }, codePVERequestInvalid, "name"},
		"a name that is too long":     {guestpower.Shutdown, 101, func(_ *testing.T, b *powerBench) { b.s.name = strings.Repeat("v", 129) }, codePVERequestInvalid, "name"},
		"a start with a name":         {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) { b.s.name = "vm3201" }, codePVERequestInvalid, "takes none"},
		"no enrollment": {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) {
			b.s.bloc = func() (string, error) { return "", errors.New(powerSecret) }
		}, "PVE_CONFIG_MISSING", ""},
		"no config": {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) {
			b.s.config = func(string) (*config.Config, error) { return nil, errors.New(powerSecret) }
		}, "PVE_CONFIG_MISSING", ""},
		"a certificate nobody verifies": {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) { b.s.open = guestpower.Open }, "PVE_CERTIFICATE_UNVERIFIED", "verify_ssl"},
		"deployments nobody can read": {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) {
			b.s.identity = func(context.Context, string) (guests.Identity, error) {
				return guests.Identity{}, errors.New(powerSecret)
			}
		}, "PVE_BLOC_UNREADABLE", ""},

		"another bloc's guest": {guestpower.Start, 8001, nil, codePVEGuestNotOwned, "no VM 8001"},
		"a guest that is gone": {guestpower.Start, 4242, nil, codePVEGuestNotOwned, "no VM 4242"},
		"a guest of an unread director": {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) {
			b.s.identity = func(context.Context, string) (guests.Identity, error) {
				return guests.Identity{Bloc: "lab", Unread: []string{"lab-ocf"}}, nil
			}
		}, codePVEOwnersUnread, "lab-ocf"},

		"a shutdown of a BOSH VM":      {guestpower.Shutdown, 3201, nil, codePVEGuestProtected, "stop the instance with BOSH"},
		"a reboot of a BOSH VM":        {guestpower.Reboot, 3201, nil, codePVEGuestProtected, "restart the instance with BOSH"},
		"a shutdown of the director":   {guestpower.Shutdown, 3100, nil, codePVEGuestProtected, "management director"},
		"a reboot of the director":     {guestpower.Reboot, 3100, nil, codePVEGuestProtected, "management director"},
		"a shutdown of the bastion":    {guestpower.Shutdown, 100, nil, codePVEGuestProtected, "bastion"},
		"a reboot of the bastion":      {guestpower.Reboot, 100, nil, codePVEGuestProtected, "bastion"},
		"a start of a running VM":      {guestpower.Start, 101, nil, codePVEGuestRunning, ""},
		"a shutdown of a stopped VM":   {guestpower.Shutdown, 101, func(_ *testing.T, b *powerBench) { b.pve.guests[101].state = "stopped" }, codePVEGuestStopped, ""},
		"a VM in a state of no name":   {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) { b.pve.guests[3201].state = "paused" }, "PVE_READ_FAILED", ""},
		"a locked VM":                  {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) { b.pve.guests[3201].lock = "backup" }, codePVEGuestLocked, "backup"},
		"a VM with work going on":      {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) { b.pve.tasks = `[{"upid":"UPID:1","id":"3201","type":"vzdump"}]` }, codePVEGuestLocked, ""},
		"a VM with another config":     {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) { b.pve.guests[3201].digest = "z" }, codePVEGuestChanged, ""},
		"a VM with the VMID of an old": {guestpower.Start, 3201, func(_ *testing.T, b *powerBench) { b.s.seen = strings.Repeat("f", 32) }, codePVEGuestChanged, ""},

		"a shutdown by another name": {guestpower.Shutdown, 101, func(_ *testing.T, b *powerBench) { b.s.name = "vm102" }, codePVENameMismatch, "VM 101"},
		"a reboot by another name":   {guestpower.Reboot, 101, func(_ *testing.T, b *powerBench) { b.s.name = "VM101" }, codePVENameMismatch, "VM 101"},
		"a VM that has a new name":   {guestpower.Shutdown, 101, func(_ *testing.T, b *powerBench) { b.pve.guests[101].name = "artifacts" }, codePVENameMismatch, "VM 101"},
		"a VM with no name to show":  {guestpower.Shutdown, 101, func(_ *testing.T, b *powerBench) { b.pve.guests[101].name = "two words" }, codePVENameMismatch, "VM 101"},

		"a director that is silent":    {guestpower.Start, 3201, standing(boshaccess.VMStanding{}, false, errors.New(powerSecret)), codePVEDirectorUnread, "left it stopped"},
		"a VM that no instance has":    {guestpower.Start, 3201, standing(boshaccess.VMStanding{}, false, nil), codePVEVMNotCurrent, "one address"},
		"a VM that is orphaned":        {guestpower.Start, 3201, standing(current, true, nil), codePVEVMNotCurrent, "one address"},
		"a deployment that is changed": {guestpower.Start, 3201, standing(locked, false, nil), codePVEDirectorBusy, "lab-ocf-cf"},

		"the director without its state":  {guestpower.Start, 3100, func(t *testing.T, b *powerBench) { b.writeState(t, "") }, codePVEStateMissing, ""},
		"the director with another VM":    {guestpower.Start, 3100, func(t *testing.T, b *powerBench) { b.writeState(t, strings.Replace(pveMgmtState, "3100-", "3101-", 1)) }, codePVEVMNotCurrent, ""},
		"the director with another token": {guestpower.Start, 3100, func(t *testing.T, b *powerBench) { b.writeState(t, strings.Replace(pveMgmtState, "4e5f", "0000", 1)) }, codePVEVMNotCurrent, ""},
		"the director, unproved, without its state": {guestpower.Start, 3100, func(t *testing.T, b *powerBench) {
			b.writeState(t, "")
			b.s.identity = func(context.Context, string) (guests.Identity, error) {
				return guests.Identity{Bloc: "lab", Unread: []string{"lab-mgmt"}}, nil
			}
		}, codePVEStateMissing, "MGMT_VM_EXISTS"},

		"a VM whose director is changed": {guestpower.Start, 3201, func(t *testing.T, b *powerBench) { b.host.holdLock(t, "environments", "bosh", "lab-ocf") }, codeEnvironmentBusy, ""},
		"a VM whose deployment is":       {guestpower.Start, 3201, func(t *testing.T, b *powerBench) { b.host.holdLock(t, "environments", "cf", "lab-ocf") }, codeEnvironmentBusy, ""},
		"the director during a change":   {guestpower.Start, 3100, func(t *testing.T, b *powerBench) { b.host.holdLock(t, "environments", "bosh", "lab-mgmt") }, codeEnvironmentBusy, ""},
		"the artifacts VM in a teardown": {guestpower.Reboot, 101, func(t *testing.T, b *powerBench) { b.host.holdLock(t, "teardown", "lab") }, codeEnvironmentBusy, "teardown"},
		"the artifacts VM twice at once": {guestpower.Reboot, 101, func(t *testing.T, b *powerBench) { b.host.holdLock(t, "pve-power", "lab") }, codeEnvironmentBusy, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newPowerBench(t, c.action, c.vmid)
			if c.with != nil {
				c.with(t, b)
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

// TestPVEPowerLooksAgainUnderTheLocks changes the guest between the two
// looks, where only the second one can see it.
func TestPVEPowerLooksAgainUnderTheLocks(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		tags, digest string
	}{
		"the config":     {labPower().guests[3201].tags, "z"},
		"the deployment": {strings.Replace(labPower().guests[3201].tags, "lab-ocf-cf", "lab-ocf-db", 1), "d"},
	} {
		b := newPowerBench(t, guestpower.Start, 3201)
		b.s.locks.procs = func() ([]mgmtProc, error) {
			b.pve.mu.Lock()
			defer b.pve.mu.Unlock()

			b.pve.guests[3201].tags, b.pve.guests[3201].digest = c.tags, c.digest

			return nil, nil
		}

		b.wantRefused(t, "check", codePVEGuestChanged)

		if got := b.pve.sent(); len(got) != 0 {
			t.Errorf("%s: Proxmox VE was asked for %q", name, got)
		}
	}
}

func TestPVEPowerTellsAFailureFromAnUnknownEnd(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		with       func(*powerBench)
		step, code string
		recorded   bool
	}{
		"the request is turned down":  {func(b *powerBench) { b.pve.refuse = 500 }, "request", "PVE_TASK_FAILED", false},
		"a privilege is missing":      {func(b *powerBench) { b.pve.refuse = 403 }, "request", "PVE_PRIVILEGE_MISSING", false},
		"a proxy gives up":            {func(b *powerBench) { b.pve.refuse = 504 }, "request", "PVE_OUTCOME_UNKNOWN", true},
		"the work fails":              {func(b *powerBench) { b.pve.exit = "timeout " + powerSecret }, "wait", "PVE_TASK_FAILED", false},
		"the work goes on":            {func(b *powerBench) { b.pve.exit, b.s.wait.For = "", 50*time.Millisecond }, "wait", "PVE_OUTCOME_UNKNOWN", true},
		"the guest stays as it was":   {func(b *powerBench) { b.pve.idle, b.s.verify.For = true, 500*time.Millisecond }, "verify", "PVE_TASK_FAILED", false},
		"the record can't be written": {func(b *powerBench) { _ = os.MkdirAll(filepath.Join(b.recordPath(101), "x"), 0o700) }, "request", codePVEPowerCheckFailed, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newPowerBench(t, guestpower.Shutdown, 101)
			c.with(b)
			b.wantRefused(t, c.step, c.code)

			want := 1
			if c.code == codePVEPowerCheckFailed {
				want = 0
			}

			if got := b.pve.sent(); len(got) != want {
				t.Errorf("Proxmox VE was asked for %q", got)
			}

			if _, err := os.Stat(b.recordPath(101)); (err == nil) != c.recorded {
				t.Errorf("the record: %v", err)
			}
		})
	}
}

// TestPVEPowerFollowsTheWorkOfARunThatDied checks that a second run never
// sends the request again while the first one's work goes on.
func TestPVEPowerFollowsTheWorkOfARunThatDied(t *testing.T) {
	t.Parallel()

	b := newPowerBench(t, guestpower.Shutdown, 101)
	b.pve.exit, b.s.wait.For = "", 50*time.Millisecond
	b.wantRefused(t, "wait", "PVE_OUTCOME_UNKNOWN")

	// The work still runs when the next run looks for it, and then ends. The
	// first run gave up on its last request, which may be answered only now.
	b.pve.mu.Lock()
	b.pve.tasks, b.pve.left = `[{"upid":"UPID:1","id":"101","type":"qmshutdown"}]`, 3
	b.pve.mu.Unlock()

	b.s.wait.For = 10 * time.Second

	exit, rec := b.run(t)
	if exit != 0 || !strings.Contains(rec.finished("check").Message, "earlier run") || len(b.pve.sent()) != 1 {
		t.Errorf("exit %d, %q, and Proxmox VE was asked for %q", exit, rec.finished("check").Message, b.pve.sent())
	}
}

func TestPVEPowerGoesByTheGuestWhenEarlierWorkHasEnded(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"it ended":               `{"action":"shutdown","upid":"` + fmt.Sprintf(pveWorkFmt, "qmshutdown", 101) + `"}`,
		"it was never confirmed": `{"action":"shutdown","upid":""}`,
		"the record is broken":   `{`,
	} {
		b := newPowerBench(t, guestpower.Shutdown, 101)
		must(t, os.MkdirAll(filepath.Dir(b.recordPath(101)), 0o700))
		must(t, os.WriteFile(b.recordPath(101), []byte(body), 0o600))

		exit, rec := b.run(t)
		if exit != 0 || len(b.pve.sent()) != 1 || len(rec.warnings()) != 1 {
			t.Errorf("%s: exit %d, warnings %q, and Proxmox VE was asked for %q", name, exit, rec.warnings(), b.pve.sent())
		}
	}
}

// TestPVEPowerKeepsARecordOnlyWhileItsWorkGoesOn asks for a reboot after a
// shutdown whose run died.
func TestPVEPowerKeepsARecordOnlyWhileItsWorkGoesOn(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		exit, tasks, state, code string
		kept                     bool
	}{
		"the shutdown goes on": {"", `[{"upid":"UPID:1","id":"101","type":"qmshutdown"}]`, "running", codePVEGuestLocked, true},
		"the shutdown ended":   {"OK", `[]`, "stopped", codePVEGuestStopped, false},
	} {
		b := newPowerBench(t, guestpower.Reboot, 101)
		b.pve.exit, b.pve.tasks, b.pve.guests[101].state = c.exit, c.tasks, c.state
		must(t, os.MkdirAll(filepath.Dir(b.recordPath(101)), 0o700))
		must(t, os.WriteFile(b.recordPath(101), []byte(`{"action":"shutdown","upid":"`+fmt.Sprintf(pveWorkFmt, "qmshutdown", 101)+`"}`), 0o600))

		b.wantRefused(t, "check", c.code)

		if got := b.pve.sent(); len(got) != 0 {
			t.Errorf("%s: Proxmox VE was asked for %q", name, got)
		}

		if _, err := os.Stat(b.recordPath(101)); (err == nil) != c.kept {
			t.Errorf("%s: the record: %v", name, err)
		}
	}
}

func TestPVEPowerStopsOnACancelOnlyBeforeTheRequest(t *testing.T) {
	t.Parallel()

	before := newPowerBench(t, guestpower.Shutdown, 101)
	j, _ := newTestJob(t)
	read := before.s.identity
	before.s.identity = func(ctx context.Context, bloc string) (guests.Identity, error) {
		j.cancel()

		return read(ctx, bloc)
	}

	if _, err := before.s.run(t.Context(), j); !errors.Is(err, ErrCanceled) || len(before.pve.sent()) != 0 {
		t.Errorf("before the request: %v, and Proxmox VE was asked for %q", err, before.pve.sent())
	}

	after := newPowerBench(t, guestpower.Shutdown, 101)
	j, buf := newTestJob(t)
	after.pve.onPost = j.cancel

	if code, err := after.s.run(t.Context(), j); code != 0 || err != nil {
		t.Errorf("after the request: exit %d, %v", code, err)
	}

	if got := mgmtRecordsOf(t, buf).finished("verify").Message; got != "VM 101 is stopped" {
		t.Errorf("after the request the run ends with %q", got)
	}

	long := newPowerBench(t, guestpower.Shutdown, 101)
	j, buf = newTestJob(t)
	long.pve.onPost, long.pve.exit, long.s.grace = j.cancel, "", 50*time.Millisecond

	if code, err := long.s.run(t.Context(), j); code != 1 || err != nil {
		t.Errorf("after the grace: exit %d, %v", code, err)
	}

	if got := mgmtRecordsOf(t, buf).finished("wait").Message; !strings.HasPrefix(got, "PVE_OUTCOME_UNKNOWN: ") {
		t.Errorf("after the grace the run ends with %q", got)
	}
}

// TestPVEPowerGivesItsLocksBack runs the verb twice, and the second run
// needs the locks of the first.
func TestPVEPowerGivesItsLocksBack(t *testing.T) {
	t.Parallel()

	b := newPowerBench(t, guestpower.Start, 3201)
	b.pve.idle, b.s.verify.For = true, 500*time.Millisecond

	for range 2 {
		b.wantRefused(t, "verify", "PVE_TASK_FAILED")
	}
}

// powerExodus answers the exodus of the director lab-ocf alone.
type powerExodus map[string]any

func (e powerExodus) Exodus(_ context.Context, _, env string) (map[string]any, error) {
	if env != "lab-ocf" {
		return nil, errors.New("there is no exodus")
	}

	return e, nil
}

// exodusOf says how the director that srv plays is reached.
func exodusOf(srv *httptest.Server) powerExodus {
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))

	return powerExodus{
		boshaccess.KeyURL: srv.URL, boshaccess.KeyCACert: ca, boshaccess.KeyUAAURL: srv.URL, boshaccess.KeyUAACACert: ca,
		boshaccess.KeyClientID: "reader", boshaccess.KeyClientSecret: powerSecret,
		boshaccess.KeyAdminID: "admin", boshaccess.KeyAdminSecret: powerSecret,
	}
}

// TestAskDirectorAlsoReadsTheOrphanedVMs covers a director that lists one VM
// as its instance's own and as an orphan, and one that doesn't give either
// list.
func TestAskDirectorAlsoReadsTheOrphanedVMs(t *testing.T) {
	t.Parallel()

	const cid = "3201-0a1b2c3d-11112222"

	for name, c := range map[string]struct {
		orphans, director string
		secret            string
		orphaned, unread  bool
	}{
		"the VM is no orphan":        {`[{"cid":"3202-0a1b2c3d-33334444"}]`, "lab-ocf", powerSecret, false, false},
		"the VM is one":              {`[{"cid":"` + cid + `"}]`, "lab-ocf", powerSecret, true, false},
		"the list is refused":        {"", "lab-ocf", powerSecret, false, true},
		"there is no admin login":    {`[]`, "lab-ocf", "", false, true},
		"another director was meant": {`[]`, "lab-mgmt", powerSecret, false, true},
	} {
		paths := map[string]string{
			"/oauth/token":                `{"access_token":"tok","token_type":"bearer","expires_in":600}`,
			"/deployments":                `[{"name":"lab-ocf-cf"}]`,
			"/deployments/lab-ocf-cf/vms": `[{"cid":"` + cid + `","job":"router","index":0,"id":"a","active":true}]`,
			"/locks":                      `[]`,
			"/orphaned_vms":               c.orphans,
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")

			if paths[r.URL.Path] == "" {
				w.WriteHeader(http.StatusForbidden)
			}

			_, _ = w.Write([]byte(paths[r.URL.Path]))
		}))
		defer srv.Close()

		b := newPowerBench(t, guestpower.Start, 3201)
		exodus := exodusOf(srv)
		exodus[boshaccess.KeyAdminSecret] = c.secret
		o := boshaccess.Options{DeploymentsDir: b.s.deployments, Reader: exodus}

		vm, orphaned, err := askDirector(t.Context(), o, c.director, func(got string) bool { return got == cid })
		if c.unread {
			if !errors.Is(err, boshaccess.ErrDirectorUnread) || vm.Current {
				t.Errorf("%s: %+v, %v", name, vm, err)
			}

			continue
		}

		if err != nil || orphaned != c.orphaned || !vm.Current || vm.CID != cid {
			t.Errorf("%s: %+v, orphaned %t, %v", name, vm, orphaned, err)
		}
	}
}
