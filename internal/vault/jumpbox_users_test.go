package vault

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// Populating the mgmt environment of a bloc that still lists jumpbox users
// writes none of them, and leaves a list that is already in vault as it is.
func TestStackitEnvironmentLeavesJumpboxUsersAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))

	const usersPath = "secret/config/test-bloc/mgmt/jumpbox/users"

	users := map[string]string{"alice": "ssh-ed25519 AAAAexample alice@example.com"}

	for _, stored := range []map[string]any{nil, {"bob": "ssh-ed25519 AAAAstored bob@example.com"}} {
		safe := newMockSafe()
		if stored != nil {
			require.NoError(t, safe.SetMultiple(usersPath, stored))
		}

		cfg := &config.Config{
			Name:     "test-bloc",
			Provider: "stackit",
			Region:   "eu01",
			Users:    users,
			Jumpbox:  config.Jumpbox{Users: users},
		}

		provider := NewStackitVaultProvider(cfg, safe, "test-bloc")
		require.NoError(t, provider.configureEnvironmentComponents(MgmtEnvType))

		policies, err := safe.GetAll("secret/config/test-bloc/mgmt/policies")
		require.NoError(t, err)
		require.NotEmpty(t, policies, "the rest of the environment is written")

		got, err := safe.GetAll(usersPath)
		require.NoError(t, err)
		assert.Equal(t, stored, got)
	}
}
