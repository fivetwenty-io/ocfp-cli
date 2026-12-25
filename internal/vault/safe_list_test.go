package vault

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/require"
)

// kvV2Mounts is the answer of a vault whose secret/ mount is KV v2.
const kvV2Mounts = `{"data":{"secret/":{"type":"kv","options":{"version":"2"}}}}`

// listSafe is a Safe over a vault whose KV v2 mount at secret/ holds one
// path, and whose reads of its mounts answer status and body.
func listSafe(t *testing.T, status int, body string) *Safe {
	t.Helper()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sys/mounts":
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		case "/v1/secret/metadata/config/lab", "/v1/secret/metadata/config/lab/":
			_, _ = io.WriteString(w, `{"data":{"keys":["cpi/"]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"errors":[]}`)
		}
	}))
	t.Cleanup(ts.Close)

	return NewSafe(clientFor(t, ts.URL))
}

// clientFor is a client of the vault at url that never retries.
func clientFor(t *testing.T, url string) *Client {
	t.Helper()

	cfg := api.DefaultConfig()
	cfg.Address = url
	cfg.MaxRetries = 0

	client, err := api.NewClient(cfg)
	require.NoError(t, err)

	return buildVaultClient(client, &Config{})
}

func TestSafeListReadsTheMount(t *testing.T) {
	t.Parallel()

	safe := listSafe(t, http.StatusOK, kvV2Mounts)

	got, err := safe.List("secret/config/lab")
	require.NoError(t, err)
	require.Equal(t, []string{"cpi/"}, got)

	got, err = safe.List("secret/config/none")
	require.NoError(t, err)
	require.Empty(t, got, "a path that holds nothing is an empty listing")
}

// A mount whose engine cannot be read may hold anything, so a listing of
// it is an error and never an empty one.
func TestSafeListNeverTakesUnreadMountsForNothing(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"denied":    {http.StatusForbidden, `{"errors":["permission denied"]}`},
		"sealed":    {http.StatusServiceUnavailable, `{"errors":["Vault is sealed"]}`},
		"failed":    {http.StatusInternalServerError, `{"errors":["internal error"]}`},
		"no answer": {http.StatusNotFound, `{"errors":[]}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			safe := listSafe(t, c.status, c.body)

			got, err := safe.List("secret/config/lab")
			require.Error(t, err)
			require.Nil(t, got)

			_, err = safe.Export("secret/config/lab")
			require.Error(t, err, "an export of what cannot be listed is not an empty one")
		})
	}
}

// An export is a copy of last resort, so a secret or a folder that it
// cannot read is an error and never a gap.
func TestSafeExportNamesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	const folder = "secret/config/lab"

	for name, method := range map[string]string{"read": http.MethodGet, "list": "LIST"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			v, url := newMemVault(t, map[string]map[string]any{
				folder:          {"domain": "example.com"},
				folder + "/cpi": {"user": "someone"},
			})
			safe := NewSafe(clientFor(t, url))

			got, err := safe.Export("secret/config")
			require.NoError(t, err)
			require.Equal(t, map[string]any{
				"lab":     map[string]any{"domain": "example.com"},
				"lab/cpi": map[string]any{"user": "someone"},
			}, got)

			v.denyWhen(func(m, p string) bool { return m == method && p == folder })

			_, err = safe.Export("secret/config")
			require.ErrorContains(t, err, folder)
		})
	}
}
