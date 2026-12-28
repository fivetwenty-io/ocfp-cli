package vault

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// newVersionsSafe is a Safe on a vault that answers each "METHOD path" of
// answers with its status and body, and anything else with an empty 404. It
// returns the requests that vault got, too.
func newVersionsSafe(t *testing.T, kvVersion string, answers map[string]struct {
	status int
	body   string
},
) (*Safe, *[]string) {
	t.Helper()

	var got []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sys/mounts" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"secret/": map[string]any{"type": "kv", "options": map[string]any{"version": kvVersion}},
			}})

			return
		}

		key := r.Method + " " + r.URL.RequestURI()
		got = append(got, key)

		a, ok := answers[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[]}`))

			return
		}

		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(&Config{Address: srv.URL, Token: "t"}) //nolint:exhaustruct // only the address and the token matter
	must(t, err)

	return NewSafe(c), &got
}

type versionsAnswer = struct {
	status int
	body   string
}

func TestHistoryReadsTheStateOfEachVersion(t *testing.T) {
	t.Parallel()

	s, got := newVersionsSafe(t, "2", map[string]versionsAnswer{
		"GET /v1/secret/metadata/a/b": {http.StatusOK, `{"data":{"created_time":"2026-12-01T10:00:00.5Z","versions":{
			"10":{"created_time":"2026-12-02T10:00:00Z","deletion_time":"","destroyed":false},
			"9":{"created_time":"2026-12-02T10:00:00Z","deletion_time":"2099-01-01T00:00:00Z","destroyed":false},
			"8":{"created_time":"2026-12-02T10:00:00Z","deletion_time":"2026-12-03T10:00:00Z","destroyed":false},
			"7":{"created_time":"2026-12-02T10:00:00Z","deletion_time":"","destroyed":true}}}}`},
		"GET /v1/secret/data/a/b?version=8": {http.StatusNotFound, `{"data":{"data":null,"metadata":{"version":8}}}`},
		"GET /v1/secret/data/a/b?version=9": {http.StatusOK, `{"data":{"data":{"k":"v9"},"metadata":{"version":9}}}`},
		"DELETE /v1/secret/metadata/a/b":    {http.StatusNoContent, ``},
	})

	h, err := s.History("/secret/a/b")
	must(t, err)

	want := []Version{{7, VersionDestroyed}, {8, VersionDeleted}, {9, VersionAlive}, {10, VersionAlive}}
	if !slices.Equal(h.Versions, want) || !h.Created.Equal(time.Date(2026, 12, 1, 10, 0, 0, 5e8, time.UTC)) {
		t.Errorf("history = %+v", h)
	}

	if !h.Alive() {
		t.Error("a secret whose latest version is there does not read as alive")
	}

	data, err := s.GetVersion("secret/a/b", 9)
	if err != nil || data["k"] != "v9" || len(data) != 1 {
		t.Errorf("version 9 = %d keys, %v", len(data), err)
	}

	_, err = s.GetVersion("secret/a/b", 8)
	if !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("a deleted version = %v", err)
	}

	must(t, s.RemoveHistory("secret/a/b"))

	if !slices.Contains(*got, "DELETE /v1/secret/metadata/a/b") {
		t.Errorf("requests = %q", *got)
	}

	_, err = s.History("secret/none")
	if !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("no secret = %v", err)
	}
}

func TestHistoryRefusesAVaultThatKeepsNoVersions(t *testing.T) {
	t.Parallel()

	s, got := newVersionsSafe(t, "1", nil)

	_, err := s.History("secret/a")
	_, readErr := s.GetVersion("secret/a", 1)
	removeErr := s.RemoveHistory("secret/a")

	for _, e := range []error{err, readErr, removeErr} {
		if !errors.Is(e, ErrNoVersions) {
			t.Errorf("a KV v1 mount = %v", e)
		}
	}

	if len(*got) != 0 {
		t.Errorf("requests = %q", *got)
	}
}
