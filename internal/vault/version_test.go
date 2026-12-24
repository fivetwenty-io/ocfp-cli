package vault

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/require"
)

// versionSafe is a Safe over a secret mount of engine, whose every read
// answers status and body, and the paths it was asked for.
func versionSafe(t *testing.T, engine string, status int, body string) (*Safe, *[]string) {
	t.Helper()

	var asked []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)

		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)

	cfg := api.DefaultConfig()
	cfg.Address = ts.URL
	cfg.MaxRetries = 0

	client, err := api.NewClient(cfg)
	require.NoError(t, err)

	safe := NewSafe(buildVaultClient(client, &Config{}))
	safe.engine.cache["secret"] = &EngineInfo{Type: engine, Path: "secret"}

	return safe, &asked
}

func TestSafeVersionReadsTheMetadata(t *testing.T) {
	t.Parallel()

	safe, asked := versionSafe(t, kvV2Type, http.StatusOK, `{"data":{"current_version":7,"updated_time":"2026-12-01T10:00:00.25Z"}}`)

	got, err := safe.Version("secret/config/lab/cpi")
	require.NoError(t, err)
	require.Equal(t, 7, got.Number)
	require.True(t, got.UpdatedAt.Equal(time.Date(2026, 12, 1, 10, 0, 0, 250000000, time.UTC)))
	require.Equal(t, []string{"/v1/secret/metadata/config/lab/cpi"}, *asked, "a version is read from the metadata alone")
}

func TestSafeVersionIsZeroWithoutVersions(t *testing.T) {
	t.Parallel()

	v1, asked := versionSafe(t, kvV1Type, http.StatusOK, `{}`)

	got, err := v1.Version("secret/config/lab/cpi")
	require.NoError(t, err)
	require.Zero(t, got)
	require.Empty(t, *asked, "a KV v1 mount has no metadata to read")

	missing, _ := versionSafe(t, kvV2Type, http.StatusNotFound, `{"errors":[]}`)

	got, err = missing.Version("secret/config/lab/cpi")
	require.NoError(t, err)
	require.Zero(t, got)
}

func TestSafeVersionRefusesMetadataThatDoesNotRead(t *testing.T) {
	t.Parallel()

	for _, body := range []string{
		`{"data":{"updated_time":"2026-12-01T10:00:00Z"}}`,
		`{"data":{"current_version":1.5,"updated_time":"2026-12-01T10:00:00Z"}}`,
		`{"data":{"current_version":1,"updated_time":"yesterday"}}`,
	} {
		safe, _ := versionSafe(t, kvV2Type, http.StatusOK, body)

		_, err := safe.Version("secret/config/lab/cpi")
		require.ErrorIs(t, err, ErrVersionUnreadable)
	}

	denied, _ := versionSafe(t, kvV2Type, http.StatusForbidden, `{"errors":["permission denied"]}`)

	_, err := denied.Version("secret/config/lab/cpi")
	require.Error(t, err)
}
