package vault

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/marker"
)

// defaultVaultAddress is the address used when neither the environment nor the
// bloc's own safe target supplies one.
const defaultVaultAddress = "https://127.0.0.1:8200"

// InceptionTargetSuffix names a bloc's workstation-local inception vault target.
const InceptionTargetSuffix = "-inception"

// MgmtTargetSuffix names a bloc's management vault target, which owns the
// bloc's secrets once `ocfp vault migrate` has run.
const MgmtTargetSuffix = "-mgmt"

// MigratedMarkerName is the file in the bloc's ocfp state directory that
// `ocfp vault migrate` writes once the bloc's secrets are in its mgmt vault.
const MigratedMarkerName = config.VaultMigratedMarker

// ErrInvalidBlocName reports a bloc name that cannot name a directory of its
// own under ocfp's state directory.
var ErrInvalidBlocName = errors.New("the bloc name cannot name a state directory")

// ErrMigratedMarkerUnreadable reports a migration record that ocfp cannot
// read, so it cannot tell which vault holds the bloc's secrets. A caller
// that chooses a vault or a step by the record stops on it, and never takes
// it as a record that is absent.
var ErrMigratedMarkerUnreadable = errors.New("the " + MigratedMarkerName + " marker cannot be read")

// migratedMarkerPath returns where a bloc's migration record lives:
// StateHome()/<bloc>/vault-migrated.
func migratedMarkerPath(blocName string) (string, error) {
	if blocName == "" || blocName == "." || blocName == ".." ||
		strings.ContainsAny(blocName, `/\`) {
		return "", fmt.Errorf("%w: %q", ErrInvalidBlocName, blocName)
	}

	stateHome := config.StateHome()
	if stateHome == "" {
		return "", ErrHomeNotSet
	}

	return filepath.Join(stateHome, blocName, MigratedMarkerName), nil
}

// ReadBlocVaultMigrated reports whether `ocfp vault migrate` has recorded
// that the bloc's secrets live in its mgmt vault. It says false only when the
// record is absent, and returns an error when the record cannot be read.
func ReadBlocVaultMigrated(blocName string) (bool, error) {
	path, err := migratedMarkerPath(blocName)
	if err != nil {
		return false, err
	}

	migrated, err := marker.Held(path)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrMigratedMarkerUnreadable, err)
	}

	return migrated, nil
}

// RecordBlocVaultMigrated records that the bloc's secrets now live in its
// mgmt vault, so every later read resolves <bloc>-mgmt first.
func RecordBlocVaultMigrated(blocName string) error {
	path, err := migratedMarkerPath(blocName)
	if err != nil {
		return err
	}

	err = os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		return fmt.Errorf("failed to create the bloc state directory: %w", err)
	}

	body := "migrated " + time.Now().UTC().Format(time.RFC3339) + "\n"

	err = os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		return fmt.Errorf("failed to record the vault migration: %w", err)
	}

	return nil
}

// BlocSafeTargetNames returns the safe target names that may hold a bloc's
// secrets, in resolution order.
//
// The inception vault owns the bloc's secrets until `ocfp vault migrate`
// records the move, so it comes first until then. Deploying the mgmt vault
// registers <bloc>-mgmt long before any secret moves into it, which is why
// the mere presence of that target proves nothing: resolving it first sends
// every read to a new, empty vault. Once the migration is recorded the mgmt
// vault comes first, because migration does not reliably delete the
// inception target and a frozen inception vault left in ~/.saferc must
// never outrank it. The other target stays as the fallback either way, so a
// bloc whose inception target is already gone still resolves its mgmt vault.
// A record that cannot be read gives no order, so it is an error.
func BlocSafeTargetNames(blocName string) ([]string, error) {
	if blocName == "" {
		return nil, nil
	}

	inception := blocName + InceptionTargetSuffix
	mgmt := blocName + MgmtTargetSuffix

	migrated, err := ReadBlocVaultMigrated(blocName)
	if err != nil {
		return nil, err
	}

	if migrated {
		return []string{mgmt, inception}, nil
	}

	return []string{inception, mgmt}, nil
}

// NewClientForBloc creates a vault client bound to one bloc's own vault.
//
// It deliberately does not consult the `safe` global current target. That
// pointer is a single shared mutable owned by ~/.saferc: with several blocs
// bootstrapping at once, whichever bloc ran `safe target` last owns it, so a
// client derived from it writes one bloc's secrets into another bloc's vault.
// Resolution is by explicit environment first, then by this bloc's own target
// name — never by "whatever is current".
func NewClientForBloc(blocName string) (*Client, error) {
	cfg, err := resolveBlocVaultConfig(blocName)
	if err != nil {
		return nil, err
	}

	return NewClient(cfg)
}

// ReadsInceptionOf reports whether c reads the bloc's inception vault, by the
// address that c was made with. It goes by the safe targets and not by the
// migration record, because NewClientForBloc falls back to the mgmt vault when
// the inception target is gone. When the answer can't be told, such as when
// both targets name one address, it is false.
func (c *Client) ReadsInceptionOf(blocName string) bool {
	cfg, err := loadSafeConfig()
	if err != nil || blocName == "" {
		return false
	}

	address := func(target string) string { return strings.TrimRight(cfg.Vaults[target].URL, "/") }
	inception := address(blocName + InceptionTargetSuffix)

	return inception != "" && inception != address(blocName+MgmtTargetSuffix) &&
		inception == strings.TrimRight(c.client.Address(), "/")
}

// resolveBlocVaultConfig builds the vault client config for a bloc.
func resolveBlocVaultConfig(blocName string) (*Config, error) {
	if blocName == "" {
		return nil, ErrNoBlocForVaultTarget
	}

	address := os.Getenv("VAULT_ADDR")
	token := os.Getenv("VAULT_TOKEN")
	skipVerify := os.Getenv("VAULT_SKIP_VERIFY") == envValueTrue

	// An explicit address and token override everything: that is how a caller
	// pins a bloc to a specific vault (and how the bastion pins itself).
	if address == "" || token == "" {
		// A bloc with no target of its own is left token-less on purpose. The
		// client then fails with ErrTokenAuthRequiresVaultToken, which tells
		// the operator to set VAULT_ADDR/VAULT_TOKEN or run `safe target` —
		// far better than silently borrowing whichever vault is current.
		// A migration record that cannot be read is no such bloc, since the
		// target that holds its secrets is unknown, so it is an error.
		names, err := BlocSafeTargetNames(blocName)
		if err != nil {
			return nil, err
		}

		targetAddr, targetToken, targetSkip, err := readBlocSafeTarget(blocName, names)
		if err == nil {
			if address == "" {
				address = targetAddr
			}

			if token == "" {
				token = targetToken
			}

			skipVerify = skipVerify || targetSkip
		}
	}

	if address == "" {
		address = defaultVaultAddress
	}

	return &Config{
		Address:   address,
		Token:     token,
		Namespace: os.Getenv("VAULT_NAMESPACE"),
		AuthType:  getEnvOrDefault("VAULT_AUTH_TYPE", "token"),
		Username:  os.Getenv("VAULT_USERNAME"),
		Password:  os.Getenv("VAULT_PASSWORD"),
		RoleID:    os.Getenv("VAULT_ROLE_ID"),
		SecretID:  os.Getenv("VAULT_SECRET_ID"),
		CACert:    os.Getenv("VAULT_CACERT"),
		TLSSkip:   skipVerify,
	}, nil
}

// readBlocSafeTarget looks up names, the bloc's own targets, in ~/.saferc and
// returns the first one that resolves.
func readBlocSafeTarget(blocName string, names []string) (string, string, bool, error) {
	var lastErr error

	for _, name := range names {
		addr, token, skipVerify, err := readSafeConfigTarget(name)
		if err == nil {
			return addr, token, skipVerify, nil
		}

		lastErr = err
	}

	if lastErr == nil {
		lastErr = ErrNoBlocForVaultTarget
	}

	return "", "", false, fmt.Errorf("no vault target for bloc %q: %w", blocName, lastErr)
}
