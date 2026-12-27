package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A bloc that still lists jumpbox users loads, and loading it says once that
// the list is not used and where the users are set instead. The old top-level
// field gets the same answer, and neither one is copied into the other.
func TestLoadBlocFromFile_WarnsThatJumpboxUsersAreNotUsed(t *testing.T) {
	const jumpboxUsers = "jumpbox:\n  users:\n    alice: github/alice-remote\n"

	const topLevelUsers = "users:\n  bob: github/bob-remote\n"

	tests := []struct {
		name   string
		extra  string
		fields []string
	}{
		{"jumpbox users", jumpboxUsers, []string{"jumpbox.users"}},
		{"top-level users", topLevelUsers, []string{"users"}},
		{"both", jumpboxUsers + topLevelUsers, []string{"jumpbox.users", "users"}},
		{"neither", "", nil},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			isolateLoadHome(t)

			path := writeLoadConfig(t, "name: jumpers\nprovider: pve\n"+fakePVEAuth+test.extra)

			var (
				cfg *Config
				err error
			)

			stderr := captureStderr(t, func() {
				cfg, err = LoadBlocFromFile(path, "jumpers")
			})
			require.NoError(t, err)

			if test.fields == nil {
				assert.NotContains(t, stderr, "users")

				return
			}

			for _, field := range test.fields {
				assert.Contains(t, stderr, "WARNING: bloc jumpers: "+field+" is no longer used")
			}

			assert.Contains(t, stderr, "params.users")
			assert.NotContains(t, stderr, "move entries")
			assert.NotContains(t, stderr, "-remote", "the warning never repeats an entry")

			if test.extra == topLevelUsers {
				assert.Empty(t, cfg.Jumpbox.Users, "top-level users are not copied")
			}
		})
	}
}
