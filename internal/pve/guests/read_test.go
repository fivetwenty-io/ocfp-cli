package guests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// fixtureSecret is in every place of the fake server that must not reach an
// answer or an error: a token, a cloud-init password, a description, a task's
// text, and the body of an error.
const fixtureSecret = "fixture-secret-never-printed"

var fixtureNow = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

// fakePVE is a Proxmox VE API on this host. A path it has no body for is a
// 500, and status overrides what a path answers with.
type fakePVE struct {
	mu     sync.Mutex
	paths  map[string]string
	status map[string]int
	reads  []string

	// queries are the reads again, each with its parameters.
	queries []string
}

func (f *fakePVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	if r.Method != http.MethodGet {
		path = r.Method + " " + path
	}

	f.reads = append(f.reads, path)
	f.queries = append(f.queries, path+"?"+r.URL.Query().Encode())

	w.Header().Set("Content-Type", "application/json")

	body, ok := f.paths[path]

	switch status := f.status[path]; {
	case status != 0:
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"data":null,"message":%q}`, fixtureSecret)
	case !ok:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"data":null,"message":%q}`, fixtureSecret)
	default:
		_, _ = fmt.Fprintf(w, `{"data":%s}`, body)
	}
}

// labPVE is a cluster that holds the bloc lab and guests of others.
func labPVE() *fakePVE {
	return &fakePVE{
		status: map[string]int{},
		paths: map[string]string{
			"/access/permissions": `{"/vms":{"VM.Audit":1},"/":{"Sys.Audit":1}}`,
			"/cluster/resources": `[
				{"type":"qemu","vmid":3201,"name":"cf-router","node":"pve2","status":"running","cpu":0.03125,"maxcpu":4,"mem":2147483648,"maxmem":8589934592,"maxdisk":34359738368,"uptime":86400,
				 "tags":"bosh-cpi;bosh-owner--` + ocfUUID + `;deployment--lab-ocf-cf;index--1;instance-group--router"},
				{"type":"qemu","vmid":"3100","name":"lab-mgmt-bosh","node":"pve1","status":"stopped","cpu":0,"maxcpu":2,"mem":0,"maxmem":4294967296,"lock":"backup","tags":"bosh-owner--` + stateID + `;deployment--lab-mgmt-bosh"},
				{"type":"qemu","vmid":3202,"name":"down","node":"pve3","status":"unknown","cpu":0,"mem":0,"maxcpu":1,"maxmem":1073741824,"tags":"bosh-owner--` + ocfUUID + `"},
				{"type":"qemu","vmid":100,"name":"lab-bastion","node":"pve1","status":"running","cpu":0.5,"maxcpu":2,"mem":1073741824,"maxmem":2147483648,"maxdisk":53687091200,"uptime":10,"tags":"` + hostTags + `"},
				{"type":"qemu","vmid":30000,"name":"bosh-stemcell-x-1","node":"pve1","status":"stopped","template":1,"tags":"director--` + ocfUUID + `"},
				{"type":"qemu","vmid":7001,"name":"lab-old","node":"pve1","status":"running","tags":"deployment--lab-ocf-old"},
				{"type":"qemu","vmid":8001,"name":"prod-db","node":"pve1","status":"running","tags":"bosh-owner--` + strangeUUID + `;deployment--prod-ocf-db"},
				{"type":"lxc","vmid":8002,"name":"prod-ct","node":"pve1","status":"running"}
			]`,
			"/nodes/pve1/qemu/100/config":   `{"net0":"virtio=BC:24:11:00:00:01,bridge=vmbr0","cipassword":"` + fixtureSecret + `","description":"` + fixtureSecret + `","scsi0":"local-lvm:vm-100-disk-0,size=50G","meta":"creation-qemu=9.0,ctime=1798700000"}`,
			"/nodes/pve2/qemu/3201/config":  `{"scsi10":"fast:vm-3201-disk-2,size=1T","scsi2":"fast:vm-3201-disk-1,discard=on,size=512M","scsi0":"local-lvm:base-30000-disk-0/vm-3201-disk-0,size=32G","ide2":"local:iso/env.iso,media=cdrom,size=4M","unused0":"fast:vm-3201-disk-9","scsihw":"virtio-scsi-pci","digest":"d1","meta":"creation-qemu=9.0,ctime=1798790000"}`,
			"/nodes/pve1/qemu/3100/config":  `{"digest":"d2","meta":"creation-qemu=9.0,ctime=1798700000"}`,
			"/nodes/pve1/qemu/30000/config": `{"scsi0":"local-lvm:base-30000-disk-0,size=3G"}`,
			"/cluster/tasks": `[
				{"upid":"UPID:pve2:1:2:3:qmstart:3201:root@pam!` + fixtureSecret + `:","node":"pve2","user":"root@pam","type":"qmstart","id":"3201","starttime":1798790100,"endtime":1798790105,"status":"OK"},
				{"upid":"UPID:2","node":"pve1","user":"ocfp@pve","tokenid":"cpi","type":"vzdump","id":"3100","starttime":1798800000},
				{"upid":"UPID:3","node":"pve1","user":"ocfp@pve!cpi","type":"qmigrate","id":"100","starttime":1798790300,"endtime":1798790301,"status":"migration aborted: ` + fixtureSecret + `"},
				{"upid":"UPID:4","node":"pve1","user":"ocfp@pve!cpi","type":"qmsnapshot","id":"100","starttime":1798790400,"endtime":1798790401,"status":"WARNINGS: 2"},
				{"upid":"UPID:5","node":"pve1","user":"root@pam","type":"custom ` + fixtureSecret + `","id":"100","starttime":1798790200,"endtime":1798790201,"status":"OK"},
				{"upid":"UPID:6","node":"pve1","user":"root@pam","type":"qmstop","id":"8001","starttime":1798790200,"endtime":1798790201,"status":"OK"},
				{"upid":"UPID:7","node":"pve1","user":"root@pam","type":"srvreload","id":"networking","starttime":1798790200,"endtime":1798790201,"status":"OK"}
			]`,
		},
	}
}

// dialed serves f and returns the client that ocfp reads Proxmox VE with.
func dialed(t *testing.T, f *fakePVE) leftover.Getter {
	t.Helper()

	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	g, err := leftover.Dial(&config.Config{Provider: "pve", APIEndpoint: srv.URL, AuthToken: "ocfp@pve!cpi", TokenSecret: fixtureSecret})
	if err != nil {
		t.Fatal(err)
	}

	return g
}

func read(t *testing.T, f *fakePVE) (Result, error) {
	t.Helper()

	got, err := Read(context.Background(), dialed(t, f), labIdentity(), "ocfp@pve!cpi", fixtureNow)

	b, merr := json.Marshal(got)
	if merr != nil {
		t.Fatal(merr)
	}

	if strings.Contains(string(b)+fmt.Sprint(err), fixtureSecret) {
		t.Errorf("the answer or its error repeats a secret: %s, %v", b, err)
	}

	return got, err
}

func mustRead(t *testing.T, f *fakePVE) Result {
	t.Helper()

	got, err := read(t, f)
	if err != nil {
		t.Fatal(err)
	}

	return got
}

func ptr[T any](v T) *T { return &v }

func TestReadAnswersTheBlocsOwnGuests(t *testing.T) {
	t.Parallel()

	f := labPVE()
	got := mustRead(t, f)

	vmids := make([]int, 0, len(got.Guests))
	for _, g := range got.Guests {
		vmids = append(vmids, g.VMID)
	}

	if want := []int{100, 3100, 3201, 3202, 30000}; !slices.Equal(vmids, want) {
		t.Fatalf("guests %v, want %v", vmids, want)
	}

	want := Guest{
		VMID: 3201, Name: "cf-router", Node: "pve2", State: "running", Kind: KindBosh, Director: "lab-ocf",
		Deployment: "lab-ocf-cf", Group: "router", Index: "1",
		CPUs: ptr(4.0), CPUPercent: ptr(3.1), Memory: ptr(int64(8589934592)), MemoryUsed: ptr(int64(2147483648)), UptimeSeconds: ptr(int64(86400)),
		Tags: []string{"bosh-cpi", "bosh-owner--" + ocfUUID, "deployment--lab-ocf-cf", "index--1", "instance-group--router"},
		Disks: []Disk{
			{Slot: "scsi0", Storage: "local-lvm", Size: ptr(int64(32 << 30))},
			{Slot: "scsi2", Storage: "fast", Size: ptr(int64(512 << 20))},
			{Slot: "scsi10", Storage: "fast", Size: ptr(int64(1 << 40))},
			{Slot: "unused0", Storage: "fast"},
		},
		TasksKnown: true,
	}

	// The next test covers what the digest stands for.
	want.Seen = got.Guests[2].Seen

	if !reflect.DeepEqual(got.Guests[2], want) {
		t.Errorf("guest 3201 is\n%+v, want\n%+v", got.Guests[2], want)
	}

	if d := got.Guests[1]; d.Kind != KindDirector || d.Director != "lab-mgmt" || d.State != "stopped" || d.Lock != "backup" || d.Disks == nil {
		t.Errorf("the director's VM is %+v", d)
	}

	if got.Guests[0].Kind != KindBastion || got.Guests[4].Kind != KindStemcell {
		t.Errorf("kinds %s and %s", got.Guests[0].Kind, got.Guests[4].Kind)
	}

	if got.Unclear != 1 || !got.EveryGuest || !got.EveryTask || got.Truncated || got.Bloc != "lab" || got.ReadAt != "2027-01-01T12:00:00Z" {
		t.Errorf("the answer is %+v", got)
	}

	// The config of somebody else's guest is never read.
	for _, path := range f.reads {
		if strings.Contains(path, "/8001/") || strings.Contains(path, "/8002/") || strings.Contains(path, "/7001/") || strings.Contains(path, " ") {
			t.Errorf("the read asked for %s", path)
		}
	}
}

// TestSeenStandsForWhatAPersonDecidesBy holds a guest's digest to change
// with the guest, and not with how busy it is.
func TestSeenStandsForWhatAPersonDecidesBy(t *testing.T) {
	t.Parallel()

	const config = "/nodes/pve2/qemu/3201/config"

	before := mustRead(t, labPVE()).Guests
	if len(before[2].Seen) != seenLen {
		t.Fatalf("the digest of a guest is %q", before[2].Seen)
	}

	if before[3].Seen != "" || before[0].Seen != "" {
		t.Errorf("a guest whose config gives no digest has %q and %q", before[3].Seen, before[0].Seen)
	}

	for name, c := range map[string]struct {
		path, old, new string
		same           bool
	}{
		"its memory in use": {"/cluster/resources", `"mem":2147483648`, `"mem":2147480000`, true},
		"its uptime":        {"/cluster/resources", `"uptime":86400`, `"uptime":86410`, true},
		"its state":         {"/cluster/resources", `"node":"pve2","status":"running"`, `"node":"pve2","status":"stopped"`, false},
		"its config":        {config, `"digest":"d1"`, `"digest":"d9"`, false},
	} {
		f := labPVE()
		f.paths[c.path] = strings.Replace(f.paths[c.path], c.old, c.new, 1)

		if got := mustRead(t, f).Guests[2].Seen; (got == before[2].Seen) != c.same {
			t.Errorf("when %s changed, the digest went from %s to %s", name, before[2].Seen, got)
		}
	}
}

// The usage of a guest whose node does not answer is unknown, and so are
// the disks of one whose config can't be read. Neither is a zero.
func TestReadLeavesOutWhatItCannotKnow(t *testing.T) {
	t.Parallel()

	down := mustRead(t, labPVE()).Guests[3]
	if down.State != "unknown" || down.CPUPercent != nil || down.MemoryUsed != nil || down.UptimeSeconds != nil || down.Disks != nil {
		t.Errorf("a guest on a node that is down is %+v", down)
	}

	if down.CPUs == nil || down.Memory == nil {
		t.Errorf("the size of a guest on a node that is down is left out: %+v", down)
	}
}

func TestReadAnswersWhatProxmoxDidToTheBlocsGuests(t *testing.T) {
	t.Parallel()

	got := mustRead(t, labPVE())
	want := []Task{
		{VMID: 3100, Node: "pve1", Type: "vzdump", StartedAt: "2027-01-01T10:40:00Z", Outcome: "running", ByBloc: true},
		{VMID: 100, Node: "pve1", Type: "qmsnapshot", StartedAt: "2027-01-01T08:00:00Z", EndedAt: "2027-01-01T08:00:01Z", Outcome: "warnings", ByBloc: true},
		{VMID: 100, Node: "pve1", Type: "qmigrate", StartedAt: "2027-01-01T07:58:20Z", EndedAt: "2027-01-01T07:58:21Z", Outcome: "failed", ByBloc: true},
		{VMID: 100, Node: "pve1", Type: "other", StartedAt: "2027-01-01T07:56:40Z", EndedAt: "2027-01-01T07:56:41Z", Outcome: "ok"},
		{VMID: 3201, Node: "pve2", Type: "qmstart", StartedAt: "2027-01-01T07:55:00Z", EndedAt: "2027-01-01T07:55:05Z", Outcome: "ok"},
	}

	if len(got.Tasks) != len(want) {
		t.Fatalf("got %d tasks, want %d: %+v", len(got.Tasks), len(want), got.Tasks)
	}

	seen := map[string]bool{}

	for i, task := range got.Tasks {
		if len(task.ID) != 16 || seen[task.ID] {
			t.Errorf("task %d has the id %q", i, task.ID)
		}

		seen[task.ID], task.ID = true, ""
		if task != want[i] {
			t.Errorf("task %d is %+v, want %+v", i, task, want[i])
		}
	}
}

// Proxmox VE gives a VMID again once its guest is gone, so what it did to
// the guest before is somebody else's business.
func TestReadLeavesOutTheTasksOfAnEarlierGuest(t *testing.T) {
	t.Parallel()

	at := func(upid, kind, vmid string, start int) string {
		return fmt.Sprintf(`{"upid":%q,"node":"pve1","user":"root@pam","type":%q,"id":%q,"starttime":%d,"endtime":%d,"status":"OK"}`, upid, kind, vmid, start, start+1)
	}

	f := labPVE()
	f.paths["/cluster/tasks"] = "[" + strings.Join([]string{
		// The config of 3201 says it was made at 1798790000.
		at("a", "qmstart", "3201", 1798700000), at("b", "qmstart", "3201", 1798790001), at("c", "qmcreate", "3201", 1798789995),
		// That of 3100 says an earlier time, but the guest before it was
		// destroyed after that.
		at("d", "qmstop", "3100", 1798790000), at("e", "qmdestroy", "3100", 1798790010), at("f", "qmstart", "3100", 1798790020),
		// A destroy that failed left the guest that was there.
		strings.Replace(at("h", "qmdestroy", "3100", 1798790030), `"OK"`, `"unable to destroy"`, 1),
		// The config of 3202 can't be read, so nobody can say.
		at("g", "qmstart", "3202", 1798790020),
	}, ",") + "]"

	types := []string{}
	for _, task := range mustRead(t, f).Tasks {
		types = append(types, fmt.Sprintf("%d %s %s", task.VMID, task.Type, task.StartedAt[11:]))
	}

	if want := []string{"3100 qmdestroy 07:53:50Z", "3100 qmstart 07:53:40Z", "3201 qmstart 07:53:21Z", "3201 qmcreate 07:53:15Z"}; !slices.Equal(types, want) {
		t.Errorf("tasks %v, want %v", types, want)
	}
}

// A guest that nothing dates may have the VMID of somebody else's former
// guest, so its tasks are left out and the answer says so, even when a
// destroy is among them, since a later one may be missing. A clone that
// gives its template's time is such a guest.
func TestReadLeavesOutTheTasksOfAGuestThatNothingDates(t *testing.T) {
	t.Parallel()

	const router, template = "/nodes/pve2/qemu/3201/config", "/nodes/pve1/qemu/30000/config"

	dated := func(meta string) string { return `{"digest":"d1","meta":"` + meta + `"}` }

	for name, c := range map[string]struct {
		router, template string
		known            bool
	}{
		"a time of its own":         {dated("creation-qemu=9.0,ctime=1798780000"), dated("ctime=1798000000"), true},
		"no meta":                   {`{"digest":"d1"}`, dated("ctime=1798000000"), false},
		"a meta without a time":     {dated("creation-qemu=9.0"), dated("ctime=1798000000"), false},
		"its template's time":       {dated("ctime=1798000000"), dated("ctime=1798000000"), false},
		"a template without a time": {dated("ctime=1798780000"), `{}`, true},
	} {
		f := labPVE()
		f.paths[router], f.paths[template] = c.router, c.template
		f.paths["/cluster/tasks"] = `[
			{"upid":"a","node":"pve2","user":"root@pam","type":"qmdestroy","id":"3201","starttime":1798789000,"endtime":1798789001,"status":"OK"},
			{"upid":"b","node":"pve2","user":"root@pam","type":"qmstart","id":"3201","starttime":1798790000,"endtime":1798790001,"status":"OK"}]`

		got := mustRead(t, f)
		if got.Guests[2].VMID != 3201 || got.Guests[2].TasksKnown != c.known || (len(got.Tasks) == 1) != c.known || !got.EveryTask {
			t.Errorf("with %s, tasksKnown is %t and the tasks are %+v", name, got.Guests[2].TasksKnown, got.Tasks)
		}
	}
}

// A restore brings back a config that can be older than another guest's use
// of the VMID.
func TestReadStartsARestoredGuestAtItsRestore(t *testing.T) {
	t.Parallel()

	f := labPVE()
	f.paths["/cluster/tasks"] = `[
		{"upid":"a","node":"pve2","user":"root@pam","type":"qmstop","id":"3201","starttime":1798790100,"endtime":1798790101,"status":"OK"},
		{"upid":"b","node":"pve2","user":"root@pam","type":"qmrestore","id":"3201","starttime":1798790200,"endtime":1798790300,"status":"OK"},
		{"upid":"c","node":"pve2","user":"root@pam","type":"qmrestore","id":"3201","starttime":1798790400,"endtime":1798790401,"status":"unable to restore"}]`

	got := mustRead(t, f).Tasks
	if len(got) != 2 || got[0].Outcome != outcomeFailed || got[1].Type != taskRestore {
		t.Errorf("the tasks of a restored guest are %+v", got)
	}
}

// An answer that may lack guests or tasks says so, since a short list reads
// like a whole one.
func TestReadSaysWhatTheTokenCannotSee(t *testing.T) {
	t.Parallel()

	f := labPVE()
	f.paths["/access/permissions"] = `{"/vms/3201":{"VM.Audit":1},"/":{"Datastore.Audit":1}}`

	if got := mustRead(t, f); got.EveryGuest || got.EveryTask {
		t.Errorf("the answer claims to be whole: %+v", got)
	}

	f = labPVE()
	f.status["/access/permissions"] = http.StatusForbidden
	f.status["/cluster/tasks"] = http.StatusForbidden

	got := mustRead(t, f)
	if got.EveryGuest || got.EveryTask || got.Tasks != nil || len(got.Guests) != 5 {
		t.Errorf("without its tasks the answer is %+v", got)
	}
}

func TestReadFailsWithACode(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		status int
		body   string
		want   Code
	}{
		"a refused token":     {status: http.StatusUnauthorized, want: CodeAccessRefused},
		"a missing privilege": {status: http.StatusForbidden, want: CodePrivilegeMissing},
		"a server error":      {status: http.StatusInternalServerError, want: CodeReadFailed},
		"no list":             {body: `null`, want: CodeAnswerUnreadable},
		"another shape":       {body: `{"vms":[]}`, want: CodeAnswerUnreadable},
		"a guest without one": {body: `[{"type":"qemu","node":"pve1"}]`, want: CodeAnswerUnreadable},
		"a node that is none": {body: `[{"type":"qemu","vmid":3201,"node":"../access"}]`, want: CodeAnswerUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := labPVE()
			f.paths["/cluster/resources"] = c.body
			f.status["/cluster/resources"] = c.status

			got, err := read(t, f)

			var coded *Error
			if !errors.As(err, &coded) || coded.Code != c.want || got.Guests != nil {
				t.Errorf("Read = %+v, %v, want %s", got, err, c.want)
			}
		})
	}
}

func TestReadFailsWhenProxmoxDoesNotAnswer(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()

	g, err := leftover.Dial(&config.Config{Provider: "pve", APIEndpoint: srv.URL, AuthToken: "ocfp@pve!cpi", TokenSecret: fixtureSecret})
	if err != nil {
		t.Fatal(err)
	}

	_, err = Read(context.Background(), g, labIdentity(), "", fixtureNow)

	var coded *Error
	if !errors.As(err, &coded) || coded.Code != CodeUnreachable {
		t.Errorf("Read = %v, want %s", err, CodeUnreachable)
	}
}

func TestReadBoundsItsAnswer(t *testing.T) {
	t.Parallel()

	rows := make([]string, 0, maxGuests+1)
	for i := range maxGuests + 1 {
		rows = append(rows, fmt.Sprintf(`{"type":"qemu","vmid":%d,"node":"pve1","status":"running","tags":"bosh-owner--%s"}`, 200000-i, ocfUUID))
	}

	tasks := make([]string, 0, maxTasks+1)
	for i := range maxTasks + 1 {
		tasks = append(tasks, fmt.Sprintf(`{"upid":"U%d","node":"pve1","user":"root@pam","type":"qmstart","id":"%d","starttime":%d,"endtime":%d,"status":"OK"}`, i, 200000-maxGuests, 1798790000+i, 1798790000+i))
	}

	f := labPVE()
	f.paths["/cluster/resources"] = "[" + strings.Join(rows, ",") + "]"
	f.paths["/cluster/tasks"] = "[" + strings.Join(tasks, ",") + "]"
	f.paths[fmt.Sprintf("/nodes/pve1/qemu/%d/config", 200000-maxGuests)] = `{"meta":"ctime=1798790000"}`

	got := mustRead(t, f)
	if len(got.Guests) != maxGuests || len(got.Tasks) != maxTasks || !got.Truncated || got.Guests[0].VMID != 200000-maxGuests {
		t.Errorf("got %d guests and %d tasks, truncated %t", len(got.Guests), len(got.Tasks), got.Truncated)
	}
}

func TestReadKeepsTextThatAScreenCanShow(t *testing.T) {
	t.Parallel()

	f := labPVE()
	f.paths["/cluster/resources"] = `[{"type":"qemu","vmid":3201,"name":"a\u0007` + strings.Repeat("b", 300) + `","node":"pve2","status":"<b>","lock":"odd lock","tags":"bosh-owner--` + ocfUUID + `;<script>;ok"}]`

	got := mustRead(t, f).Guests[0]
	if got.Name != "" || got.State != "unknown" || got.Lock != "other" || !slices.Equal(got.Tags, []string{"bosh-owner--" + ocfUUID, "ok"}) {
		t.Errorf("the guest is %+v", got)
	}
}
