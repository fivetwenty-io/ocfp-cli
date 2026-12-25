package vaultunseal_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

// manifestText is a manifest as Genesis keeps it, cut to what matters.
const manifestText = `---
instance_groups:
- name: smoke-tests
  networks:
  - name: lab-mgmt.net-openbao
- name: openbao
  networks:
  - name: lab-mgmt.net-openbao
    static_ips:
    - 10.0.0.5
    - 10.0.1.5
    - fd00::5
  jobs:
  - name: openbao
    properties:
      openbao:
        tls: { key: REDACTED }
`

func TestManifestNodes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "lab-mgmt.yml")

	write := func(text string) { require.NoError(t, os.WriteFile(path, []byte(text), 0o600)) }

	write(manifestText)

	got, err := vaultunseal.ManifestNodes(path, "openbao")
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.5:443", "10.0.1.5:443", "[fd00::5]:443"}, got)

	_, err = vaultunseal.ManifestNodes(path, "vault")
	require.Error(t, err, "no instance group of that name")

	for name, text := range map[string]string{
		"not an address": "instance_groups: [{name: openbao, networks: [{static_ips: [evil.example.com]}]}]",
		"no address":     "instance_groups: [{name: openbao, networks: [{name: a}]}]",
		"not YAML":       "{{{",
	} {
		write(text)

		_, err = vaultunseal.ManifestNodes(path, "openbao")
		require.Error(t, err, name)
	}

	_, err = vaultunseal.ManifestNodes(filepath.Join(dir, "absent.yml"), "openbao")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestKeepCA(t *testing.T) {
	t.Parallel()

	home := t.TempDir()

	_, err := vaultunseal.KeptCA(home, "lab-mgmt")
	require.ErrorIs(t, err, os.ErrNotExist)

	first, err := artifacts.GenerateInternalCA("lab")
	require.NoError(t, err)
	second, err := artifacts.GenerateInternalCA("lab")
	require.NoError(t, err)

	keptIs := func(want string) {
		t.Helper()

		got, err := vaultunseal.KeptCA(home, "lab-mgmt")
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}

	for range 2 {
		require.NoError(t, vaultunseal.KeepCA(home, "lab-mgmt", []byte(first.CertPEM)))
		keptIs(first.CertPEM)
	}

	// Only ReplaceCA puts another CA in the place of a kept one.
	require.ErrorIs(t, vaultunseal.KeepCA(home, "lab-mgmt", []byte(second.CertPEM)), vaultunseal.ErrOtherCA)
	keptIs(first.CertPEM)
	require.NoError(t, vaultunseal.ReplaceCA(home, "lab-mgmt", []byte(second.CertPEM)))
	keptIs(second.CertPEM)

	// Only a certificate is ever kept, so a key that came with it is not.
	require.NoError(t, vaultunseal.ReplaceCA(home, "lab-mgmt", []byte(first.CertPEM+first.KeyPEM)))
	keptIs(first.CertPEM)

	require.Error(t, vaultunseal.KeepCA(home, "lab-mgmt", []byte(first.KeyPEM)))
	require.Error(t, vaultunseal.KeepCA(home, "lab-mgmt", nil))

	// The directory is the one that the vault verbs keep the env's state
	// in, and a teardown removes with it.
	entries, err := os.ReadDir(filepath.Join(home, "vault", "lab-mgmt"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "ca.pem", entries[0].Name())
}
