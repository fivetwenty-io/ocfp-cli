package guests

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	artPath = "/nodes/pve1/qemu/101"
	artMAC  = "BC:24:11:00:00:65"
	// artMade is when the artifacts VM was made, and the times below follow
	// it.
	artMade = 1798700000
	artNote = "ocfp backup of bloc lab, request 0123456789abcdef"
	pbsList = "/nodes/pve1/storage/pbs/content"
)

// backupPVE is a cluster where the running artifacts VM has one good backup
// on a Proxmox Backup Server, which the bloc's token asked for.
func backupPVE() *fakePVE {
	f := labPVE()

	f.paths["/access/permissions"] = `{"/storage":{"Datastore.Audit":1,"Datastore.Allocate":1},"/vms/101":{"VM.Backup":1},"/vms":{"VM.Audit":1},"/":{"Sys.Audit":1}}`
	f.paths["/cluster/resources"] = `[
		{"type":"qemu","vmid":101,"name":"lab-artifacts","node":"pve1","status":"running","tags":"bloc--lab;managed-by--ocfp;ocfp_role--artifacts"},
		{"type":"storage","storage":"pbs","node":"pve0","shared":1,"content":"backup"},
		{"type":"storage","storage":"pbs","node":"pve2","shared":1,"content":"backup"},
		{"type":"storage","storage":"pbs","node":"pve1","shared":1,"content":"backup"},
		{"type":"storage","storage":"local","node":"pve1","shared":0,"content":"iso,backup,vztmpl"},
		{"type":"storage","storage":"local","node":"pve2","shared":0,"content":"iso,backup,vztmpl"},
		{"type":"storage","storage":"fast","node":"pve1","shared":1,"content":"images"}
	]`
	f.paths[artPath+"/config"] = `{"digest":"d1","scsi0":"fast:vm-101-disk-0,size=32G","scsi1":"fast:vm-101-disk-1,size=500G,backup=1","unused0":"fast:vm-101-disk-9","ide2":"local:iso/env.iso,media=cdrom,size=4M","net0":"virtio=` + artMAC + `","meta":"creation-qemu=9.0,ctime=1798700000","cipassword":"` + fixtureSecret + `"}`
	f.paths[artPath+"/status/current"] = `{"status":"running"}`
	f.paths["/storage"] = `[{"storage":"pbs"},{"storage":"local"},{"storage":"fast"}]`
	f.paths["/storage/pbs"] = `{"storage":"pbs","type":"pbs","content":"backup","encryption-key":"` + fixtureSecret + `"}`
	f.paths["/storage/local"] = `{"storage":"local","type":"dir","content":"iso,backup,vztmpl"}`
	f.paths["/storage/fast"] = `{"storage":"fast","type":"rbd","content":"images"}`
	f.paths["/nodes/pve1/storage"] = `[
		{"storage":"pbs","type":"pbs","content":"backup","shared":1,"active":1,"enabled":1,"avail":1099511627776,"total":2199023255552},
		{"storage":"local","type":"dir","content":"iso,backup,vztmpl","shared":0,"active":1,"enabled":1,"avail":1099511627776,"total":2199023255552},
		{"storage":"fast","type":"rbd","content":"images","shared":1,"active":1,"enabled":1,"avail":1,"total":2}
	]`
	f.paths["/cluster/tasks"] = `[]`
	f.paths["/nodes/pve1/tasks"] = `[` + backupTask(artMade+1000, artMade+2000, "OK") + `]`
	f.paths[pbsList] = `[` + backupRowOf(artMade+1000, artNote, `"size":1024,"encrypted":"aa:bb","verification":{"state":"ok","upid":"`+fixtureSecret+`"}`) + `]`
	f.paths["/nodes/pve1/storage/local/content"] = `[]`
	f.paths["/nodes/pve2/storage/local/content"] = `[]`

	return f
}

// backupTask is a backup of the guest 101 by the bloc's token.
func backupTask(start, end int64, status string) string {
	return fmt.Sprintf(`{"upid":"UPID:%d","node":"pve1","user":"ocfp@pve!cpi","type":"vzdump","id":"101","starttime":%d,"endtime":%d,"status":%q}`, start, start, end, status)
}

func backupRowOf(at int64, note, more string) string {
	return fmt.Sprintf(`{"volid":"pbs:backup/vm/101/%s","content":"backup","vmid":101,"ctime":%d,"notes":%q,%s}`, fixtureSecret, at, note, more)
}

func backedUp(t *testing.T, f *fakePVE) (Backups, error) {
	t.Helper()

	guest := Guest{VMID: 101, Node: "pve1", State: StateRunning, Kind: KindArtifacts, TasksKnown: true}

	got, err := ReadBackups(t.Context(), dialed(t, f), "lab", "ocfp@pve!cpi", guest)

	b, _ := json.Marshal(got)
	if strings.Contains(string(b)+fmt.Sprint(err), fixtureSecret) {
		t.Errorf("the answer or its error repeats a secret: %s, %v", b, err)
	}

	for _, path := range f.reads {
		if strings.HasPrefix(path, "POST") {
			t.Errorf("the read asked for a change: %s", path)
		}
	}

	return got, err
}

func mustBackups(t *testing.T, f *fakePVE) Backups {
	t.Helper()

	got, err := backedUp(t, f)
	if err != nil {
		t.Fatal(err)
	}

	return got
}

func TestReadBackupsTellsOfTheGuestsBackups(t *testing.T) {
	t.Parallel()

	f := backupPVE()
	got := mustBackups(t, f)

	one := Backup{At: stamp(artMade + 1000), Storage: "pbs", Size: ptr(int64(1024)), Ours: true, Encrypted: EncryptedYes, Verified: "ok"}
	want := Backups{
		VMID: 101, Asked: &BackupAsked{StartedAt: stamp(artMade + 1000), EndedAt: stamp(artMade + 2000), Outcome: "good"},
		Last: &one, Kept: []Backup{one}, EveryBackup: true, LeftOut: []string{},
		Storages: []BackupStorage{
			{Name: "local", Encrypted: EncryptedNo, OneNode: true, Reason: StorageNotEncrypted},
			{Name: "pbs", Encrypted: EncryptedYes},
		},
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("the backups are\n%+v, want\n%+v", got, want)
	}

	for _, q := range []string{
		pbsList + "?content=backup&vmid=101",
		"/nodes/pve1/tasks?limit=50&source=all&typefilter=vzdump&vmid=101",
		"/access/permissions?path=%2Fstorage",
		"/access/permissions?path=%2Fvms%2F101",
	} {
		if !slices.Contains(f.queries, q) {
			t.Errorf("no read was %s, they were %q", q, f.queries)
		}
	}

	// A storage that the nodes share is read once.
	if slices.Contains(f.reads, "/nodes/pve2/storage/pbs/content") || slices.Contains(f.reads, "/nodes/pve1/storage/fast/content") {
		t.Errorf("a storage was read needlessly: %q", f.reads)
	}
}

func TestBackupNoteIsOneLine(t *testing.T) {
	t.Parallel()

	if got := BackupNote("lab", "0123456789abcdef"); got != artNote {
		t.Errorf("the note is %q", got)
	}
}

// TestReadBackupsJudgesTheLastOneAskedFor holds that only a backup that
// ended well and that a storage lists is a good one.
func TestReadBackupsJudgesTheLastOneAskedFor(t *testing.T) {
	t.Parallel()

	const began = artMade + 1000

	good := backupRowOf(began, artNote, `"size":1024`)

	for name, c := range map[string]struct {
		tasks, list, want string
	}{
		"with warnings":                 {backupTask(began, began+9, "WARNINGS: 1"), good, "warnings"},
		"failed":                        {backupTask(began, began+9, "job errors "+fixtureSecret), good, "failed"},
		"still running":                 {backupTask(began, 0, ""), ``, "running"},
		"not on a storage":              {backupTask(began, began+9, "OK"), ``, "unknown"},
		"listed with no size":           {backupTask(began, began+9, "OK"), backupRowOf(began, artNote, `"size":0`), "unknown"},
		"listed with an unstated size":  {backupTask(began, began+9, "OK"), backupRowOf(began, artNote, `"format":"vma"`), "unknown"},
		"listed without our note":       {backupTask(began, began+9, "OK"), backupRowOf(began, "nightly", `"size":1024`), "unknown"},
		"listed with a longer note":     {backupTask(began, began+9, "OK"), backupRowOf(began, artNote+"0", `"size":1024`), "unknown"},
		"listed for another bloc":       {backupTask(began, began+9, "OK"), backupRowOf(began, strings.Replace(artNote, "lab", "prod", 1), `"size":1024`), "unknown"},
		"listed from before":            {backupTask(began, began+9, "OK"), backupRowOf(began-1, artNote, `"size":1024`), "unknown"},
		"with its task gone":            {``, good, "unknown"},
		"newer than the last task":      {backupTask(began-99, began-9, "OK"), good, "unknown"},
		"the newest of several":         {backupTask(began-99, began-9, "OK") + `,` + backupTask(began, began+9, "no space"), good, "failed"},
		"never asked for":               {strings.Replace(backupTask(began, began+9, "OK"), "ocfp@pve!cpi", "root@pam", 1), ``, ""},
		"asked for an earlier guest":    {backupTask(artMade-500, artMade-400, "OK"), backupRowOf(artMade-500, artNote, `"size":1024`), ""},
		"another thing that was done":   {strings.Replace(backupTask(began, began+9, "OK"), "vzdump", "qmstart", 1), ``, ""},
		"the backup of another guest":   {strings.Replace(backupTask(began, began+9, "OK"), `"101"`, `"102"`, 1), ``, ""},
		"a task of the earlier guest":   {destroyed(began+50, 101) + `,` + backupTask(began, began+9, "OK"), good, ""},
		"a listed backup of some other": {``, strings.Replace(good, `"vmid":101`, `"vmid":102`, 1), ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := backupPVE()
			f.paths["/nodes/pve1/tasks"], f.paths[pbsList] = `[`+c.tasks+`]`, `[`+c.list+`]`

			got := ""
			if asked := mustBackups(t, f).Asked; asked != nil {
				got = asked.Outcome
			}

			if got != c.want {
				t.Errorf("the outcome is %q, want %q", got, c.want)
			}

			// The cluster's own list tells the same, without the node's.
			f = backupPVE()
			f.paths["/cluster/tasks"], f.paths[pbsList] = `[`+c.tasks+`]`, `[`+c.list+`]`
			delete(f.paths, "/nodes/pve1/tasks")

			got = ""
			if asked := mustBackups(t, f).Asked; asked != nil {
				got = asked.Outcome
			}

			if got != c.want {
				t.Errorf("by the cluster's list the outcome is %q, want %q", got, c.want)
			}
		})
	}
}

func destroyed(end int64, vmid int) string {
	return fmt.Sprintf(`{"upid":"UPID:9","node":"pve1","user":"root@pam","type":"qmdestroy","id":"%d","starttime":%d,"endtime":%d,"status":"OK"}`, vmid, end-1, end)
}

func TestReadBackupsTellsOfOneThatRuns(t *testing.T) {
	t.Parallel()

	began := stamp(artMade + 5000)
	others := strings.Replace(backupTask(artMade+5000, 0, ""), "ocfp@pve!cpi", "root@pam", 1)

	for name, c := range map[string]struct {
		lock, tasks string
		want        *BackupRun
	}{
		"ours":                      {"backup", backupTask(artMade+5000, 0, ""), &BackupRun{&began}},
		"somebody else's":           {"backup", others, &BackupRun{&began}},
		"before the lock":           {"", others, &BackupRun{&began}},
		"a job for many guests":     {"backup", ``, &BackupRun{}},
		"none":                      {"", backupTask(artMade+5000, artMade+5009, "OK"), nil},
		"locked for something else": {"snapshot", ``, nil},
		"another guest's":           {"", strings.Replace(others, `"101"`, `"102"`, 1), nil},
		"one that is no backup":     {"", strings.Replace(others, "vzdump", "qmstart", 1), nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := backupPVE()
			f.paths[artPath+"/status/current"] = fmt.Sprintf(`{"status":"running","lock":%q}`, c.lock)
			f.paths["/nodes/pve1/tasks"] = `[` + c.tasks + `]`

			if got := mustBackups(t, f).Running; !reflect.DeepEqual(got, c.want) {
				t.Errorf("the running backup is %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestReadBackupsFindsTheLastOne looks at every storage of every node, and
// leaves out the backups of an earlier guest.
func TestReadBackupsFindsTheLastOne(t *testing.T) {
	t.Parallel()

	f := backupPVE()
	f.paths["/nodes/pve2/storage/local/content"] = `[` + backupRowOf(artMade+9000, "nightly "+fixtureSecret, `"size":7`) + `]`

	got := mustBackups(t, f)
	if want := (&Backup{At: stamp(artMade + 9000), Storage: "local", Size: ptr(int64(7)), Encrypted: EncryptedNo}); !reflect.DeepEqual(got.Last, want) {
		t.Errorf("the last backup is %+v, want %+v", got.Last, want)
	}

	if len(got.Kept) != 1 || got.Kept[0].Storage != "pbs" {
		t.Errorf("the kept backups are %+v", got.Kept)
	}

	// One that is bad, and only has an approximate size.
	f = backupPVE()
	f.paths[pbsList] = `[` + backupRowOf(artMade+1000, "", `"approximate-size":5,"verification":{"state":"failed"}`) + `]`

	if want := (&Backup{At: stamp(artMade + 1000), Storage: "pbs", Size: ptr(int64(5)), Encrypted: EncryptedNo, Verified: "failed"}); !reflect.DeepEqual(mustBackups(t, f).Last, want) {
		t.Errorf("the bad backup is %+v, want %+v", mustBackups(t, f).Last, want)
	}

	// The earlier guest's count for the limit and for nothing else.
	f = backupPVE()
	f.paths[pbsList] = `[` + backupRowOf(artMade-500, artNote, `"size":1024`) + `,` + backupRowOf(artMade-900, artNote, `"size":1024`) + `]`

	got = mustBackups(t, f)
	if got.Last != nil || !got.EveryBackup || len(got.Kept) != 2 || got.Kept[0].At != stamp(artMade-500) {
		t.Errorf("the earlier guest's backups give %+v", got)
	}
}

// TestReadBackupsSaysWhenItCannotTell holds that no partial list passes for
// the whole one.
func TestReadBackupsSaysWhenItCannotTell(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		change func(*fakePVE)
		// counted says that ocfp's own backups can still be counted.
		counted bool
	}{
		"a storage that fails":              {func(f *fakePVE) { f.status[pbsList] = 500 }, false},
		"a storage that answers nothing":    {func(f *fakePVE) { f.paths[pbsList] = `null` }, false},
		"another node's storage that fails": {func(f *fakePVE) { f.status["/nodes/pve2/storage/local/content"] = 595 }, false},
		"no list of the places":             {func(f *fakePVE) { f.status["/cluster/resources"] = 500 }, false},
		"no list of the storages":           {func(f *fakePVE) { f.status["/storage"] = 500 }, false},
		"a storage that is disabled": {func(f *fakePVE) {
			f.paths["/storage"] = `[{"storage":"pbs"},{"storage":"local"},{"storage":"old"}]`
			f.paths["/storage/old"] = `{"type":"nfs","content":"backup","disable":1}`
		}, false},
		"a storage that nothing tells of": {func(f *fakePVE) { f.paths["/storage"] = `[{"storage":"pbs"},{"storage":"local"},{"storage":"old"}]` }, false},
		"a storage with an odd name":      {func(f *fakePVE) { f.paths["/storage"] = `[{"storage":"a/b"}]` }, false},
		"no right to the storages":        {func(f *fakePVE) { f.paths["/access/permissions"] = `{"/vms/101":{"VM.Backup":1}}` }, false},
		"a right that isn't passed on": {func(f *fakePVE) {
			f.paths["/access/permissions"] = `{"/storage":{"Datastore.Audit":1,"Datastore.Allocate":0},"/vms/101":{"VM.Backup":1}}`
		}, false},
		"no right to the guest's backups": {func(f *fakePVE) {
			f.paths["/access/permissions"] = `{"/storage":{"Datastore.Audit":1,"Datastore.Allocate":1}}`
		}, false},
		"no list of the rights":        {func(f *fakePVE) { f.status["/access/permissions"] = 500 }, false},
		"a backup of an unnamed guest": {func(f *fakePVE) { f.paths[pbsList] = `[{"volid":"x","ctime":1798701000,"size":4}]` }, false},
		"a guest that nothing dates": {func(f *fakePVE) {
			f.paths[artPath+"/config"] = `{"digest":"d1","scsi0":"fast:d,size=1G"}`
		}, true},
		"a backup with no time": {func(f *fakePVE) {
			f.paths[pbsList] = `[{"volid":"x","vmid":101,"size":4}]`
		}, true},
		"a backup with no size": {func(f *fakePVE) {
			f.paths[pbsList] = `[{"volid":"x","vmid":101,"ctime":1798701000}]`
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := backupPVE()
			c.change(f)

			got := mustBackups(t, f)
			if got.EveryBackup || (got.Kept != nil) != c.counted {
				t.Errorf("every backup %t, kept %+v, want counted %t", got.EveryBackup, got.Kept, c.counted)
			}
		})
	}

	// A disabled storage that takes no backups hides none.
	f := backupPVE()
	f.paths["/storage"] = `[{"storage":"pbs"},{"storage":"local"},{"storage":"old"}]`
	f.paths["/storage/old"] = `{"type":"nfs","content":"images","disable":1}`

	if got := mustBackups(t, f); !got.EveryBackup {
		t.Errorf("a storage for disks hides backups: %+v", got)
	}
}

func TestReadBackupsJudgesTheStorages(t *testing.T) {
	t.Parallel()

	// The guest has 532 GiB of disks.
	const row = `{"storage":"pbs","type":"pbs","content":"backup","shared":1,"active":%s,"enabled":%s,"avail":%s,"total":%s}`

	for name, c := range map[string]struct {
		active, enabled, avail, total string
		config                        string
		encrypted                     Encrypted
		want                          StorageReason
	}{
		"just enough room":       {"1", "1", "678604832768", "1073741824000", "", EncryptedYes, ""},
		"one byte too few":       {"1", "1", "678604832767", "1073741824000", "", EncryptedYes, StorageNoRoom},
		"no figure for the free": {"1", "1", "null", "1073741824000", "", EncryptedYes, StorageNoRoom},
		"no figure for the size": {"1", "1", "678604832768", "null", "", EncryptedYes, StorageNoRoom},
		"a size of nothing":      {"1", "1", "678604832768", "0", "", EncryptedYes, StorageNoRoom},
		"inactive":               {"0", "1", "678604832768", "1073741824000", "", EncryptedYes, StorageInactive},
		"disabled":               {"1", "0", "678604832768", "1073741824000", "", EncryptedYes, StorageInactive},
		"with no key":            {"1", "1", "678604832768", "1073741824000", `{"type":"pbs"}`, EncryptedNo, StorageNotEncrypted},
		"with an empty key":      {"1", "1", "678604832768", "1073741824000", `{"type":"pbs","encryption-key":""}`, EncryptedNo, StorageNotEncrypted},
		"a directory with a key": {"1", "1", "678604832768", "1073741824000", `{"type":"dir","encryption-key":"x"}`, EncryptedNo, StorageNotEncrypted},
		"of an untold type":      {"1", "1", "678604832768", "1073741824000", `{"encryption-key":"x"}`, EncryptedUnknown, StorageEncryptionUnknown},
		"with no config to read": {"1", "1", "678604832768", "1073741824000", "-", EncryptedUnknown, StorageEncryptionUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := backupPVE()
			f.paths["/nodes/pve1/storage"] = `[` + fmt.Sprintf(row, c.active, c.enabled, c.avail, c.total) + `]`

			switch c.config {
			case "":
			case "-":
				delete(f.paths, "/storage/pbs")
			default:
				f.paths["/storage/pbs"] = c.config
			}

			want := []BackupStorage{{Name: "pbs", Encrypted: c.encrypted, Reason: c.want}}
			if got := mustBackups(t, f).Storages; !reflect.DeepEqual(got, want) {
				t.Errorf("the storages are %+v, want %+v", got, want)
			}
		})
	}

	// A list that can't be read is no empty one.
	f := backupPVE()
	f.status["/nodes/pve1/storage"] = 500

	if got := mustBackups(t, f); got.Storages != nil || got.Last == nil {
		t.Errorf("without the node's storages the answer is %+v", got)
	}
}

// reasonOf is why the Proxmox Backup Server may not take a backup.
func reasonOf(b Backups) StorageReason {
	for _, s := range b.Storages {
		if s.Name == "pbs" {
			return s.Reason
		}
	}

	return "unlisted"
}

// TestReadBackupsNamesTheDisksThatAreLeftOut also holds that a disk whose
// size nobody knows leaves no room anywhere.
func TestReadBackupsNamesTheDisksThatAreLeftOut(t *testing.T) {
	t.Parallel()

	f := backupPVE()
	f.paths[artPath+"/config"] = `{"digest":"d1","scsi10":"fast:c,size=1G,backup=no","scsi2":"fast:b,backup=0,size=1G","scsi0":"fast:a,size=1G,backup=1","unused1":"fast:z,backup=0"}`

	if got := mustBackups(t, f); !slices.Equal(got.LeftOut, []string{"scsi2", "scsi10"}) || reasonOf(got) != "" {
		t.Errorf("left out are %q, and the storages are %+v", got.LeftOut, got.Storages)
	}

	for _, disk := range []string{"fast:a", "/dev/sdb,size=1G", "fast:a,size=8191P"} {
		f.paths[artPath+"/config"] = `{"digest":"d1","scsi0":"fast:c,size=1G","scsi1":"` + disk + `"}`

		if got := reasonOf(mustBackups(t, f)); got != StorageNoRoom {
			t.Errorf("with the disk %s the reason is %q", disk, got)
		}
	}
}

func TestReadBackupsFailsWithACode(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/config", "/status/current"} {
		f := backupPVE()
		f.status[artPath+path] = 500

		var coded *Error
		if _, err := backedUp(t, f); !errors.As(err, &coded) || coded.Code != CodeReadFailed {
			t.Errorf("without %s the error is %v", path, err)
		}
	}

	f := backupPVE()
	f.paths[artPath+"/config"] = `null`

	var coded *Error
	if _, err := backedUp(t, f); !errors.As(err, &coded) || coded.Code != CodeAnswerUnreadable {
		t.Errorf("with no config the error is %v", err)
	}
}
