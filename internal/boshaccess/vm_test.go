package boshaccess

import (
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeVMs is a director that holds deployments, their VMs, and its locks.
type fakeVMs struct {
	mu    sync.Mutex
	paths map[string]string
	reads []string

	// queries are what the reads of the tasks asked for.
	queries []string
}

func (f *fakeVMs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	if r.URL.Path == "/oauth/token" {
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"bearer","expires_in":600}`))

		return
	}

	f.reads = append(f.reads, r.Method+" "+r.URL.Path)

	if r.URL.Path == "/tasks" {
		f.queries = append(f.queries, r.URL.Query().Encode())
	}

	body, ok := f.paths[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":600000,"description":"` + ocfSecret + `"}`))

		return
	}

	_, _ = w.Write([]byte(body))
}

func labVMs() *fakeVMs {
	return &fakeVMs{paths: map[string]string{
		"/deployments":                        `[{"name":"lab-ocf-cf"},{"name":"lab-ocf-blacksmith"}]`,
		"/deployments/lab-ocf-cf/vms":         `[{"cid":"3201-0a1b2c3d-4e5f6a7b","job":"router","index":0,"id":"a","active":true},{"cid":"3202-0a1b2c3d-4e5f6a7c","job":"router","index":0,"id":"a","active":false}]`,
		"/deployments/lab-ocf-blacksmith/vms": `[{"cid":"3300","job":"broker","index":0,"id":"b","active":true}]`,
		"/locks":                              `[{"type":"deployment","resource":["lab-ocf-blacksmith"],"timeout":"1","task_id":"9"},{"type":"release","resource":["lab-ocf-cf"],"timeout":"1","task_id":"9"}]`,
	}}
}

// servedVMs is the director that f plays.
func servedVMs(t *testing.T, f *fakeVMs) Director {
	t.Helper()

	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))

	return Director{Name: "lab-ocf", URL: srv.URL, CACert: ca, UAAURL: srv.URL, UAACACert: ca, ClientID: "reader", ClientSecret: ocfSecret}
}

// findVM serves f and asks it for cid.
func findVM(t *testing.T, f *fakeVMs, cid string) (VMStanding, error) {
	t.Helper()

	got, err := FindVM(t.Context(), servedVMs(t, f), func(c string) bool { return c == cid })
	if err != nil && strings.Contains(err.Error(), ocfSecret) {
		t.Errorf("the error repeats a secret: %v", err)
	}

	return got, err
}

func TestFindVMSaysHowAVMStands(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		cid  string
		want VMStanding
	}{
		"the one its instance uses":   {"3201-0a1b2c3d-4e5f6a7b", VMStanding{Deployment: "lab-ocf-cf", CID: "3201-0a1b2c3d-4e5f6a7b", Current: true}},
		"a second one of an instance": {"3202-0a1b2c3d-4e5f6a7c", VMStanding{Deployment: "lab-ocf-cf", CID: "3202-0a1b2c3d-4e5f6a7c"}},
		"one that a deploy holds":     {"3300", VMStanding{Deployment: "lab-ocf-blacksmith", CID: "3300", Current: true, Locked: true}},
		"one it does not list":        {"4242", VMStanding{}},
	} {
		f := labVMs()

		got, err := findVM(t, f, c.cid)
		if err != nil || got != c.want {
			t.Errorf("%s: %+v, %v, want %+v", name, got, err, c.want)
		}

		for _, r := range f.reads {
			if !strings.HasPrefix(r, "GET ") || strings.Contains(r, "?") {
				t.Errorf("%s: the search sent %s", name, r)
			}
		}
	}
}

// TestFindVMFailsOnAnyReadItCannotMake holds the search to an error, since a
// VM that is missing from half an answer may still be current.
func TestFindVMFailsOnAnyReadItCannotMake(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/deployments", "/deployments/lab-ocf-cf/vms", "/locks"} {
		f := labVMs()
		delete(f.paths, path)

		if got, err := findVM(t, f, "3300"); !errors.Is(err, ErrDirectorUnread) || got != (VMStanding{}) {
			t.Errorf("without %s: %+v, %v", path, got, err)
		}
	}
}

func TestIdleNeedsNoLockAndNoUnfinishedTask(t *testing.T) {
	t.Parallel()

	const task = `[{"id":9,"state":"queued","description":"create deployment","deployment":"lab-ocf-cf"}]`

	for name, c := range map[string]struct {
		locks, tasks, deployment string
		want                     bool
	}{
		"nothing goes on":                {`[]`, `[]`, "lab-ocf-cf", true},
		"another deployment is locked":   {labVMs().paths["/locks"], `[]`, "lab-ocf-cf", true},
		"the deployment is locked":       {labVMs().paths["/locks"], `[]`, "lab-ocf-blacksmith", false},
		"the deployment has a task":      {`[]`, task, "lab-ocf-cf", false},
		"nothing goes on at all":         {`[]`, `[]`, "", true},
		"any lock counts for a director": {`[{"type":"release","resource":["cf"],"timeout":"1","task_id":"9"}]`, `[]`, "", false},
		"so does any task":               {`[]`, task, "", false},
	} {
		f := labVMs()
		f.paths["/locks"], f.paths["/tasks"] = c.locks, c.tasks

		got, err := Idle(t.Context(), servedVMs(t, f), c.deployment)
		if err != nil || got != c.want {
			t.Errorf("%s: %t, %v", name, got, err)
		}

		for _, q := range f.queries {
			want := "limit=1&state=queued%2Cprocessing%2Ccancelling&verbose=2"
			if c.deployment != "" {
				want = "deployment=" + c.deployment + "&" + want
			}

			if q != want {
				t.Errorf("%s: the tasks were asked for with %s", name, q)
			}
		}
	}

	for _, path := range []string{"/locks", "/tasks"} {
		f := labVMs()
		f.paths["/locks"], f.paths["/tasks"] = `[]`, `[]`
		delete(f.paths, path)

		if got, err := Idle(t.Context(), servedVMs(t, f), ""); got || !errors.Is(err, ErrDirectorUnread) {
			t.Errorf("without %s: %t, %v", path, got, err)
		}
	}
}
