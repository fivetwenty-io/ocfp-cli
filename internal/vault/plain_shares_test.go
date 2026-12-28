package vault

import (
	"errors"
	"slices"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

func TestMgmtSecretsBaseFollowsTheBlocAndItsSecretsBackend(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ bloc, backend, want string }{
		{"ocfp-lab-wayne", "", "secret/ocfp/lab/wayne/mgmt/openbao"},
		{"ocfp-lab-wayne", "openbao", "secret/ocfp/lab/wayne/mgmt/openbao"},
		{"mybloc", "vault", "secret/mybloc/mgmt/vault"},
		{"", "vault", ""},
	} {
		m := newTargetTestManager(tc.bloc)
		m.config = &config.Config{SecretsBackend: tc.backend} //nolint:exhaustruct // only the backend matters

		if got := m.mgmtSecretsBase(); got != tc.want {
			t.Errorf("the base for bloc %q on %q = %q, want %q", tc.bloc, tc.backend, got, tc.want)
		}
	}

	if got := newTargetTestManager("mybloc").mgmtSecretsBase(); got != "secret/mybloc/mgmt/openbao" {
		t.Errorf("the base with no config = %q", got)
	}
}

// Another env's vault may keep its shares in this one, and those have to
// move, so only the vault's own are left out, with those of the vaults
// before it.
func TestWithoutPlainSharesLeavesOutOnlyTheVaultsOwnShares(t *testing.T) {
	t.Parallel()

	const (
		base = "secret/lab/mgmt/openbao"
		own  = base + "/vault/seal/keys"

		retired = base + "/vault/seal/retired/20270104T101500Z"
	)

	src := newMemKV(map[string]map[string]any{
		own:                          {"key1": "left out"},
		own + "/under":               {"k": "v"},
		base + "/vault/seal/handoff": {"share1": "sealed"},
		"secret/other/mgmt/openbao/vault/seal/keys": {"key1": "another vault's"},
		"secret/vault/seal/keys":                    {"key1": "an older kit's"},
		retired + "/keys":                           {"key1": "an earlier vault's"},
		retired + "/handoff":                        {"share1": "sealed"},
	})

	// The paths are never read, so a vault that denies them stops nothing.
	src.readErr[own] = true
	src.readErr[retired+"/keys"] = true
	empty := newMemKV(map[string]map[string]any{})

	got, err := CompareTrees(t.Context(), WithoutPlainShares(src, base), empty, "secret", nil)
	must(t, err)

	want := []string{
		base + "/vault/seal/handoff:share1",
		own + "/under:k",
		"secret/other/mgmt/openbao/vault/seal/keys:key1",
		"secret/vault/seal/keys:key1",
	}
	if !slices.Equal(got.Missing, want) {
		t.Errorf("missing = %v, want %v", got.Missing, want)
	}

	_, err = CopyKey(WithoutPlainShares(src, base), empty, "/"+own+"/", "key1", true)
	if !errors.Is(err, ErrSecretNotFound) || len(empty.sets) != 0 {
		t.Errorf("a copy of the shares = %v and wrote %v", err, empty.sets)
	}

	if WithoutPlainShares(src, "") != KV(src) {
		t.Error("an empty base changed the vault")
	}
}
