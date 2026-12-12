//go:build unix

package jobexec

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

const (
	testShieldSession = "session-Xq7Lm2"
	testShieldAdmin   = "shieldpass-Kd93Lw"
	testShieldStore   = testBlocBloc + "-mgmt-shield"
)

// fakeShield is a SHIELD core's API, as far as the store step uses it.
type fakeShield struct {
	srv *httptest.Server

	mu     sync.Mutex
	calls  []string
	stores map[string]map[string]any
	login  int
}

func newFakeShield(t *testing.T) *fakeShield {
	t.Helper()

	s := &fakeShield{stores: map[string]map[string]any{}, login: http.StatusOK}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)

	return s
}

func (s *fakeShield) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.calls = append(s.calls, r.Method+" "+r.URL.RequestURI())

	if r.URL.Path == "/v2/auth/login" {
		var in struct{ Username, Password string }

		_ = json.NewDecoder(r.Body).Decode(&in)
		if s.login != http.StatusOK || in.Username != "admin" || in.Password != testShieldAdmin {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"Incorrect username or password"}`)

			return
		}

		w.Header().Set("X-Shield-Session", testShieldSession)
		_, _ = io.WriteString(w, `{"user":{"name":"admin"}}`)

		return
	}

	if r.Header.Get("X-Shield-Session") != testShieldSession {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"Authorization required"}`)

		return
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v2/auth/logout":
		_, _ = io.WriteString(w, `{"ok":"Successfully logged out"}`)
	case r.Method == http.MethodGet && r.URL.Path == "/v2/global/stores":
		var out []map[string]any

		for uuid, st := range s.stores {
			if st["name"] == r.URL.Query().Get("name") && r.URL.Query().Get("exact") == "t" {
				out = append(out, map[string]any{"uuid": uuid, "name": st["name"], "plugin": st["plugin"]})
			}
		}

		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost && r.URL.Path == "/v2/global/stores":
		var in map[string]any

		_ = json.NewDecoder(r.Body).Decode(&in)
		s.stores["new-uuid"] = in
		_ = json.NewEncoder(w).Encode(map[string]any{"uuid": "new-uuid", "name": in["name"]})
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v2/global/stores/"):
		uuid := strings.TrimPrefix(r.URL.Path, "/v2/global/stores/")
		if _, ok := s.stores[uuid]; !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"No such storage system"}`)

			return
		}

		var in map[string]any

		_ = json.NewDecoder(r.Body).Decode(&in)
		s.stores[uuid] = in
		_ = json.NewEncoder(w).Encode(map[string]any{"uuid": uuid, "name": in["name"]})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *fakeShield) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.calls...)
}

// external makes the fake bloc keep its CF blobs in the artifacts store,
// and points the run's SHIELD calls at s, whose certificate names
// 127.0.0.1, by SHIELD's exodus.
func (f *servicesFake) external(s *fakeShield) {
	f.v.set("ocf/cf/blobstores/main", map[string]any{"mode": "external"})
	f.v.set("secret/exodus/"+testBlocBloc+"-mgmt/shield", map[string]any{
		"agent_ip": "127.0.0.1", "admin_username": "admin", "admin_password": testShieldAdmin,
		"ca_cert": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.srv.Certificate().Raw})),
	})

	addr := s.srv.Listener.Addr().String()
	f.s.shieldDial = func(ctx context.Context, network, got string) (net.Conn, error) {
		if got != "127.0.0.1:443" {
			return nil, &net.AddrError{Err: "the test reaches SHIELD only on its IP", Addr: got}
		}

		var d net.Dialer

		return d.DialContext(ctx, network, addr)
	}
}

func TestServicesMgmtRegistersSHIELDsS3Store(t *testing.T) {
	t.Parallel()

	s := newFakeShield(t)
	f := servicesFakeWith(t)
	f.external(s)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	want := []string{
		"POST /v2/auth/login",
		"GET /v2/global/stores?exact=t&name=" + testShieldStore,
		"POST /v2/global/stores",
		"GET /v2/auth/logout",
	}
	if calls := s.seen(); strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("SHIELD calls\n%q\nwant\n%q", calls, want)
	}

	st := s.stores["new-uuid"]
	if st["name"] != testShieldStore || st["plugin"] != "s3" || st["agent"] != "127.0.0.1:5444" {
		t.Errorf("store name %v plugin %v agent %v", st["name"], st["plugin"], st["agent"])
	}

	cfg, _ := st["config"].(map[string]any)
	for k, v := range map[string]any{
		"s3_host": "https://192.0.2.30:9000", "bucket": testShieldStore, "region": "us-east-1",
		"access_key_id": "AKEXAMPLE", "secret_access_key": "SKEXAMPLE",
		"signature_version": "4", "skip_ssl_validation": false,
	} {
		if cfg[k] != v {
			t.Errorf("store config %s is not as the bloc's vault gives it", k)
		}
	}

	if !strings.Contains(strings.Join(got.logs, "\n"), "registered the SHIELD store "+testShieldStore) {
		t.Errorf("logs %q", got.logs)
	}

	if strings.Contains(strings.Join(got.logs, "\n"), testShieldAdmin) {
		t.Errorf("the job's log holds SHIELD's admin password")
	}

	if msg := got.finished(blocStepGate).Message; strings.Contains(msg, "SHIELD has no store") {
		t.Errorf("the gate said %q on a bloc whose SHIELD has a store", msg)
	}
}

func TestServicesMgmtUpdatesAnExistingSHIELDStore(t *testing.T) {
	t.Parallel()

	s := newFakeShield(t)
	s.stores["old-uuid"] = map[string]any{"name": testShieldStore, "plugin": "s3", "config": map[string]any{"access_key_id": "OLD"}}

	f := servicesFakeWith(t)
	f.external(s)
	f.v.set("mgmt/shield/blobstores/main", map[string]any{
		"mode": "external", "endpoint": "https://192.0.2.30:9000", "host": "192.0.2.30", "region": "us-east-1",
		"bucket": testShieldStore, "ca_cert": "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n",
	})

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	for _, c := range s.seen() {
		if strings.HasPrefix(c, "POST /v2/global/stores") {
			t.Errorf("a rerun made a second store: %q", s.seen())
		}
	}

	if len(s.stores) != 1 {
		t.Fatalf("SHIELD holds %d stores", len(s.stores))
	}

	cfg, _ := s.stores["old-uuid"]["config"].(map[string]any)
	if cfg["access_key_id"] != "AKEXAMPLE" {
		t.Errorf("the store's credentials were not brought up to date")
	}

	// The s3 plugin takes no CA, so a store behind a private CA is reached
	// without verifying it.
	if cfg["skip_ssl_validation"] != true {
		t.Errorf("skip_ssl_validation is %v for a store behind a private CA", cfg["skip_ssl_validation"])
	}

	if !strings.Contains(strings.Join(got.logs, "\n"), "updated the SHIELD store "+testShieldStore) {
		t.Errorf("logs %q", got.logs)
	}
}

func TestServicesMgmtRegistersNoStoreOnALocalBlobstoreBloc(t *testing.T) {
	t.Parallel()

	s := newFakeShield(t)
	f := servicesFakeWith(t)
	f.s.shieldDial = func(context.Context, string, string) (net.Conn, error) {
		t.Error("the run dialed SHIELD on a local-blobstore bloc")

		return nil, net.ErrClosed
	}

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if calls := s.seen(); len(calls) != 0 {
		t.Errorf("SHIELD calls %q", calls)
	}

	if !strings.Contains(strings.Join(got.logs, "\n"), shieldNoStoreLocal) {
		t.Errorf("logs %q", got.logs)
	}

	// The operator sees it without reading the log: as a warning of the
	// SHIELD step, and in the gate's summary, the run's last word.
	warned := slices.ContainsFunc(got.events, func(e progress.Event) bool {
		return e.Kind == progress.EventWarning && e.Step == "shield" && e.Message == shieldNoStoreLocal
	})
	if !warned {
		t.Errorf("no warning of the SHIELD step says SHIELD has no store: %+v", got.events)
	}

	if msg := got.finished(blocStepGate).Message; !strings.HasSuffix(msg, "; "+shieldNoStoreLocal) {
		t.Errorf("the gate said %q", msg)
	}
}

func TestServicesMgmtUpdateGateSaysSHIELDHasNoStore(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	f.list(t, testBlocBloc+"-mgmt-shield", testBlocBloc+"-mgmt-prometheus", testBlocBloc+"-mgmt-doomsday",
		testBlocBloc+"-mgmt-concourse", testBlocBloc+"-mgmt-jumpbox")

	code, got = runServices(t, f, servicesMgmtUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if msg := got.finished(blocStepGate).Message; !strings.HasSuffix(msg, "; "+shieldNoStoreLocal) {
		t.Errorf("the gate said %q", msg)
	}
}

func TestServicesMgmtRefusesASHIELDStoreItCannotRegister(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name  string
		setup func(f *servicesFake, s *fakeShield)
		want  string
	}{
		{"no exodus", func(f *servicesFake, _ *fakeShield) {
			f.v.set("secret/exodus/"+testBlocBloc+"-mgmt/shield", nil)
		}, "SHIELD's exodus at secret/exodus/" + testBlocBloc + "-mgmt/shield cannot be read"},
		{"no admin password", func(f *servicesFake, s *fakeShield) {
			f.v.set("secret/exodus/"+testBlocBloc+"-mgmt/shield", map[string]any{"agent_ip": "127.0.0.1", "admin_username": "admin", "ca_cert": "x"})
		}, "SHIELD's exodus has no admin_password"},
		{"a bad CA", func(f *servicesFake, _ *fakeShield) {
			f.v.set("secret/exodus/"+testBlocBloc+"-mgmt/shield", map[string]any{"agent_ip": "127.0.0.1", "admin_username": "admin", "admin_password": testShieldAdmin, "ca_cert": "not a certificate"})
		}, "SHIELD's exodus ca_cert holds no PEM certificate"},
		{"a refused login", func(_ *servicesFake, s *fakeShield) {
			s.login = http.StatusUnauthorized
		}, "SHIELD refused the admin login from its exodus: 401"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			s := newFakeShield(t)
			f := servicesFakeWith(t)
			f.external(s)
			c.setup(f, s)

			code, got := runServices(t, f, servicesMgmtTier)
			wantRefused(t, code, got, "shield", blocenv.CodeServicesShieldFailed)

			if msg := got.finished("shield").Message; !strings.Contains(msg, c.want) {
				t.Errorf("shield said %q, want %q", msg, c.want)
			}

			if exists(f.stateOf(testBlocBloc+"-mgmt", ""), "shield.passed") {
				t.Errorf("SHIELD passed without its store")
			}
		})
	}
}
