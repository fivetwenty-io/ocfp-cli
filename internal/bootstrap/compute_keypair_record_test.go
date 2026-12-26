package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

var errNoKeyPairStore = errors.New("no keypair store")

// localKeyProvider is a cloud without a keypair store, which takes the
// public half of a key pair that ocfp makes itself.
type localKeyProvider struct{ cpi.Provider }

func (p *localKeyProvider) ComputeManager() cpi.ComputeManager { return &localKeyCompute{} }

type localKeyCompute struct{ cpi.ComputeManager }

func (c *localKeyCompute) GetKeyPair(context.Context, string) (*cpi.KeyPair, error) {
	return nil, errNoKeyPairStore
}

func (c *localKeyCompute) ImportKeyPair(context.Context, string, string) error { return nil }

// newKeyRecordManager is a Manager on a home of its own, whose config holds
// the key that state.yml held when it loaded.
func newKeyRecordManager(t *testing.T, bloc, loaded string) *Manager {
	t.Helper()

	sm, err := state.NewManager(t.TempDir())
	require.NoError(t, err)

	_, err = sm.Load(bloc)
	require.NoError(t, err)

	cfg := &config.Config{Name: bloc}
	if loaded != "" {
		cfg.Keys = map[string]string{bloc + "-keypair": loaded}
	}

	return NewManager(cfg, &localKeyProvider{}, sm, &Options{BlocName: bloc, Provider: "pve"})
}

// A run that makes a new key pair but cannot record its private key leaves
// the bloc's old key in state.yml, and the next load of the config puts that
// old key over the new one. So the step fails, and it leaves the key pair
// out of the bootstrap state, so that the next run comes back to it.
func TestCreateNewKeyPair_FailsWhenTheKeyCannotBeRecorded(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCFP_HOME", home)

	const (
		bloc = "kp-record-bloc"
		name = bloc + "-keypair"
	)

	require.NoError(t, config.SaveBlocKeys(bloc, map[string]string{name: "the old key"}))

	stateFile := filepath.Join(home, "state.yml")
	require.NoError(t, os.Rename(stateFile, stateFile+".aside"))
	require.NoError(t, os.Mkdir(stateFile, 0o700))

	m := newKeyRecordManager(t, bloc, "the old key")

	err := m.createNewKeyPair(t.Context(), name)
	require.ErrorContains(t, err, "state.yml")

	res, _ := m.stateManager.GetResource(state.ResourceTypeKeyPair, name)
	assert.Nil(t, res, "a key pair whose key is not recorded must not count as made")

	// The next run finds the new key on disk and the old one in state.yml.
	require.NoError(t, os.Remove(stateFile))
	require.NoError(t, os.Rename(stateFile+".aside", stateFile))

	m = newKeyRecordManager(t, bloc, "the old key")
	require.NoError(t, m.createNewKeyPair(t.Context(), name))

	onDisk, err := os.ReadFile(filepath.Join(config.OcfpSSHKeyDir(bloc), "id_ed25519"))
	require.NoError(t, err)

	keys, err := config.GetBlocKeys(bloc)
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSpace(string(onDisk)), strings.TrimSpace(keys[name]), "state.yml must hold the key that is on disk")
}

// A key that ocfp finds on disk and has no record of is the operator's, and
// ocfp does not copy it into state.yml.
func TestCreateNewKeyPair_LeavesAnUnrecordedKeyOutOfState(t *testing.T) {
	t.Setenv("OCFP_HOME", t.TempDir())

	const bloc = "kp-unrecorded-bloc"

	seedPrivateKey(t, bloc, true)

	m := newKeyRecordManager(t, bloc, "")
	require.NoError(t, m.createNewKeyPair(t.Context(), bloc+"-keypair"))

	keys, err := config.GetBlocKeys(bloc)
	require.NoError(t, err)
	assert.Empty(t, keys)
}
