package commands

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// targetsAt lists the names of the targets in ~/.saferc at url.
func targetsAt(t *testing.T, url string) []string {
	t.Helper()

	rc, err := readFakeSafeRC()
	require.NoError(t, err)

	var names []string

	for name, v := range rc.Vaults {
		if strings.TrimRight(v.URL, "/") == url {
			names = append(names, name)
		}
	}

	slices.Sort(names)

	return names
}

// Genesis refuses every command while two safe targets share a URL. Once
// the bloc's own target holds the running vault's token, the target safe
// local registered adds nothing, so a vault command leaves the bloc's own
// target alone on the vault's URL, whichever way the vault started.
func TestInceptionStartLeavesOneTargetOnTheVaultsURL(t *testing.T) {
	starts := map[string]struct {
		saved bool
		start func(*safeTargetHarness, *testing.T) error
	}{
		"a fresh vault": {start: func(h *safeTargetHarness, t *testing.T) error { return h.startFreshVault(t, false) }},
		"vault inception's restart": {saved: true, start: func(h *safeTargetHarness, t *testing.T) error {
			return h.startFreshVault(t, false)
		}},
		"vault start's restart": {saved: true, start: (*safeTargetHarness).startVaultInPlace},
	}

	for name, tc := range starts {
		t.Run(name, func(t *testing.T) {
			h := newSafeTargetHarness(t, "ops")
			if tc.saved {
				h.writeSavedVault(t)
			}

			require.NoError(t, withLockedInceptionPaths(h.bloc, false, nil, func(map[string]string) error {
				return tc.start(h, t)
			}))
			require.FileExists(t, h.started, "safe local must have run")

			assert.Equal(t, []string{h.paths["vaultName"]}, targetsAt(t, h.url()))

			rc, err := readFakeSafeRC()
			require.NoError(t, err)
			require.Contains(t, rc.Vaults, h.paths["vaultName"])
			assert.NotEmpty(t, rc.Vaults[h.paths["vaultName"]].Token, "the bloc's own target holds the vault's token")
			assert.Equal(t, "ops", rc.Current, "the operator's selection stays")

			if !tc.saved {
				data, err := os.ReadFile(h.paths["rootKeyFile"])
				require.NoError(t, err)
				assert.NotEmpty(t, strings.TrimSpace(string(data)), "a new vault's root token is saved first")
			}

			assert.Empty(t, safeSelectsOrUnpinned(readFakeSafeCalls(t, h.safeLog), h.paths["vaultName"]))
		})
	}
}

// A target safe local registered stays while it holds a token the bloc's
// own target lacks, since it may hold the only copy.
func TestInceptionStartKeepsALocalTargetWithADifferentToken(t *testing.T) {
	h := newSafeTargetHarness(t, "ops")
	h.writeSavedVault(t)

	require.NoError(t, h.startVaultInPlace(t))

	rc, err := readFakeSafeRC()
	require.NoError(t, err)

	rc.Vaults[h.paths["safeLocalName"]] = &fakeSafeVault{URL: h.url(), Token: "s.ANOTHER-TOKEN"}
	require.NoError(t, writeFakeSafeRCFile(rc))

	dropRedundantLocalTarget(t.Context(), h.paths, zap.NewNop().Sugar())
	assert.Equal(t, []string{h.paths["vaultName"], h.paths["safeLocalName"]}, targetsAt(t, h.url()))
}

// A vault an older ocfp started still has both targets, and a vault
// command that finds it running, or fails part way, changes nothing else,
// so the lock leaves the one target in every case.
func TestInceptionLockLeavesOneTargetOnARunningVault(t *testing.T) {
	for name, fnErr := range map[string]error{"the command succeeds": nil, "the command fails": errors.New("failed")} {
		t.Run(name, func(t *testing.T) {
			h := newSafeTargetHarness(t, "ops")

			rc, err := readFakeSafeRC()
			require.NoError(t, err)

			rc.Vaults[h.paths["vaultName"]] = &fakeSafeVault{URL: h.url(), Token: "s.RUNNING-VAULT"}
			rc.Vaults[h.paths["safeLocalName"]] = &fakeSafeVault{URL: h.url() + "/", Token: "s.RUNNING-VAULT"}
			require.NoError(t, writeFakeSafeRCFile(rc))
			h.useVaultOps(t, nil)

			err = withLockedInceptionPaths(h.bloc, false, nil, func(map[string]string) error { return fnErr })
			require.ErrorIs(t, err, fnErr)

			assert.Equal(t, []string{h.paths["vaultName"]}, targetsAt(t, h.url()))
			assert.Empty(t, safeSelectsOrUnpinned(readFakeSafeCalls(t, h.safeLog), h.paths["vaultName"]))
		})
	}
}

// The host's BOSH inventory reaches every director through Genesis, so it
// leaves one target at an inception vault's URL before Genesis runs.
func TestHostInventoryLeavesOneTargetFirst(t *testing.T) {
	h := newSafeTargetHarness(t, "ops")

	rc, err := readFakeSafeRC()
	require.NoError(t, err)

	rc.Vaults[h.paths["vaultName"]] = &fakeSafeVault{URL: h.url(), Token: "s.RUNNING-VAULT"}
	rc.Vaults[h.paths["safeLocalName"]] = &fakeSafeVault{URL: h.url(), Token: "s.RUNNING-VAULT"}
	require.NoError(t, writeFakeSafeRCFile(rc))

	bin := filepath.Join(os.Getenv("HOME"), "bin")
	writeFakeExecutable(t, bin, "genesis", "exit 1\n")
	t.Setenv("DEPLOYMENTS_DIR", t.TempDir())
	t.Setenv("OCFP_BLOC", "ops")

	_, err = hostInventory(t.Context(), nil)
	require.NoError(t, err)

	assert.Equal(t, []string{h.paths["vaultName"]}, targetsAt(t, h.url()))
	assert.Empty(t, safeSelectsOrUnpinned(readFakeSafeCalls(t, h.safeLog), h.paths["vaultName"]))
}
