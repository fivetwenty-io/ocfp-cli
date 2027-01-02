package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

const (
	guestsOCFUUID = "22222222-aaaa-4bbb-8ccc-000000000002"
	guestsStateID = "33333333-aaaa-4bbb-8ccc-000000000003"
)

// guestsState is a create-env state of a director with one VM.
const guestsState = `{"director_id":"` + guestsStateID + `","current_vm_cid":"3100"}`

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
		`"cpus":2,"cpuPercent":null,"memory":1024,"memoryUsed":null,"uptimeSeconds":null,"tags":["bosh-owner--` + guestsOCFUUID + `"],"disks":[{"slot":"scsi0","storage":"fast","size":3221225472}]}],` +
		`"tasks":[],"unclear":0,"directorsUnread":["lab-mgmt"],"everyGuest":false,"everyTask":false,"truncated":false}` + "\n"
	if stdout != want {
		t.Errorf("stdout is\n%s, want\n%s", stdout, want)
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

// guestsDirector serves /info with uuid and returns the director's exodus.
func guestsDirector(t *testing.T, uuid string) map[string]any {
	t.Helper()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"director","uuid":"` + uuid + `"}`))
	}))
	t.Cleanup(srv.Close)

	out := accessDirector(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})), "10.0.0.6", "fixture")
	out["url"] = srv.URL

	return out
}

func TestReadGuestIdentityTakesOnlyTheBlocsDirectors(t *testing.T) {
	t.Parallel()

	const mgmtUUID = "11111111-aaaa-4bbb-8ccc-000000000001"

	for name, c := range map[string]struct {
		state     string
		createEnv []guests.Director
		unread    []string
	}{
		"with the create-env state": {guestsState, []guests.Director{{Name: "lab-mgmt", UUID: guestsStateID}}, []string{"lab-ocf-edge"}},
		"without it":                {"", nil, []string{"lab-mgmt", "lab-ocf-edge"}},
		"with one that is not JSON": {"director_id: x", nil, []string{"lab-mgmt", "lab-ocf-edge"}},
		"with one without an ID":    {`{"current_vm_cid":"3100"}`, nil, []string{"lab-mgmt", "lab-ocf-edge"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root, r := accessDeployments(t)
			r.exodus["lab-mgmt"] = guestsDirector(t, mgmtUUID)
			r.exodus["lab-ocf"] = guestsDirector(t, guestsOCFUUID)
			delete(r.exodus, "lab-ocf-edge")

			// The state of another bloc's director is never taken.
			writeAccessFile(t, root, "bosh/.genesis/manifests/other-mgmt-state.json", guestsState)

			if c.state != "" {
				writeAccessFile(t, root, "bosh/.genesis/manifests/lab-mgmt-state.json", c.state)
			}

			got, err := readGuestIdentity(t.Context(), "lab", root, r, nil)
			if err != nil {
				t.Fatal(err)
			}

			want := guests.Identity{
				Bloc:      "lab",
				Directors: []guests.Director{{Name: "lab-mgmt", UUID: mgmtUUID}, {Name: "lab-ocf", UUID: guestsOCFUUID}},
				CreateEnv: c.createEnv, Unread: c.unread,
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the identity is\n%+v, want\n%+v", got, want)
			}
		})
	}
}

func TestHostMACsAreAddresses(t *testing.T) {
	t.Parallel()

	for _, m := range hostMACs() {
		if len(m) < len("00:00:00:00:00:00") || strings.ToLower(m) != m {
			t.Errorf("%q is no address", m)
		}
	}
}
