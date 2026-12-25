package bootstrap

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// newKeypairTestManager builds a Manager with its own bloc name so each test
// gets an isolated $OCFP_HOME/<bloc>/ssh directory.
func newKeypairTestManager(t *testing.T, blocName, provider string) *Manager {
	t.Helper()

	sm, err := state.NewManager(t.TempDir())
	require.NoError(t, err)

	_, err = sm.Load(blocName)
	require.NoError(t, err)

	return NewManager(&config.Config{}, nil, sm, &Options{BlocName: blocName, Provider: provider})
}

// seedPrivateKey generates a real ed25519 OpenSSH key pair and installs the
// requested halves into the bloc's ssh dir, returning their contents.
func seedPrivateKey(t *testing.T, blocName string, withPub bool) (privateKey, publicKey []byte) {
	t.Helper()

	tmpKey := filepath.Join(t.TempDir(), "seed")
	require.NoError(t, ssh.NewKeyManager().GenerateKeyPair(tmpKey, "ed25519", 0))

	privateKey, err := os.ReadFile(tmpKey)
	require.NoError(t, err)
	publicKey, err = os.ReadFile(tmpKey + ".pub")
	require.NoError(t, err)

	keyDir := config.OcfpSSHKeyDir(blocName)
	// OCFP_HOME is shared package-wide (TestMain), so wipe any halves left by
	// a previous -count repeat — a stale .pub would mask the freshly seeded key.
	require.NoError(t, os.RemoveAll(keyDir))
	require.NoError(t, os.MkdirAll(keyDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(keyDir, "id_ed25519"), privateKey, 0o600))

	if withPub {
		require.NoError(t, os.WriteFile(filepath.Join(keyDir, "id_ed25519.pub"), publicKey, 0o600))
	}

	return privateKey, publicKey
}

// TestGenerateLocalSSHKeyPair_ReusesExistingPair proves that an on-disk pair
// is returned verbatim instead of being regenerated.
func TestGenerateLocalSSHKeyPair_ReusesExistingPair(t *testing.T) {
	t.Parallel()

	m := newKeypairTestManager(t, "kp-reuse-bloc", "pve")
	wantPriv, wantPub := seedPrivateKey(t, "kp-reuse-bloc", true)

	gotPriv, gotPub, wasRead, err := m.generateLocalSSHKeyPair()
	require.NoError(t, err)
	assert.True(t, wasRead, "existing pair must be read, not regenerated")
	assert.Equal(t, string(wantPriv), string(gotPriv))
	assert.Equal(t, string(wantPub), string(gotPub))
}

// TestGenerateLocalSSHKeyPair_DerivesMissingPub proves that a private key
// without its .pub sidecar (older releases never wrote one) is reused with
// the public half derived and persisted — not rotated.
func TestGenerateLocalSSHKeyPair_DerivesMissingPub(t *testing.T) {
	t.Parallel()

	m := newKeypairTestManager(t, "kp-derive-bloc", "pve")
	wantPriv, wantPub := seedPrivateKey(t, "kp-derive-bloc", false)

	gotPriv, gotPub, wasRead, err := m.generateLocalSSHKeyPair()
	require.NoError(t, err)
	assert.True(t, wasRead, "private key on disk must be reused even without .pub")
	assert.Equal(t, string(wantPriv), string(gotPriv))
	assert.Equal(t, string(wantPub), string(gotPub), "derived public key must match the original")

	persisted, err := os.ReadFile(filepath.Join(config.OcfpSSHKeyDir("kp-derive-bloc"), "id_ed25519.pub"))
	require.NoError(t, err, "derived .pub must be written back for future runs")
	assert.Equal(t, string(wantPub), string(persisted))
}

// TestVerifyExistingKeypair_LocalProviderSkipsCloudLookup proves that for
// providers without a server-side keypair store the local private key is
// authoritative: state + local file ⇒ skip, no cloud call (provider is nil).
func TestVerifyExistingKeypair_LocalProviderSkipsCloudLookup(t *testing.T) {
	t.Parallel()

	m := newKeypairTestManager(t, "kp-skip-bloc", "pve")
	seedPrivateKey(t, "kp-skip-bloc", true)

	shouldSkip, err := m.verifyExistingKeypair(t.Context(), "kp-skip-bloc-keypair")
	require.NoError(t, err)
	assert.True(t, shouldSkip, "keypair in state with local key must not be recreated")
}

// TestVerifyExistingKeypair_LocalProviderMissingKeyRecreates proves the stale
// path still recreates when the private key file is gone.
func TestVerifyExistingKeypair_LocalProviderMissingKeyRecreates(t *testing.T) {
	t.Parallel()

	m := newKeypairTestManager(t, "kp-missing-bloc", "pve")

	require.NoError(t, m.stateManager.AddResource(&state.Resource{
		ID:       "kp-missing-bloc-keypair",
		Type:     state.ResourceTypeKeyPair,
		Name:     "kp-missing-bloc-keypair",
		Provider: "pve",
	}))

	shouldSkip, err := m.verifyExistingKeypair(t.Context(), "kp-missing-bloc-keypair")
	require.NoError(t, err)
	assert.False(t, shouldSkip, "missing private key must trigger recreation")

	res, _ := m.stateManager.GetResource(state.ResourceTypeKeyPair, "kp-missing-bloc-keypair")
	assert.Nil(t, res, "stale state entry must be removed")
}

// TestSavePrivateKey_ReplacesBothHalvesWhole proves that a save puts each
// half in place whole. A reader that opened a half before the save still
// reads all of the old one, so no reader finds a half that is empty or cut
// short, and neither does a run that follows an interrupted save.
func TestSavePrivateKey_ReplacesBothHalvesWhole(t *testing.T) {
	t.Parallel()

	const bloc = "kp-replace-bloc"

	m := newKeypairTestManager(t, bloc, "pve")
	oldPriv, oldPub := seedPrivateKey(t, bloc, true)
	keyFile := filepath.Join(config.OcfpSSHKeyDir(bloc), "id_ed25519")

	openPriv, err := os.Open(keyFile)
	require.NoError(t, err)

	defer func() { _ = openPriv.Close() }()

	openPub, err := os.Open(keyFile + ".pub")
	require.NoError(t, err)

	defer func() { _ = openPub.Close() }()

	tmpKey := filepath.Join(t.TempDir(), "new")
	require.NoError(t, ssh.NewKeyManager().GenerateKeyPair(tmpKey, "ed25519", 0))

	newPriv, err := os.ReadFile(tmpKey)
	require.NoError(t, err)
	newPub, err := os.ReadFile(tmpKey + ".pub")
	require.NoError(t, err)

	require.NoError(t, m.savePrivateKey(string(newPriv), string(newPub)))

	gotPriv, err := io.ReadAll(openPriv)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(oldPriv, gotPriv), "a reader of the old private key must still read all of it")

	gotPub, err := io.ReadAll(openPub)
	require.NoError(t, err)
	assert.Equal(t, string(oldPub), string(gotPub))

	savedPriv, savedPub, wasRead, err := m.generateLocalSSHKeyPair()
	require.NoError(t, err)
	assert.True(t, wasRead)
	assert.True(t, bytes.Equal(newPriv, savedPriv), "the saved private key must be the new one, byte for byte")
	assert.Equal(t, strings.TrimSpace(string(newPub)), strings.TrimSpace(string(savedPub)))

	info, err := os.Stat(keyFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}
