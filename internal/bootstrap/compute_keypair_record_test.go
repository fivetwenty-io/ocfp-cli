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

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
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
	assert.NoFileExists(t, filepath.Join(config.OcfpSSHKeyDir(bloc), "id_ed25519"), "a key that is not recorded must not be left on disk")

	// The next run makes a key pair again, and records it.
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

// registeredKeyProvider is a cloud that keeps key pairs of its own and
// already has one under the bloc's name.
type registeredKeyProvider struct {
	cpi.Provider

	compute *registeredKeyCompute
}

func (p *registeredKeyProvider) ComputeManager() cpi.ComputeManager { return p.compute }

type registeredKeyCompute struct {
	cpi.ComputeManager

	publicKey string
	changed   []string
}

func (c *registeredKeyCompute) CreateKeyPair(context.Context, *cpi.KeyPairRequest) (*cpi.KeyPair, error) {
	return nil, errDuplicateKeyPair
}

func (c *registeredKeyCompute) GetKeyPair(_ context.Context, name string) (*cpi.KeyPair, error) {
	return &cpi.KeyPair{ID: name, Name: name, PublicKey: c.publicKey}, nil
}

func (c *registeredKeyCompute) ImportKeyPair(context.Context, string, string) error {
	c.changed = append(c.changed, "import")

	return nil
}

func (c *registeredKeyCompute) DeleteKeyPair(context.Context, string) error {
	c.changed = append(c.changed, "delete")

	return nil
}

var errDuplicateKeyPair = errors.New("InvalidKeyPair.Duplicate: the key pair exists")

// makeKeyPair makes a key pair that belongs to no bloc.
func makeKeyPair(t *testing.T) (string, string) {
	t.Helper()

	file := filepath.Join(t.TempDir(), "key")
	require.NoError(t, ssh.NewKeyManager().GenerateKeyPair(file, "ed25519", 0))

	private, err := os.ReadFile(file) //nolint:gosec // the test's own file
	require.NoError(t, err)

	public, err := os.ReadFile(file + ".pub") //nolint:gosec // the test's own file
	require.NoError(t, err)

	return string(private), string(public)
}

// A cloud that takes its key from ocfp holds whatever ocfp last gave it, so
// it cannot tell a stale key on disk from the bloc's own. When the two
// differ, ocfp stops before it changes what the cloud or state.yml holds.
func TestCreateNewKeyPair_KeepsTheRecordedKeyFromAStaleFile(t *testing.T) {
	for _, provider := range []string{"pve", "gcp", "stackit"} {
		t.Run(provider, func(t *testing.T) {
			t.Setenv("OCFP_HOME", t.TempDir())

			const (
				bloc = "kp-stale-bloc"
				name = bloc + "-keypair"
			)

			recorded, registered := makeKeyPair(t)
			seedPrivateKey(t, bloc, true)
			require.NoError(t, config.SaveBlocKeys(bloc, map[string]string{name: recorded}))

			cloud := &registeredKeyCompute{publicKey: registered}
			m := newKeyRecordManager(t, bloc, recorded)
			m.options.Provider = provider
			m.provider = &registeredKeyProvider{compute: cloud}

			err := m.createNewKeyPair(t.Context(), name)
			require.ErrorContains(t, err, config.OcfpSSHKeyDir(bloc))
			assert.NotContains(t, err.Error(), "PRIVATE KEY")
			assert.Empty(t, cloud.changed, "the cloud's key pair must stay as it was")

			keys, err := config.GetBlocKeys(bloc)
			require.NoError(t, err)
			assert.Equal(t, recorded, keys[name], "the recorded key must stay")
		})
	}
}

// A cloud that makes the key pair itself proves which private key is the
// bloc's, so the key on disk replaces an older recorded one only when it is
// the registered one.
func TestCreateNewKeyPair_RecordsOnlyTheRegisteredKey(t *testing.T) {
	const (
		bloc = "kp-registered-bloc"
		name = bloc + "-keypair"
	)

	setup := func(t *testing.T) (*Manager, *registeredKeyCompute, string, string, string) {
		t.Helper()
		t.Setenv("OCFP_HOME", t.TempDir())

		recorded, recordedPublic := makeKeyPair(t)
		onDisk, onDiskPublic := seedPrivateKey(t, bloc, true)
		require.NoError(t, config.SaveBlocKeys(bloc, map[string]string{name: recorded}))

		cloud := &registeredKeyCompute{publicKey: recordedPublic}
		m := newKeyRecordManager(t, bloc, recorded)
		m.options.Provider = "aws"
		m.provider = &registeredKeyProvider{compute: cloud}

		return m, cloud, recorded, string(onDisk), string(onDiskPublic)
	}

	t.Run("registered", func(t *testing.T) {
		m, cloud, _, onDisk, onDiskPublic := setup(t)

		// The cloud may name the key otherwise than the file does.
		fields := strings.Fields(onDiskPublic)
		cloud.publicKey = fields[0] + " " + fields[1] + " " + name

		require.NoError(t, m.createNewKeyPair(t.Context(), name))

		keys, err := config.GetBlocKeys(bloc)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(onDisk), strings.TrimSpace(keys[name]))
	})

	for what, public := range map[string]string{"another key": "", "no key told": "none"} {
		t.Run(what, func(t *testing.T) {
			m, cloud, recorded, _, _ := setup(t)
			if public == "none" {
				cloud.publicKey = ""
			}

			require.ErrorContains(t, m.createNewKeyPair(t.Context(), name), config.OcfpSSHKeyDir(bloc))

			keys, err := config.GetBlocKeys(bloc)
			require.NoError(t, err)
			assert.Equal(t, recorded, keys[name], "the recorded key must stay")
		})
	}
}
