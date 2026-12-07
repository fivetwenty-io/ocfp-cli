package vault

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The address of a bloc's vault follows the same order as its client, so
// a fresh bloc names its inception vault and a bloc with only a mgmt
// target names that.
func TestBlocVaultAddress_FollowsTheBlocsTargets(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)

	addr, err := BlocVaultAddress("ocfp-lab-drgao")
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:18755", addr)

	addr, err = BlocVaultAddress("ocfp-lab-krutten")
	require.NoError(t, err)
	assert.Equal(t, "https://10.64.70.12:8200", addr)

	_, err = BlocVaultAddress("")
	require.ErrorIs(t, err, ErrNoBlocForVaultTarget)
}

// safe's current target is what Genesis uses for a repository that names
// no secrets provider of its own.
func TestCurrentSafeTargetAddress_ReadsTheCurrentTarget(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)

	addr, err := CurrentSafeTargetAddress()
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:18889", addr)
}
