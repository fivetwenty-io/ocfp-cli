package vault

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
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
const MigratedMarkerName = "vault-migrated"

// ErrInvalidBlocName reports a bloc name that cannot name a directory of its
// own under ocfp's state directory.
var ErrInvalidBlocName = errors.New("the bloc name cannot name a state directory")

// errMarkerNotRegular reports a migration record that is there and is not a
// file, so it answers nothing.
var errMarkerNotRegular = errors.New("it is not a regular file")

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

	info, err := os.Stat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("the %s marker cannot be read: %w", MigratedMarkerName, err)
	case !info.Mode().IsRegular():
		return false, fmt.Errorf("the %s marker cannot be read: %s: %w", MigratedMarkerName, path, errMarkerNotRegular)
	}

	return true, nil
}

// BlocVaultMigrated reports whether the bloc's migration is recorded, and
// takes a record that cannot be read as none.
func BlocVaultMigrated(blocName string) bool {
	migrated, err := ReadBlocVaultMigrated(blocName)

	return err == nil && migrated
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
func BlocSafeTargetNames(blocName string) []string {
	if blocName == "" {
		return nil
	}

	inception := blocName + InceptionTargetSuffix
	mgmt := blocName + MgmtTargetSuffix

	if BlocVaultMigrated(blocName) {
		return []string{mgmt, inception}
	}

	return []string{inception, mgmt}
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
		targetAddr, targetToken, targetSkip, err := readBlocSafeTarget(blocName)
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

// readBlocSafeTarget looks up the bloc's own targets in ~/.saferc by name and
// returns the first one that resolves.
func readBlocSafeTarget(blocName string) (string, string, bool, error) {
	var lastErr error

	for _, name := range BlocSafeTargetNames(blocName) {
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
