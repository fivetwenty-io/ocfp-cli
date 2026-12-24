package shieldfresh_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/shieldfresh"
)

const password = "s3cr3t-admin"

var now = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

type job struct {
	name, schedule string
	// age is the age of the newest valid archive, or 0 for none.
	age time.Duration
}

type exodus struct {
	m   map[string]any
	err error
}

func (e exodus) Exodus(context.Context, string, string) (map[string]any, error) { return e.m, e.err }

func repo(t *testing.T, envs ...string) string {
	t.Helper()

	root := t.TempDir()
	dir := filepath.Join(root, "shield")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".genesis"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".genesis", "config"), []byte("deployment_type: shield\n"), 0o600))

	for _, env := range envs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, env+".yml"), []byte("genesis:\n  env: "+env+"\n"), 0o600))
	}

	return root
}

// fakeSHIELD serves one tenant's jobs and archives, and records every
// request that is not a read.
func fakeSHIELD(t *testing.T, jobs []job, writes *[]string) (map[string]any, func(context.Context, string, string) (net.Conn, error)) {
	t.Helper()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.URL.Path != "/v2/auth/login" {
			*writes = append(*writes, r.Method+" "+r.URL.Path)
		}

		var out any

		switch r.URL.Path {
		case "/v2/auth/login":
			w.Header().Set("X-Shield-Session", "session")

			out = map[string]any{}
		case "/v2/auth/logout":
			out = map[string]any{}
		case "/v2/tenants":
			out = []map[string]any{{"uuid": "t1", "name": "Default Tenant"}}
		case "/v2/tenants/t1/jobs":
			list := []map[string]any{}
			for _, j := range jobs {
				list = append(list, map[string]any{
					"uuid": "j-" + j.name, "name": j.name, "schedule": j.schedule,
					"target": map[string]any{"uuid": "tg-" + j.name, "config": map[string]any{"password": "target-secret"}},
					"store":  map[string]any{"uuid": "st"},
				})
			}

			out = list
		case "/v2/tenants/t1/archives":
			list := []map[string]any{}
			for _, j := range jobs {
				if "tg-"+j.name == r.URL.Query().Get("target") && r.URL.Query().Get("status") == "valid" && j.age > 0 {
					list = append(list, map[string]any{"taken_at": now.Add(-j.age).Unix()})
				}
			}

			out = list
		default:
			w.WriteHeader(http.StatusNotFound)

			return
		}

		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)

	ex := map[string]any{
		"agent_ip":       "127.0.0.1",
		"ca_cert":        string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})),
		"admin_username": "admin",
		"admin_password": password,
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}

	return ex, dial
}

func TestReadSaysHowFreshEachJobIs(t *testing.T) {
	t.Parallel()

	var writes []string

	ex, dial := fakeSHIELD(t, []job{
		{"daily-fresh", "daily at 4:00", 20 * time.Hour},
		{"daily-stale", "daily 4am", 49 * time.Hour},
		{"daily-critical", "daily at 4am", 97 * time.Hour},
		{"hourly-stale", "hourly at 15", 3 * time.Hour},
		{"six-hours", "every 6 hours from 0:00", 11 * time.Hour},
		{"minutes", "every 30 minutes", 3 * time.Hour},
		{"weekly", "sundays at 3am", 13 * 24 * time.Hour},
		{"monthly", "1st sunday at 3am", 40 * 24 * time.Hour},
		{"odd", "whenever", 27 * time.Hour},
		{"never", "daily 4am", 0},
	}, &writes)

	got, err := shieldfresh.Read(context.Background(), shieldfresh.Options{
		DeploymentsDir: repo(t, "lab-mgmt"), Reader: exodus{m: ex}, Now: now, Dial: dial,
	})
	require.NoError(t, err)
	require.True(t, got.Available)

	states := map[string]string{}
	for _, j := range got.Jobs {
		states[j.Name] = j.Status
	}

	assert.Equal(t, map[string]string{
		"daily-fresh": "fresh", "daily-stale": "stale", "daily-critical": "critical",
		"hourly-stale": "stale", "six-hours": "fresh", "minutes": "critical",
		"weekly": "fresh", "monthly": "fresh", "odd": "stale", "never": "missing",
	}, states)
	assert.Empty(t, writes, "the check changed SHIELD")

	line, err := json.Marshal(got)
	require.NoError(t, err)

	for _, secret := range []string{password, "target-secret", "127.0.0.1", "session"} {
		assert.NotContains(t, string(line), secret)
	}
}

func TestReadIsNotAvailableWithoutSHIELDOrItsCredential(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		envs   []string
		ex     map[string]any
		reason string
	}{
		"no shield env": {nil, nil, "not-deployed"},
		"empty exodus":  {[]string{"lab-mgmt"}, map[string]any{}, "no-credential"},
		"no password":   {[]string{"lab-mgmt"}, map[string]any{"agent_ip": "10.0.0.1", "admin_username": "admin", "ca_cert": "x"}, "no-credential"},
	} {
		got, err := shieldfresh.Read(context.Background(), shieldfresh.Options{
			DeploymentsDir: repo(t, c.envs...), Reader: exodus{m: c.ex}, Now: now,
		})
		require.NoError(t, err, name)

		line, err := json.Marshal(got)
		require.NoError(t, err, name)
		assert.JSONEq(t, `{"available":false,"reason":"`+c.reason+`","jobs":[]}`, string(line), name)
	}
}

func TestReadFailsWithoutNamingAValue(t *testing.T) {
	t.Parallel()

	ex := map[string]any{"agent_ip": "10.9.8.7", "ca_cert": "not pem", "admin_username": "admin", "admin_password": password}

	_, err := shieldfresh.Read(context.Background(), shieldfresh.Options{
		DeploymentsDir: repo(t, "lab-mgmt"), Reader: exodus{m: ex}, Now: now,
	})
	require.Error(t, err)
	assert.False(t, strings.Contains(err.Error(), password) || strings.Contains(err.Error(), "10.9.8.7"), err.Error())
}
