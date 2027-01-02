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

// findVM serves f and asks it for cid.
func findVM(t *testing.T, f *fakeVMs, cid string) (VMStanding, error) {
	t.Helper()

	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	d := Director{Name: "lab-ocf", URL: srv.URL, CACert: ca, UAAURL: srv.URL, UAACACert: ca, ClientID: "reader", ClientSecret: ocfSecret}

	got, err := FindVM(t.Context(), d, func(c string) bool { return c == cid })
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
