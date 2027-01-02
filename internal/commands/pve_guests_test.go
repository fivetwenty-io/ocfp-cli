package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

const guestsOCFUUID = "22222222-aaaa-4bbb-8ccc-000000000002"

// fakeGetter answers each path with its JSON, and fails any other.
type fakeGetter map[string]string

func (f fakeGetter) GetCtx(_ context.Context, path string, _ map[string]interface{}) (interface{}, error) {
	var out interface{}

	if json.Unmarshal([]byte(f[path]), &out) != nil {
		return nil, errors.New("fixture-server-text")
	}

	return out, nil
}

func guestsDeps(g leftover.Getter, id guests.Identity) pveGuestsDeps {
	return pveGuestsDeps{
		open:     func(string) (leftover.Getter, string, error) { return g, "ocfp@pve!cpi", nil },
		identity: func(context.Context, string) (guests.Identity, error) { return id, nil },
		flagBloc: func() string { return "" },
		resolve:  func() string { return "lab" },
		now:      func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) },
		limit:    time.Minute,
	}
}

func runGuests(t *testing.T, deps pveGuestsDeps, args ...string) (string, string, error) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	cmd := newPVEGuestsCmd(deps)
	cmd.SetArgs(args)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := cmd.ExecuteContext(t.Context())

	return stdout.String(), stderr.String(), err
}

func TestPVEGuestsPrintsTheBlocsGuests(t *testing.T) {
	t.Parallel()

	g := fakeGetter{
		"/cluster/resources":           `[{"type":"qemu","vmid":3201,"name":"router","node":"pve1","status":"stopped","maxcpu":2,"maxmem":1024,"tags":"bosh-owner--` + guestsOCFUUID + `"}]`,
		"/nodes/pve1/qemu/3201/config": `{"scsi0":"fast:vm-3201-disk-0,size=3G"}`,
		"/cluster/tasks":               `[]`,
	}
	id := guests.Identity{Bloc: "lab", Directors: []guests.Director{{Name: "lab-ocf", UUID: guestsOCFUUID}}, Unread: []string{"lab-mgmt"}}

	stdout, stderr, err := runGuests(t, guestsDeps(g, id), "lab")
	if err != nil || stderr != "" {
		t.Fatalf("pve guests: %v, stderr %q", err, stderr)
	}

	want := `{"readAt":"2027-01-01T00:00:00Z","bloc":"lab","guests":[{"vmid":3201,"name":"router","node":"pve1","state":"stopped","kind":"bosh","director":"lab-ocf",` +
		`"cpus":2,"cpuPercent":null,"memory":1024,"memoryUsed":null,"uptimeSeconds":null,"tags":["bosh-owner--` + guestsOCFUUID + `"],"disks":[{"slot":"scsi0","storage":"fast","size":3221225472}],"seen":"","tasksKnown":false}],` +
		`"tasks":[],"unclear":0,"directorsUnread":["lab-mgmt"],"everyGuest":false,"everyTask":false,"truncated":false}` + "\n"
	if stdout != want {
		t.Errorf("stdout is\n%s, want\n%s", stdout, want)
	}
}

// TestPVEGuestsAddsTheNodesOnlyWhenAsked holds the answer without the flag
// to have no member more, because its readers refuse one they don't know.
func TestPVEGuestsAddsTheNodesOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	const (
		nodes = `[{"node":"pve1","status":"online","cpu":0.5,"maxcpu":4,"mem":512,"maxmem":1000}]`
		want  = `"truncated":false,"nodes":[{"name":"pve1","state":"online","cpus":null,"cpuPercent":null,"memory":null,"memoryUsed":null,"guests":0}]}` + "\n"
	)

	g := fakeGetter{"/cluster/resources": `[]`, "/cluster/tasks": `[]`, "/nodes": nodes}

	stdout, _, err := runGuests(t, guestsDeps(g, guests.Identity{Bloc: "lab"}), "lab")
	if err != nil || strings.Contains(stdout, "nodes") {
		t.Errorf("without the flag: %v, stdout %s", err, stdout)
	}

	stdout, _, err = runGuests(t, guestsDeps(g, guests.Identity{Bloc: "lab"}), "lab", "--nodes")
	if err != nil || !strings.HasSuffix(stdout, want) {
		t.Errorf("with the flag: %v, stdout\n%s, want the end\n%s", err, stdout, want)
	}

	// The guests are still worth an answer when the nodes can't be read.
	delete(g, "/nodes")

	stdout, _, err = runGuests(t, guestsDeps(g, guests.Identity{Bloc: "lab"}), "lab", "--nodes")
	if err != nil || !strings.HasSuffix(stdout, `"truncated":false,"nodes":null}`+"\n") {
		t.Errorf("with no nodes to read: %v, stdout\n%s", err, stdout)
	}
}

// TestPVEGuestsSaysWhereAGuestCanGo asks about the move of a BOSH VM, a
// stemcell, and a guest that isn't the bloc's.
func TestPVEGuestsSaysWhereAGuestCanGo(t *testing.T) {
	t.Parallel()

	const (
		tag = "bosh-owner--" + guestsOCFUUID
		at  = "/nodes/pve1/qemu/3201"
	)

	g := fakeGetter{
		"/cluster/resources": `[{"type":"qemu","vmid":3201,"name":"router","node":"pve1","status":"stopped","maxcpu":2,"maxmem":1024,"tags":"` + tag + `"},
			{"type":"qemu","vmid":9001,"name":"stemcell","node":"pve1","template":1,"status":"stopped","maxcpu":1,"maxmem":1024,"tags":"director--` + guestsOCFUUID + `"}]`,
		"/cluster/tasks":        `[]`,
		"/cluster/ha/resources": `[]`,
		"/nodes": `[{"node":"pve1","status":"online","maxcpu":4,"mem":0,"maxmem":4096},{"node":"pve2","status":"offline"},
			{"node":"pve3","status":"online","maxcpu":4,"mem":0,"maxmem":4096}]`,
		at + "/config":         `{"scsi0":"fast:vm-3201-disk-0,size=3G"}`,
		at + "/status/current": `{"status":"stopped"}`,
		at + "/migrate":        `{"local_disks":[],"local_resources":[]}`,
		"/nodes/pve1/storage":  `[{"storage":"fast","shared":1,"active":1,"enabled":1}]`,
		"/nodes/pve3/storage":  `[{"storage":"fast","shared":1,"active":1,"enabled":1}]`,
		"/nodes/pve3/network":  `[]`,
	}
	id := guests.Identity{Bloc: "lab", Directors: []guests.Director{{Name: "lab-ocf", UUID: guestsOCFUUID}}}

	for vmid, want := range map[string]string{
		"3201": `"move":{"vmid":3201,"targets":[{"node":"pve2","reason":"offline"},{"node":"pve3"}]}}`,
		"9001": `"move":{"vmid":9001,"held":"protected","targets":[]}}`,
		"4242": `"move":null}`,
	} {
		stdout, _, err := runGuests(t, guestsDeps(g, id), "lab", "--move", vmid)
		if err != nil || !strings.Contains(stdout, `"nodes":[{"name":"pve1"`) || !strings.HasSuffix(stdout, want+"\n") {
			t.Errorf("for %s: %v, stdout\n%s, want the end\n%s", vmid, err, stdout, want)
		}
	}

	delete(g, at+"/migrate")

	stdout, _, err := runGuests(t, guestsDeps(g, id), "lab", "--move", "3201")
	if err != nil || !strings.HasSuffix(stdout, `"move":null}`+"\n") {
		t.Errorf("without Proxmox VE's own check: %v, stdout\n%s", err, stdout)
	}
}

// TestPVEGuestsTellsOfTheBackupsOnlyWhenAsked asks about the artifacts VM,
// a BOSH VM, and a guest that isn't the bloc's.
func TestPVEGuestsTellsOfTheBackupsOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	const at = "/nodes/pve1/qemu/101"

	g := fakeGetter{
		"/cluster/resources": `[{"type":"qemu","vmid":101,"name":"lab-artifacts","node":"pve1","status":"stopped","maxcpu":2,"maxmem":1024,"tags":"bloc--lab;managed-by--ocfp;ocfp_role--artifacts"},
			{"type":"qemu","vmid":100,"name":"lab-bastion","node":"pve1","status":"stopped","maxcpu":2,"maxmem":1024,"tags":"bloc--lab;managed-by--ocfp;role--bastion"},
			{"type":"qemu","vmid":3201,"name":"router","node":"pve1","status":"stopped","maxcpu":2,"maxmem":1024,"tags":"bosh-owner--` + guestsOCFUUID + `"}]`,
		"/cluster/tasks":                       `[]`,
		"/nodes":                               `[{"node":"pve1","status":"offline"}]`,
		"/nodes/pve1/qemu/100/config":          `{"net0":"virtio=BC:24:11:00:00:01"}`,
		at + "/config":                         `{"scsi0":"fast:vm-101-disk-0,size=3G,backup=0"}`,
		"/nodes/pve1/qemu/3201/config":         `{"scsi0":"fast:vm-3201-disk-0,size=3G"}`,
		"/nodes/pve1/qemu/3201/status/current": `{"status":"stopped"}`,
		at + "/status/current":                 `{"status":"stopped","lock":"backup"}`,
	}
	id := guests.Identity{Bloc: "lab", Directors: []guests.Director{{Name: "lab-ocf", UUID: guestsOCFUUID}}, MACs: []string{"BC:24:11:00:00:01"}}

	const backups = `"backups":{"vmid":101,"running":{"startedAt":null},"asked":null,"last":null,"kept":null,"everyBackup":false,"leftOut":["scsi0"],"storages":null}}`

	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, `"truncated":false}`},
		{[]string{"--backups", "101"}, `"truncated":false,` + backups},
		{[]string{"--backups", "101", "--move", "9"}, `"guests":3}],"move":null,` + backups},
		{[]string{"--backups", "3201"}, `"truncated":false,"backups":null}`},
		{[]string{"--backups", "9"}, `"truncated":false,"backups":null}`},
	} {
		stdout, _, err := runGuests(t, guestsDeps(g, id), append([]string{"lab"}, c.args...)...)
		if err != nil || !strings.HasSuffix(stdout, c.want+"\n") {
			t.Errorf("%v: %v, stdout\n%s, want the end\n%s", c.args, err, stdout, c.want)
		}
	}
}

func TestPVEGuestsFailsWithACodeAndNoServerText(t *testing.T) {
	t.Parallel()

	noConfig := guestsDeps(nil, guests.Identity{})
	noConfig.open = func(string) (leftover.Getter, string, error) { return nil, "", leftover.ErrConfig }

	noDeployments := guestsDeps(fakeGetter{}, guests.Identity{})
	noDeployments.identity = func(context.Context, string) (guests.Identity, error) { return guests.Identity{}, errGenesisMissing }

	for want, deps := range map[guests.Code]pveGuestsDeps{
		guests.CodeReadFailed:     guestsDeps(fakeGetter{}, guests.Identity{}),
		guests.CodeConfigMissing:  noConfig,
		guests.CodeBlocUnreadable: noDeployments,
	} {
		stdout, stderr, err := runGuests(t, deps)

		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 2 || stdout != "" || !strings.HasPrefix(stderr, "pve guests: "+string(want)+": ") {
			t.Errorf("%s: err %v, stdout %q, stderr %q", want, err, stdout, stderr)
		}

		if strings.Contains(stderr, "fixture-server-text") {
			t.Errorf("%s: stderr repeats the server: %q", want, stderr)
		}
	}
}

// TestPVEGuestsNamesACAFileItCantUse keeps the code at the front of the
// line, where a program reads it, and gives a person the reason behind it.
func TestPVEGuestsNamesACAFileItCantUse(t *testing.T) {
	t.Parallel()

	const secret = "fixture-secret-never-printed"

	file := filepath.Join(t.TempDir(), "pve-ca.pem")
	deps := guestsDeps(nil, guests.Identity{})
	deps.open = func(string) (leftover.Getter, string, error) {
		g, err := leftover.Dial(&config.Config{Provider: "pve", APIEndpoint: "pve.example", AuthToken: "ocfp@pve!cpi", TokenSecret: secret, VerifySSL: true, APICAFile: file})

		return g, "", err
	}

	stdout, stderr, err := runGuests(t, deps, "lab")

	var (
		exit *ExitError
		code *guests.Error
	)

	if !errors.As(err, &exit) || exit.Code != 2 || !errors.As(err, &code) || code.Code != guests.CodeConfigMissing || stdout != "" {
		t.Errorf("%v, stdout %q", err, stdout)
	}

	if !strings.HasPrefix(stderr, "pve guests: PVE_CONFIG_MISSING: ") || !strings.Contains(stderr, "api_ca_file") ||
		!strings.Contains(stderr, "it doesn't exist: "+file) || strings.Count(stderr, "\n") != 1 || strings.Contains(stderr, secret) {
		t.Errorf("stderr is %q", stderr)
	}
}

func TestPVEGuestsRefusesAnotherOutputAndTwoBlocs(t *testing.T) {
	t.Parallel()

	two := guestsDeps(fakeGetter{}, guests.Identity{})
	two.flagBloc = func() string { return "other" }

	if _, _, err := runGuests(t, two, "lab"); !errors.Is(err, errAccessBlocConflict) {
		t.Errorf("with two blocs: %v", err)
	}

	if _, _, err := runGuests(t, guestsDeps(fakeGetter{}, guests.Identity{}), "--output", "table"); !errors.Is(err, errBoshOutput) {
		t.Errorf("as a table: %v", err)
	}
}
