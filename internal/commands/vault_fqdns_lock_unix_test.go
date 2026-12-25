//go:build unix

package commands

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

const fqdnLockBloc = "lab-one"

const fqdnLockConfig = `blocs:
  lab-one:
    provider: pve
    region: pve1
    api_endpoint: "https://pve.invalid:8006/api2/json"
    auth_token: "ocfp@pve!check"
    token_secret: "00000000-0000-0000-0000-000000000001"
    # a comment the command has to leave alone
`

// runFQDNBaseWhileLocked runs "vault populate fqdns --base" against a fake
// vault that holds no records, while the config file's lock is held. It
// returns the command's error, the config file afterward, and how many
// requests reached the vault.
func runFQDNBaseWhileLocked(t *testing.T, extra ...string) (error, string, int) {
	t.Helper()

	home := isolateXDGEnv(t)
	t.Setenv("OCFP_HOME", filepath.Join(home, "ocfp"))

	asked := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++

		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/v1/auth/token/lookup-self" {
			_, _ = w.Write([]byte(`{"data":{"policies":["root"]}}`))

			return
		}

		if r.URL.Path == "/v1/sys/mounts" {
			_, _ = w.Write([]byte(`{"data":{"secret/":{"type":"kv","options":{"version":"1"}}}}`))

			return
		}

		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":[]}`))
	}))
	t.Cleanup(server.Close)

	t.Setenv("VAULT_ADDR", server.URL)
	t.Setenv("VAULT_TOKEN", "test-token")

	configPath := filepath.Join(home, "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(fqdnLockConfig), 0o600))

	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("bloc", fqdnLockBloc)
	viper.Set("config", configPath)
	viper.Set("no_log", true)

	release, err := jobexec.LockHostConfigFile(t.Context())
	require.NoError(t, err)
	t.Cleanup(release)

	cmd := newVaultPopulateCmd()
	cmd.SilenceErrors = true
	cmd.SetArgs(append([]string{"fqdns", "--base", "x.example.org"}, extra...))

	captureStdout(t, func() { err = cmd.ExecuteContext(t.Context()) })

	held, readErr := os.ReadFile(configPath) //nolint:gosec // the test's own file
	require.NoError(t, readErr)

	return err, string(held), asked
}

func TestVaultPopulateFQDNsBaseIsRefusedWhileTheConfigIsLocked(t *testing.T) {
	err, held, _ := runFQDNBaseWhileLocked(t)

	var refusal *mgmtenv.Refusal

	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, blocenv.CodeBlocConfigBusy, refusal.Code)
	assert.Equal(t, fqdnLockConfig, held)
}

func TestVaultPopulateFQDNsBaseDryRunTakesNoConfigLock(t *testing.T) {
	err, held, asked := runFQDNBaseWhileLocked(t, "--dry-run")

	require.NoError(t, err)
	assert.Positive(t, asked, "the dry run read the vault")
	assert.Equal(t, fqdnLockConfig, held)
}
