package vault

import (
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// GenesisSecretsBase is where Genesis keeps the secrets of env, whose kit
// is of type kit, by default: the secret mount, then the env's name with
// each dash a slash, then the kit's type.
func GenesisSecretsBase(env, kit string) string {
	return "secret/" + strings.ReplaceAll(env, "-", "/") + "/" + kit
}

// PlainSharesPath is where a vault's kit writes the vault's own unseal
// shares in plain text, under the env's secrets at base.
func PlainSharesPath(base string) string { return base + "/vault/seal/keys" }

// HandoffPath is where the vault's shares sealed to their holders are kept,
// under the env's secrets at base.
func HandoffPath(base string) string { return base + "/vault/seal/handoff" }

// RetiredSharesPath is where a teardown moves the unseal shares of the
// vaults before this one, under the env's secrets at base. Each teardown
// has a path of its own there.
func RetiredSharesPath(base string) string { return base + "/vault/seal/retired" }

// WithoutPlainShares is kv as a migration into the vault whose secrets are
// at base reads it: the vault's own plain unseal shares, and all that a
// teardown retired of the vaults before it, read as paths with no secret. A
// vault that holds its own shares shows them to anyone who may
// read it, and cannot show them once it is sealed. Every copy and every
// compare of a migration reads its source through this, so they agree on
// what is left out. No other path is, because another env's vault may keep
// its shares in the vault that moves. An empty base leaves nothing out.
func WithoutPlainShares(kv KV, base string) KV {
	if base == "" {
		return kv
	}

	return withoutPath{KV: kv, path: PlainSharesPath(base), tree: RetiredSharesPath(base) + "/"}
}

// withoutPath is a vault in which path, and every path under tree, holds no
// secret.
type withoutPath struct {
	KV

	path, tree string
}

// GetAll reads every key at path, and never reads a path left out.
func (w withoutPath) GetAll(path string) (map[string]any, error) {
	if p := strings.Trim(path, "/"); p == w.path || strings.HasPrefix(p, w.tree) {
		return nil, ErrNoSecretFoundAtPath(path)
	}

	return w.KV.GetAll(path) //nolint:wrapcheck // a view passes the vault's own error on
}

// mgmtSecretsBase is where Genesis keeps the secrets of the bloc's
// management vault, or empty for a manager with no bloc.
func (m *Manager) mgmtSecretsBase() string {
	if m.blocName == "" {
		return ""
	}

	cfg := m.config
	if cfg == nil {
		cfg = new(config.Config)
	}

	return GenesisSecretsBase(m.blocName+MgmtTargetSuffix, cfg.SecretsBackendName())
}
