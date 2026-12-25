package vault

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// unreadBloc is the bloc whose secrets the vaults of these tests hold.
const unreadBloc = "ocfp-lab-one"

// unreadCaller is code that decides by whether a path holds a secret.
type unreadCaller func(kv SafeInterface) error

// unreadCallers has one caller for each thing that "not there" allows. Two
// write over the path, one makes a new secret, and one passes a check.
func unreadCallers() map[string]unreadCaller {
	return map[string]unreadCaller{
		"copies a key": func(kv SafeInterface) error {
			src := newFakeSafe()
			src.data[testReservedPath] = map[string]any{"bosh_ip": "192.0.2.4"}

			_, err := CopyKey(src, kv, testReservedPath, "bosh_ip", false)

			return err
		},
		"writes reserved IPs": func(kv SafeInterface) error {
			return newReservedIPGuard(kv, false, logger.Get()).
				SetMultiple(testReservedPath, map[string]any{"bosh_ip": "192.0.2.4"})
		},
		"makes a CA": func(kv SafeInterface) error {
			_, err := LoadOrGenerateBlocCA(kv, unreadBloc)

			return err
		},
		"checks the FQDN base": func(kv SafeInterface) error {
			m := newTargetTestManager(unreadBloc)
			m.config = &config.Config{} //nolint:exhaustruct // the paths need the bloc's name alone
			m.safe = kv

			return m.checkHeldFQDNBase("example.org")
		},
	}
}

// failingSafe is a Safe over a KV v2 vault that answers each read as fail
// does when fail returns true, and that counts the writes it is sent.
func failingSafe(t *testing.T, timeout time.Duration, fail func(w http.ResponseWriter, r *http.Request) bool) (*Safe, *atomic.Int32) {
	t.Helper()

	writes := new(atomic.Int32)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut || r.Method == http.MethodPost:
			writes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case fail(w, r):
		case r.URL.Path == "/v1/sys/mounts":
			_, _ = io.WriteString(w, kvV2Mounts)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"errors":[]}`)
		}
	}))
	t.Cleanup(ts.Close)

	cfg := api.DefaultConfig()
	cfg.Address = ts.URL
	cfg.MaxRetries = 0
	cfg.Timeout = timeout

	client, err := api.NewClient(cfg)
	require.NoError(t, err)

	return NewSafe(buildVaultClient(client, &Config{})), writes //nolint:exhaustruct // the client is made already
}

// A vault that does not say whether a path holds a secret stops each caller
// that would otherwise write, make a secret, or pass a check.
func TestNoCallerTakesAnUnreadPathForAnEmptyOne(t *testing.T) {
	t.Parallel()

	refuse := func(under string, status int, body string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasPrefix(r.URL.Path, under) {
				return false
			}

			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)

			return true
		}
	}

	for fault, fail := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"mounts denied": refuse("/v1/sys/mounts", http.StatusForbidden, `{"errors":["permission denied"]}`),
		"read denied":   refuse("/v1/secret/", http.StatusForbidden, `{"errors":["permission denied"]}`),
		"sealed":        refuse("/v1/", http.StatusServiceUnavailable, `{"errors":["Vault is sealed"]}`),
		"sealed midway": refuse("/v1/secret/", http.StatusServiceUnavailable, `{"errors":["Vault is sealed"]}`),
	} {
		for does, call := range unreadCallers() {
			t.Run(fault+" "+does, func(t *testing.T) {
				t.Parallel()

				kv, writes := failingSafe(t, 0, fail)
				requireStopped(t, call(kv), writes)
			})
		}
	}
}

// A read that times out is retried, so this test takes the waits between
// the tries away, and runs alone because every read shares them.
func TestNoCallerTakesATimeoutForAnEmptyPath(t *testing.T) {
	old := sleepFn
	sleepFn = func(time.Duration) {}

	t.Cleanup(func() { sleepFn = old })

	for does, call := range unreadCallers() {
		t.Run(does, func(t *testing.T) {
			kv, writes := failingSafe(t, 50*time.Millisecond, func(_ http.ResponseWriter, r *http.Request) bool {
				if !strings.HasPrefix(r.URL.Path, "/v1/secret/") {
					return false
				}

				<-r.Context().Done()

				return true
			})
			requireStopped(t, call(kv), writes)
		})
	}
}

// requireStopped checks that a caller stopped at a path it could not read,
// said which, and wrote nothing.
func requireStopped(t *testing.T, err error, writes *atomic.Int32) {
	t.Helper()

	require.Error(t, err)
	require.NotErrorIs(t, err, ErrSecretNotFound)
	require.ErrorContains(t, err, "secret/")
	assert.Zero(t, writes.Load(), "wrote to a vault that could not be read")
}

// A new bloc's vault holds nothing, and says so. Each caller goes on.
func TestEachCallerGoesOnInAFreshVault(t *testing.T) {
	t.Parallel()

	for does, call := range unreadCallers() {
		t.Run(does, func(t *testing.T) {
			t.Parallel()

			v, url := newMemVault(t, map[string]map[string]any{})

			require.NoError(t, call(NewSafe(clientFor(t, url))))

			switch does {
			case "makes a CA":
				assert.NotEmpty(t, v.get("secret/ocfp/"+unreadBloc+"/ca", "key"))
			case "checks the FQDN base":
			default:
				assert.Equal(t, "192.0.2.4", v.get(testReservedPath, "bosh_ip"))
			}
		})
	}
}
