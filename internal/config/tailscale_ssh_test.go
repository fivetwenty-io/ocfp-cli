package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tailscale.ssh is unset unless the file says true or false, and unset means
// on. A value of any other type stops the load, so it can't turn SSH off or
// leave it on by accident.
func TestLoadBlocFromFile_TailscaleSSH(t *testing.T) {
	t.Parallel()

	load := func(t *testing.T, line string) (*Config, error) {
		t.Helper()

		path := filepath.Join(t.TempDir(), "config.yml")
		body := "blocs:\n  lab:\n    provider: pve\n    username: u@pam\n    password: x\n    tailscale:\n      enabled: true\n" + line
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

		return LoadBlocFromFile(path, "lab")
	}

	for name, tc := range map[string]struct {
		line string
		want *bool
	}{
		"unset": {"", nil},
		"null":  {"      ssh: null\n", nil},
		"true":  {"      ssh: true\n", boolPtr(true)},
		"false": {"      ssh: false\n", boolPtr(false)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg, err := load(t, tc.line)
			require.NoError(t, err)
			require.NotNil(t, cfg.Tailscale)
			assert.Equal(t, tc.want, cfg.Tailscale.SSH)
		})
	}

	for _, value := range []string{`"false"`, "no", "off", "0", "[]"} {
		t.Run("wrong type "+value, func(t *testing.T) {
			t.Parallel()

			_, err := load(t, "      ssh: "+value+"\n")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "of type bool")
		})
	}
}
