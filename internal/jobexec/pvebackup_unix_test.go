//go:build unix

package jobexec

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestpower"
)

const (
	pbsConfig  = `{"type":"pbs","content":"backup","encryption-key":"` + powerSecret + `"}`
	pbsContent = "/nodes/pve1/storage/pbs/content"
)

// newBackupBench is a bench whose guest vmid can be backed up to pbs.
func newBackupBench(t *testing.T, vmid int) *powerBench {
	t.Helper()

	b := newPowerBench(t, guestpower.Backup, vmid)
	b.s.storage = "pbs"
	b.pve.exit = ""

	b.pve.says = map[string]string{
		"/storage":            `[{"storage":"pbs"}]`,
		"/storage/pbs":        pbsConfig,
		"/nodes/pve1/storage": `[{"storage":"pbs","content":"backup","shared":1,"active":1,"enabled":1,"avail":10737418240,"total":10737418240}]`,
		"/nodes/pve1/tasks":   `[]`,
		pbsContent:            `[]`,
		"/access/permissions": fmt.Sprintf(`{"/storage":{"Datastore.Audit":1,"Datastore.Allocate":1},"/vms/%d":{"VM.Backup":1}}`, vmid),
	}
	b.pve.places = []string{"pbs"}

	return b
}

// ourBackups is n backups of the artifacts VM with our note.
func ourBackups(n int) string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"volid":"%s","vmid":101,"ctime":%d,"size":9,"notes":"ocfp backup of bloc lab, request 0123456789abcde%d"}`, powerSecret, 1798700000+i, i)
	}

	return `[` + strings.Join(rows, ",") + `]`
}

// TestPVEBackupStartsABackupAndDoesntWait holds that the job ends while the
// backup goes on, and never says that it is done.
func TestPVEBackupStartsABackupAndDoesntWait(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		state, exit string
		kept        int
		warns       bool
	}{
		"of a running VM":               {state: "running"},
		"of a stopped VM":               {state: "stopped"},
		"beside two others":             {state: "running", kept: 2},
		"that has ended already":        {state: "running", exit: "OK"},
		"that has ended with a warning": {state: "running", exit: "WARNINGS: 1", warns: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newBackupBench(t, 101)
			b.pve.guests[101].state, b.pve.exit = c.state, c.exit
			b.pve.says[pbsContent] = ourBackups(c.kept)
			b.see(t, 101)

			exit, rec := b.run(t)

			const last = "Proxmox VE has started the backup of VM 101 to pbs. Look at the VM's backups to see how it ends"
			if got := rec.finished("wait").Message; exit != 0 || got != last || len(rec.steps()) != 6 || rec.finished("verify").Step != "" {
				t.Errorf("exit %d, at last %q, and the steps %q", exit, got, rec.steps())
			}

			if warned := len(rec.warnings()) > 0; warned != c.warns {
				t.Errorf("warned %t, want %t", warned, c.warns)
			}

			b.wantOneBackup(t)

			if _, err := os.Stat(b.recordPath(101)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the record stays: %v", err)
			}
		})
	}
}

// wantOneBackup checks that one backup was asked for, and nothing else.
func (b *powerBench) wantOneBackup(t *testing.T) {
	t.Helper()

	sent := b.pve.sent()
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "vzdump ") {
		t.Fatalf("Proxmox VE was asked for %q", sent)
	}

	form, err := url.ParseQuery(strings.TrimPrefix(sent[0], "vzdump "))
	must(t, err)

	note := form.Get("notes-template")
	if !regexp.MustCompile(`^ocfp backup of bloc lab, request [0-9a-f]{16}$`).MatchString(note) {
		t.Errorf("the note is %q", note)
	}

	form.Del("notes-template")

	if got := form.Encode(); got != "compress=zstd&lockwait=1&mode=snapshot&remove=0&storage=pbs&vmid=101" {
		t.Errorf("the request is %s", got)
	}
}

// TestPVEBackupRefusesBeforeItAsks covers each reason to make no backup.
// None of them sends a request.
func TestPVEBackupRefusesBeforeItAsks(t *testing.T) {
	t.Parallel()

	says := func(path, body string) func(*powerBench) {
		return func(b *powerBench) { b.pve.says[path] = body }
	}
	row := func(more string) func(*powerBench) {
		return says("/nodes/pve1/storage", `[{"storage":"pbs","content":"backup","shared":1,`+more+`}]`)
	}
	disks := func(config string) func(*powerBench) {
		return says("/nodes/pve1/qemu/101/config", config)
	}

	const room = `"active":1,"enabled":1,"avail":10737418240,"total":10737418240`

	for name, c := range map[string]struct {
		vmid   int
		change func(*powerBench)
		code   string
		says   string
	}{
		"no storage":         {101, func(b *powerBench) { b.s.storage = "" }, "PVE_REQUEST_INVALID", "storage"},
		"an odd storage":     {101, func(b *powerBench) { b.s.storage = "a/b" }, "PVE_REQUEST_INVALID", "storage"},
		"a name":             {101, func(b *powerBench) { b.s.name = "vm101" }, "PVE_REQUEST_INVALID", "name"},
		"a target":           {101, func(b *powerBench) { b.s.target = "pve2" }, "PVE_REQUEST_INVALID", "move"},
		"a BOSH VM":          {3201, nil, "PVE_GUEST_PROTECTED", "BOSH"},
		"the director":       {3100, nil, "PVE_GUEST_PROTECTED", "management director"},
		"the bastion":        {100, nil, "PVE_GUEST_PROTECTED", "bastion"},
		"somebody else's VM": {8001, nil, "PVE_GUEST_NOT_OWNED", ""},
		"another VM by now":  {101, func(b *powerBench) { b.pve.guests[101].digest = "z" }, "PVE_GUEST_CHANGED", ""},
		"a locked VM":        {101, func(b *powerBench) { b.pve.guests[101].lock = "backup" }, "PVE_GUEST_LOCKED", "backup"},
		"a VM at work": {101, func(b *powerBench) {
			b.pve.tasks = `[{"upid":"x","node":"pve1","type":"vzdump","id":"101","starttime":1}]`
		}, "PVE_GUEST_LOCKED", "at work"},
		"a backup that began":  {101, says("/nodes/pve1/tasks", `[{"upid":"x","node":"pve1","type":"vzdump","id":"101","starttime":1}]`), "PVE_GUEST_LOCKED", "backup"},
		"a disk left out":      {101, disks(`{"digest":"b","scsi0":"fast:a,size=1G","scsi1":"fast:b,size=1G,backup=0"}`), "PVE_BACKUP_INCOMPLETE", "scsi1"},
		"three that we made":   {101, says(pbsContent, ourBackups(3)), "PVE_BACKUP_LIMIT", "2026-12-31T06:53:22Z on pbs, 2026-12-31T06:53:21Z on pbs, 2026-12-31T06:53:20Z on pbs"},
		"more than three":      {101, says(pbsContent, ourBackups(4)), "PVE_BACKUP_LIMIT", "pbs"},
		"an unknown count":     {101, says(pbsContent, `null`), "PVE_BACKUP_LIMIT", "couldn't be counted"},
		"a hidden count":       {101, says("/access/permissions", `{}`), "PVE_BACKUP_LIMIT", "couldn't be counted"},
		"a storage it lacks":   {101, func(b *powerBench) { b.s.storage = "fast" }, "PVE_STORAGE_REFUSED", "no storage fast that takes backups"},
		"unread storages":      {101, says("/nodes/pve1/storage", `null`), "PVE_STORAGE_REFUSED", "couldn't be read"},
		"an inactive storage":  {101, row(`"active":0,"enabled":1,"avail":10737418240,"total":10737418240`), "PVE_STORAGE_REFUSED", "doesn't work"},
		"a full storage":       {101, row(`"active":1,"enabled":1,"avail":1073741824,"total":10737418240`), "PVE_STORAGE_REFUSED", "room"},
		"an unencrypted one":   {101, says("/storage/pbs", `{"type":"pbs","content":"backup"}`), "PVE_STORAGE_REFUSED", "aren't encrypted"},
		"an untold encryption": {101, says("/storage/pbs", `{"content":"backup"}`), "PVE_STORAGE_REFUSED", "nobody knows whether"},
		"an unknown disk size": {101, disks(`{"digest":"b","scsi0":"fast:a"}`), "PVE_STORAGE_REFUSED", "room"},
		"an unverified server": {101, func(b *powerBench) { b.s.open = guestpower.Open }, "PVE_CERTIFICATE_UNVERIFIED", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newBackupBench(t, c.vmid)
			row(room)(b)

			if c.change != nil {
				c.change(b)
			}

			msg := b.wantRefused(t, "check", c.code)
			if !strings.Contains(msg, c.says) {
				t.Errorf("the refusal is %q, want %q in it", msg, c.says)
			}

			if sent := b.pve.sent(); len(sent) != 0 {
				t.Errorf("Proxmox VE was asked for %q", sent)
			}
		})
	}
}

// TestPVEPowerTakesAStorageOnlyForABackup holds the other verbs to refuse a
// request that means something else.
func TestPVEPowerTakesAStorageOnlyForABackup(t *testing.T) {
	t.Parallel()

	for _, action := range []guestpower.Action{guestpower.Start, guestpower.Shutdown, guestpower.Reboot, guestpower.Migrate} {
		b := newPowerBench(t, action, 101)
		b.s.storage = "pbs"

		if action == guestpower.Migrate {
			b.s.target = "pve2"
		}

		if msg := b.wantRefused(t, "check", "PVE_REQUEST_INVALID"); !strings.Contains(msg, "storage") {
			t.Errorf("%s: the refusal is %q", action, msg)
		}
	}
}

func TestPVEBackupTellsAFailureFromAnUnknownEnd(t *testing.T) {
	t.Parallel()

	b := newBackupBench(t, 101)
	b.pve.exit = "job errors " + powerSecret

	if msg := b.wantRefused(t, "wait", "PVE_TASK_FAILED"); !strings.Contains(msg, "could not back up VM 101") {
		t.Errorf("the failure is %q", msg)
	}

	b = newBackupBench(t, 101)
	b.pve.refuse = http.StatusForbidden

	if msg := b.wantRefused(t, "request", "PVE_PRIVILEGE_MISSING"); !strings.Contains(msg, "VM.Backup") {
		t.Errorf("the refusal is %q", msg)
	}

	// An answer that doesn't say whether the request arrived.
	b = newBackupBench(t, 101)
	b.pve.refuse = http.StatusGatewayTimeout

	if msg := b.wantRefused(t, "request", "PVE_OUTCOME_UNKNOWN"); !strings.Contains(msg, "The backup of VM 101 may have started") {
		t.Errorf("the unknown request is %q", msg)
	}

	// A task whose state never can be read.
	b = newBackupBench(t, 101)
	b.s.wait = guestpower.Pace{Every: time.Millisecond, For: 50 * time.Millisecond}
	b.pve.says["/nodes/pve1/tasks/"+fmt.Sprintf(pveWorkFmt, "vzdump", 101)+"/status"] = `{"status":"odd"}`

	if msg := b.wantRefused(t, "wait", "PVE_OUTCOME_UNKNOWN"); !strings.Contains(msg, "The backup of VM 101 may have started") {
		t.Errorf("the unknown end is %q", msg)
	}

	b.wantOneBackup(t)
}

// TestPVEBackupFollowsTheWorkOfARunThatDied sends nothing when the backup of
// an earlier run goes on to the same storage.
func TestPVEBackupFollowsTheWorkOfARunThatDied(t *testing.T) {
	t.Parallel()

	for storage, code := range map[string]string{"pbs": "", "nfs": "PVE_GUEST_LOCKED"} {
		b := newBackupBench(t, 101)
		b.pve.guests[101].lock = "backup"
		must(t, os.MkdirAll(pvePowerPath(b.host.locks.stateHome, "lab"), 0o700))
		must(t, os.WriteFile(b.recordPath(101), []byte(`{"action":"backup","storage":"`+storage+`","upid":"`+fmt.Sprintf(pveWorkFmt, "vzdump", 101)+`"}`), 0o600))

		if code != "" {
			b.wantRefused(t, "check", code)
		} else if exit, rec := b.run(t); exit != 0 {
			t.Errorf("exit %d, and the steps %q", exit, rec.steps())
		}

		if sent := b.pve.sent(); len(sent) != 0 {
			t.Errorf("with an earlier backup to %s, Proxmox VE was asked for %q", storage, sent)
		}
	}
}

// TestPVEPowerLeavesAGuestAloneWhileItIsBackedUp holds every other change of
// the artifacts VM to refuse, because the job that started the backup has
// given its locks back by then.
func TestPVEPowerLeavesAGuestAloneWhileItIsBackedUp(t *testing.T) {
	t.Parallel()

	for _, action := range []guestpower.Action{guestpower.Start, guestpower.Shutdown, guestpower.Reboot, guestpower.Migrate} {
		for sign, change := range map[string]func(*powerPVE){
			"its lock": func(f *powerPVE) { f.guests[101].lock = "backup" },
			"its task": func(f *powerPVE) {
				f.tasks = `[{"upid":"x","node":"pve1","type":"vzdump","id":"101","starttime":1}]`
			},
		} {
			t.Run(string(action)+" by "+sign, func(t *testing.T) {
				t.Parallel()

				b := newPowerBench(t, action, 101)
				if action == guestpower.Migrate {
					b = newMoveBench(t, 101)
				}

				if action == guestpower.Start {
					b.pve.guests[101].state = "stopped"
				}

				change(b.pve)
				b.see(t, 101)
				b.wantRefused(t, "check", "PVE_GUEST_LOCKED")

				if sent := b.pve.sent(); len(sent) != 0 {
					t.Errorf("Proxmox VE was asked for %q", sent)
				}
			})
		}
	}
}
