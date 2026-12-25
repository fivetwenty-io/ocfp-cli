package vault

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// twoBlocSaferc writes a ~/.saferc holding two blocs' inception targets plus
// mgmt targets, with the global current pointer aimed at the *other* bloc —
// the exact shape produced when several bootstraps run concurrently. drhu has
// BOTH its inception and mgmt targets, the post-migration shape in which the
// frozen inception vault is still listed in ~/.saferc.
func twoBlocSaferc(t *testing.T) {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	// The migration record lives in ocfp's state directory, which must sit
	// under the test's HOME and never in the developer's own.
	t.Setenv("OCFP_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")

	body := `version: 1
current: ocfp-lab-drhu-inception
vaults:
  ocfp-lab-drgao-inception:
    url: http://127.0.0.1:18755
    token: drgao-token
    skip_verify: true
  ocfp-lab-drhu-inception:
    url: http://127.0.0.1:18889
    token: drhu-token
    skip_verify: true
  ocfp-lab-drhu-mgmt:
    url: https://10.64.60.12:8200
    token: drhu-mgmt-token
  ocfp-lab-krutten-mgmt:
    url: https://10.64.70.12:8200
    token: krutten-mgmt-token
`

	err := os.WriteFile(filepath.Join(home, ".saferc"), []byte(body), 0o600)
	require.NoError(t, err)
}

// clearVaultEnv removes the ambient vault env so a test exercises the .saferc
// path rather than whatever the developer's shell exports.
func clearVaultEnv(t *testing.T) {
	t.Helper()

	for _, key := range []string{"VAULT_ADDR", "VAULT_TOKEN", "VAULT_NAMESPACE", "VAULT_SKIP_VERIFY"} {
		t.Setenv(key, "")
	}
}

func TestReadSafeConfigTarget_ByNameIgnoresCurrent(t *testing.T) {
	twoBlocSaferc(t)

	addr, token, skip, err := readSafeConfigTarget("ocfp-lab-drgao-inception")
	require.NoError(t, err)

	assert.Equal(t, "http://127.0.0.1:18755", addr)
	assert.Equal(t, "drgao-token", token)
	assert.True(t, skip)
}

func TestReadSafeConfigTarget_UnknownTargetErrors(t *testing.T) {
	twoBlocSaferc(t)

	_, _, _, err := readSafeConfigTarget("ocfp-lab-dbell-inception")
	require.Error(t, err)
}

// TestResolveBlocVaultConfig_IgnoresGlobalCurrentTarget is the regression guard
// for the second cross-bloc corruption path: `safe` keeps one global current
// target, so a bloc that resolves its vault from it writes into whichever
// sibling happened to run last.
func TestResolveBlocVaultConfig_IgnoresGlobalCurrentTarget(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)

	cfg, err := resolveBlocVaultConfig("ocfp-lab-drgao")
	require.NoError(t, err)

	assert.Equal(t, "http://127.0.0.1:18755", cfg.Address, "must use this bloc's own target")
	assert.Equal(t, "drgao-token", cfg.Token)
	assert.NotEqual(t, "drhu-token", cfg.Token, "must not inherit the global current target")
}

func TestResolveBlocVaultConfig_PrefersExplicitEnv(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)
	t.Setenv("VAULT_ADDR", "http://127.0.0.1:19999")
	t.Setenv("VAULT_TOKEN", "explicit-token")

	cfg, err := resolveBlocVaultConfig("ocfp-lab-drgao")
	require.NoError(t, err)

	assert.Equal(t, "http://127.0.0.1:19999", cfg.Address)
	assert.Equal(t, "explicit-token", cfg.Token)
}

// When the inception target is gone, as decommissioning a workstation's
// inception vault leaves it, the bloc's secrets live in <bloc>-mgmt, so
// that is the fallback, still by name.
func TestResolveBlocVaultConfig_FallsBackToMgmtTarget(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)

	cfg, err := resolveBlocVaultConfig("ocfp-lab-krutten")
	require.NoError(t, err)

	assert.Equal(t, "https://10.64.70.12:8200", cfg.Address)
	assert.Equal(t, "krutten-mgmt-token", cfg.Token)
}

// A fresh bloc has only its inception target, and that vault holds the
// bloc's secrets.
func TestResolveBlocVaultConfig_FreshBlocResolvesInception(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)

	cfg, err := resolveBlocVaultConfig("ocfp-lab-drgao")
	require.NoError(t, err)

	assert.Equal(t, "http://127.0.0.1:18755", cfg.Address)
	assert.Equal(t, "drgao-token", cfg.Token)
}

// Deploying the bloc's mgmt vault registers its <bloc>-mgmt target long
// before any secret moves into it. Until `ocfp vault migrate` records the
// move, the inception vault still owns the bloc's secrets and must win, or
// every read lands in the new, empty vault.
func TestResolveBlocVaultConfig_UnmigratedBlocKeepsInception(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)

	cfg, err := resolveBlocVaultConfig("ocfp-lab-drhu")
	require.NoError(t, err)

	assert.Equal(t, "http://127.0.0.1:18889", cfg.Address, "the unmigrated bloc's inception vault must win")
	assert.Equal(t, "drhu-token", cfg.Token)
	assert.NotEqual(t, "drhu-mgmt-token", cfg.Token, "must not read the mgmt vault before migration")
}

// TestResolveBlocVaultConfig_MigratedBlocResolvesMgmt guards the
// post-migration shape: a frozen inception vault often stays listed in
// ~/.saferc, but once the migration is recorded the bloc's secrets live in
// the mgmt vault, so mgmt must win.
func TestResolveBlocVaultConfig_MigratedBlocResolvesMgmt(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)
	require.NoError(t, RecordBlocVaultMigrated("ocfp-lab-drhu"))

	cfg, err := resolveBlocVaultConfig("ocfp-lab-drhu")
	require.NoError(t, err)

	assert.Equal(t, "https://10.64.60.12:8200", cfg.Address, "mgmt target must win over the frozen inception target")
	assert.Equal(t, "drhu-mgmt-token", cfg.Token)
	assert.NotEqual(t, "drhu-token", cfg.Token, "must not resolve the frozen inception vault")
}

// A client knows whether it reads the bloc's inception vault from its own
// address, and not from the migration record.
func TestClient_ReadsInceptionOf(t *testing.T) {
	const bloc = "ocfp-lab-drhu"

	for name, c := range map[string]struct {
		bloc  string
		setup func(t *testing.T)
		want  bool
	}{
		"before the migration": {bloc: bloc, want: true},
		"after the migration": {bloc: bloc, setup: func(t *testing.T) {
			t.Helper()
			require.NoError(t, RecordBlocVaultMigrated(bloc))
		}},
		"no record, and the inception target gone": {bloc: "ocfp-lab-krutten"},
		"the host pins the mgmt vault": {bloc: bloc, setup: func(t *testing.T) {
			t.Helper()
			t.Setenv("VAULT_ADDR", "https://10.64.60.12:8200")
			t.Setenv("VAULT_TOKEN", "pinned-token")
		}},
		"the host pins the inception vault": {bloc: bloc, want: true, setup: func(t *testing.T) {
			t.Helper()
			t.Setenv("VAULT_ADDR", "http://127.0.0.1:18889/")
			t.Setenv("VAULT_TOKEN", "pinned-token")
		}},
		"both targets name one vault": {bloc: bloc, setup: func(t *testing.T) {
			t.Helper()

			path := filepath.Join(os.Getenv("HOME"), ".saferc")
			body, err := os.ReadFile(path) //nolint:gosec // the test's own file
			require.NoError(t, err)

			both := strings.ReplaceAll(string(body), "http://127.0.0.1:18889", "https://10.64.60.12:8200")
			require.NoError(t, os.WriteFile(path, []byte(both), 0o600))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			twoBlocSaferc(t)
			clearVaultEnv(t)

			if c.setup != nil {
				c.setup(t)
			}

			client, err := NewClientForBloc(c.bloc)
			require.NoError(t, err)
			assert.Equal(t, c.want, client.ReadsInceptionOf(c.bloc))
		})
	}

	twoBlocSaferc(t)
	clearVaultEnv(t)

	client, err := NewClientForBloc(bloc)
	require.NoError(t, err)
	assert.False(t, client.ReadsInceptionOf("ocfp-lab-drgao"), "another bloc's inception vault")
	assert.False(t, client.ReadsInceptionOf(""))

	require.NoError(t, os.Remove(filepath.Join(os.Getenv("HOME"), ".saferc")))
	assert.False(t, client.ReadsInceptionOf(bloc), "no safe targets to compare with")
}

// The record is per bloc: one bloc's migration never moves a sibling.
func TestBlocSafeTargetNames_MigrationIsPerBloc(t *testing.T) {
	twoBlocSaferc(t)

	assert.False(t, BlocVaultMigrated("ocfp-lab-drhu"))
	assert.Equal(t, []string{"ocfp-lab-drhu-inception", "ocfp-lab-drhu-mgmt"}, BlocSafeTargetNames("ocfp-lab-drhu"))

	require.NoError(t, RecordBlocVaultMigrated("ocfp-lab-drhu"))

	assert.True(t, BlocVaultMigrated("ocfp-lab-drhu"))
	assert.Equal(t, []string{"ocfp-lab-drhu-mgmt", "ocfp-lab-drhu-inception"}, BlocSafeTargetNames("ocfp-lab-drhu"))
	assert.False(t, BlocVaultMigrated("ocfp-lab-drgao"), "a sibling must not inherit the record")
	assert.Equal(t, []string{"ocfp-lab-drgao-inception", "ocfp-lab-drgao-mgmt"}, BlocSafeTargetNames("ocfp-lab-drgao"))
}

// A bloc name that is empty or tries to leave the state directory records
// nothing.
func TestRecordBlocVaultMigrated_RefusesBadBlocNames(t *testing.T) {
	twoBlocSaferc(t)

	for _, name := range []string{"", ".", "..", "../x", "a/b"} {
		require.ErrorIs(t, RecordBlocVaultMigrated(name), ErrInvalidBlocName, name)
		assert.False(t, BlocVaultMigrated(name), name)
	}
}

// A bloc with no target of its own must end up token-less — so the client
// fails with ErrTokenAuthRequiresVaultToken and the operator is told to set
// VAULT_ADDR/VAULT_TOKEN — rather than silently borrowing a sibling's vault.
func TestResolveBlocVaultConfig_UnknownBlocGetsNoForeignCredentials(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)

	cfg, err := resolveBlocVaultConfig("ocfp-lab-dbell")
	require.NoError(t, err)

	assert.Empty(t, cfg.Token, "must not inherit any sibling's token")
	assert.Equal(t, "https://127.0.0.1:8200", cfg.Address)

	_, clientErr := NewClient(cfg)
	require.ErrorIs(t, clientErr, ErrTokenAuthRequiresVaultToken)
}

func TestResolveBlocVaultConfig_EmptyBlocErrors(t *testing.T) {
	twoBlocSaferc(t)
	clearVaultEnv(t)

	_, err := resolveBlocVaultConfig("")
	require.Error(t, err)
}
