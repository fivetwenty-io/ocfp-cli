package config

import (
	"os"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTeardownConfigYAMLKeys checks the keys an operator writes in the
// bloc's config, through the same YAML library the loader uses, and that
// an absent section leaves nothing in the output.
func TestTeardownConfigYAMLKeys(t *testing.T) {
	t.Parallel()

	var parsed Config

	require.NoError(t, yaml.Unmarshal([]byte("teardown:\n  keep:\n    - lab-mgmt-hosted\n    - \"lab-mgmt-extra-*\"\n"), &parsed))
	require.NotNil(t, parsed.Teardown)
	assert.Equal(t, []string{"lab-mgmt-hosted", "lab-mgmt-extra-*"}, parsed.Teardown.Keep)

	out, err := yaml.Marshal(&Config{Name: "lab"})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "teardown")
}

// TestTeardownKeeps checks that an entry keeps the deployment it names
// exactly, or each deployment its glob pattern matches, and nothing else.
func TestTeardownKeeps(t *testing.T) {
	t.Parallel()

	var none *TeardownConfig

	assert.False(t, none.Keeps("lab-mgmt-hosted"))
	assert.False(t, (&TeardownConfig{}).Keeps("lab-mgmt-hosted"))

	c := &TeardownConfig{Keep: []string{"lab-mgmt-hosted", "lab-mgmt-extra-*", " lab-ocf-held "}}

	for _, dep := range []string{"lab-mgmt-hosted", "lab-mgmt-extra-a", "lab-mgmt-extra-b2", "lab-ocf-held"} {
		assert.True(t, c.Keeps(dep), dep)
	}

	for _, dep := range []string{"", "lab-mgmt-hosted2", "lab-mgmt-host", "lab-mgmt-extra", "other-lab-mgmt-hosted"} {
		assert.False(t, c.Keeps(dep), dep)
	}
}

// TestTeardownConfigValidate checks that every entry must be a
// deployment's name or a glob pattern over one, and that a refusal names
// the entry's place in the list.
func TestTeardownConfigValidate(t *testing.T) {
	t.Parallel()

	var none *TeardownConfig

	require.NoError(t, none.Validate())
	require.NoError(t, (&TeardownConfig{}).Validate())
	require.NoError(t, (&TeardownConfig{Keep: []string{"lab-mgmt-hosted", "lab-mgmt-*", "lab-ocf-[ab]?"}}).Validate())

	for _, bad := range []string{"", "  ", "lab-mgmt-[", "lab/mgmt", "lab mgmt", "lab-mgmt-$x"} {
		err := (&TeardownConfig{Keep: []string{"lab-mgmt-hosted", bad}}).Validate()
		require.ErrorIs(t, err, ErrTeardownKeepInvalid, "%q", bad)
		assert.Contains(t, err.Error(), "teardown.keep[1]", "%q", bad)
	}
}

// TestValidateRefusesABadTeardownKeep checks that the bloc's validation
// runs the section's checks.
func TestValidateRefusesABadTeardownKeep(t *testing.T) {
	t.Parallel()

	cfg := minimalPVEConfig("root@pam!ocfp-bosh=abc123", "secret-uuid", "", "")
	cfg.Teardown = &TeardownConfig{Keep: []string{"lab-mgmt-["}}
	require.ErrorIs(t, validate(cfg), ErrTeardownKeepInvalid)

	cfg.Teardown = &TeardownConfig{Keep: []string{"lab-mgmt-hosted"}}
	require.NoError(t, validate(cfg))
}

// TestTeardownFilesNeverNameTheManagingSystem searches the section's
// files for the managing system's name, which the open CLI never uses.
// The name is spelled from code points so that this file never holds it.
func TestTeardownFilesNeverNameTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})

	for _, path := range []string{"teardown.go", "teardown_test.go"} {
		b, err := os.ReadFile(path) //nolint:gosec // the package's own files
		require.NoError(t, err, path)
		assert.NotContains(t, strings.ToLower(string(b)), name, "%s holds the managing system's name", path)
	}
}
