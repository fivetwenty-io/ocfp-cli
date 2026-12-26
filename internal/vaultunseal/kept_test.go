package vaultunseal_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

const keptEnv = "lab-mgmt"

func keptAddrs(t *testing.T, home string) []string {
	t.Helper()

	got, err := vaultunseal.KeptNodes(home, keptEnv)
	require.NoError(t, err)

	return got.Addrs
}

func TestGrowNodes(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	dir := filepath.Join(home, "vault", keptEnv)

	_, err := vaultunseal.KeptNodes(home, keptEnv)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NotErrorIs(t, err, vaultunseal.ErrNodesUnreadable)

	wrote, err := vaultunseal.GrowNodes(home, keptEnv, "openbao", []string{"10.0.0.5:443", "[fd00::5]:443"})
	require.NoError(t, err)
	assert.True(t, wrote)

	b, err := os.ReadFile(filepath.Join(dir, "nodes.json"))
	require.NoError(t, err)
	assert.Regexp(t, `^\{"kit":"openbao","nodes":\["10\.0\.0\.5","fd00::5"\],"written":"[0-9T:-]+Z"\}\n$`, string(b))

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	// It only adds, and it writes nothing when there is nothing to add.
	wrote, err = vaultunseal.GrowNodes(home, keptEnv, "openbao", []string{"10.0.1.5:443"})
	require.NoError(t, err)
	assert.True(t, wrote)

	wrote, err = vaultunseal.GrowNodes(home, keptEnv, "openbao", []string{"10.0.0.5:443"})
	require.NoError(t, err)
	assert.False(t, wrote)
	assert.Equal(t, []string{"10.0.0.5:443", "[fd00::5]:443", "10.0.1.5:443"}, keptAddrs(t, home))

	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, left, 1, "a write left another file behind")

	for name, bad := range map[string][]string{"a host name": {"vault.example:443"}, "none": nil} {
		_, err = vaultunseal.GrowNodes(home, keptEnv, "openbao", bad)
		require.Error(t, err, name)
	}

	_, err = vaultunseal.GrowNodes(home, keptEnv, "dev", []string{"10.0.0.5:443"})
	require.Error(t, err)
	assert.Len(t, keptAddrs(t, home), 3)
}

// A settled run takes out what it found gone. A node that a job added while it
// ran is one that it never looked at, so that one stays.
func TestSettleNodes(t *testing.T) {
	t.Parallel()

	home := t.TempDir()

	_, err := vaultunseal.GrowNodes(home, keptEnv, "openbao", []string{"10.0.0.5:443", "10.0.9.5:443", "10.0.3.5:443"})
	require.NoError(t, err)

	wrote, err := vaultunseal.SettleNodes(home, keptEnv, "openbao", []string{"10.0.0.5:443", "10.0.1.5:443"}, []string{"10.0.9.5:443"})
	require.NoError(t, err)
	assert.True(t, wrote)
	assert.Equal(t, []string{"10.0.0.5:443", "10.0.3.5:443", "10.0.1.5:443"}, keptAddrs(t, home))
}

func TestANodeListThatCannotBeReadStays(t *testing.T) {
	t.Parallel()

	home, add := t.TempDir(), []string{"10.0.0.5:443"}
	path := filepath.Join(home, "vault", keptEnv, "nodes.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))

	_, err := vaultunseal.KeptNodes(home, keptEnv)
	require.ErrorIs(t, err, vaultunseal.ErrNodesUnreadable)

	_, err = vaultunseal.GrowNodes(home, keptEnv, "openbao", add)
	require.ErrorIs(t, err, vaultunseal.ErrNodesUnreadable)

	_, err = vaultunseal.SettleNodes(home, keptEnv, "openbao", add, nil)
	require.ErrorIs(t, err, vaultunseal.ErrNodesUnreadable)

	_, err = vaultunseal.RestoreNodes(home, keptEnv, "openbao", add)
	require.NoError(t, err)
	assert.Equal(t, add, keptAddrs(t, home))

	// A person who names every node still takes nothing out of a good list.
	_, err = vaultunseal.RestoreNodes(home, keptEnv, "openbao", []string{"10.0.1.5:443"})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.5:443", "10.0.1.5:443"}, keptAddrs(t, home))

	// Something else in its place is no list either.
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o700))

	_, err = vaultunseal.KeptNodes(home, keptEnv)
	require.ErrorIs(t, err, vaultunseal.ErrNodesUnreadable)
}

// A job and holders can write the list at the same time.
func TestGrowNodes_LosesNoneToAnotherWriter(t *testing.T) {
	t.Parallel()

	home := t.TempDir()

	var wg sync.WaitGroup

	for i := range 20 {
		wg.Go(func() {
			_, err := vaultunseal.GrowNodes(home, keptEnv, "openbao", []string{fmt.Sprintf("10.0.0.%d:443", i+1)})
			assert.NoError(t, err)
		})
	}

	wg.Wait()
	assert.Len(t, keptAddrs(t, home), 20)
}
