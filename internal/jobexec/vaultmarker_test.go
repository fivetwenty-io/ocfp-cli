package jobexec

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// errTestMarker is what a read of a vault-migrated marker gives when the
// marker is there and cannot be read.
var errTestMarker = fmt.Errorf("%w: permission denied", vault.ErrMigratedMarkerUnreadable)

// wantMarkerRefusal checks that err is the refusal of the marker at path.
func wantMarkerRefusal(t *testing.T, name string, err error, path string) {
	t.Helper()

	var r *mgmtenv.Refusal
	if !errors.As(err, &r) || r.Code != blocenv.CodeVaultMarkerUnreadable {
		t.Errorf("%s gave %v, want a refusal with %s", name, err, blocenv.CodeVaultMarkerUnreadable)

		return
	}

	if !strings.Contains(r.Reason, path) || !strings.Contains(r.Reason, "vault-migrated marker cannot be read") {
		t.Errorf("%s refused with %q, which does not name the marker at %s", name, r.Reason, path)
	}
}

// Everything on the host that opens the bloc's vault, or asks which of its
// two vaults comes first, refuses while the marker cannot be read.
func TestHostVaultReadersRefuseAMarkerTheyCannotRead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", filepath.Join(home, "ocfp"))
	t.Setenv("VAULT_ADDR", "")
	t.Setenv("VAULT_TOKEN", "")

	path := filepath.Join(config.StateHome(), "lab", vault.MigratedMarkerName)

	err := os.MkdirAll(path, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(home, ".saferc"), []byte("version: 1\nvaults:\n  lab-inception: {url: 'http://127.0.0.1:1', token: test-token}\n  lab-mgmt: {url: 'http://127.0.0.1:2', token: test-token}\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	other := errors.New("the verb's own words") //nolint:err113 // the test's own error

	for name, open := range map[string]func() error{
		"the migration's first target": func() error { _, err := hostFirstTarget("lab"); return err },
		"the CF verbs' vault address":  func() error { _, err := vault.BlocVaultAddress("lab"); return err },
		"the console's vault write":    func() error { return hostWriteVault("lab", "secret/x", nil) },
		"the services' vault write":    func() error { return hostWriteSecret("lab", "secret/x", nil) },
		"the services' capabilities":   func() error { _, err := hostCapabilities(t.Context(), "lab", nil); return err },
		"Blacksmith's exodus":          func() error { _, err := hostBrokerRecords{}.exodus("lab", "lab-ocf", "blacksmith"); return err },
		"the ingress's vault":          func() error { _, err := hostIngressReconcile().vault("lab"); return err },
		"the ingress token's vault":    func() error { _, err := hostIngressToken().vault("lab"); return err },
	} {
		wantMarkerRefusal(t, name, vaultRefusal(open(), other), path)
	}

	if err := vaultRefusal(os.ErrPermission, other); !errors.Is(err, other) {
		t.Errorf("another fault gave %v, want the verb's own words", err)
	}
}

// The env files' inputs come from the bloc's vault, so no verb renders one
// while the marker cannot be read.
func TestHostInputsRefuseAMarkerTheyCannotRead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", home)
	t.Setenv("VAULT_ADDR", "")
	t.Setenv("VAULT_TOKEN", "")

	err := os.WriteFile(filepath.Join(home, "config.yml"), []byte("blocs:\n  lab:\n    provider: stackit\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(config.StateHome(), "lab", vault.MigratedMarkerName)

	err = os.MkdirAll(path, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	_, err = hostBlocInputs("lab", "cf", "cf", "ocf", blocenv.CodeCFConfigMissing)
	wantMarkerRefusal(t, "the bloc envs' inputs", err, path)

	_, err = hostMgmtInputs("lab")
	wantMarkerRefusal(t, "the mgmt director's inputs", err, path)
}
