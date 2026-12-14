package config

import (
	"os"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestShieldConfigYAMLKeys checks the keys an operator writes in the
// bloc's config, through the same YAML library the loader uses, and that
// an absent section leaves nothing in the output.
func TestShieldConfigYAMLKeys(t *testing.T) {
	t.Parallel()

	var parsed Config

	require.NoError(t, yaml.Unmarshal([]byte("shield:\n  agent_excluded_deployments:\n    - lab-mgmt-hosted\n    - lab-mgmt-other\n"), &parsed))
	require.NotNil(t, parsed.Shield)
	assert.Equal(t, []string{"lab-mgmt-hosted", "lab-mgmt-other"}, parsed.Shield.AgentExcludedDeployments)

	out, err := yaml.Marshal(&Config{Name: "lab"})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "shield")
}

// TestShieldAgentExcluded checks that the list comes back trimmed, once
// each, in the order the bloc config gives it, and that an absent section
// excludes nothing.
func TestShieldAgentExcluded(t *testing.T) {
	t.Parallel()

	var none *ShieldConfig

	assert.Empty(t, none.AgentExcluded())
	assert.Empty(t, (&ShieldConfig{}).AgentExcluded())

	c := &ShieldConfig{AgentExcludedDeployments: []string{" lab-mgmt-hosted ", "lab-mgmt-other", "lab-mgmt-hosted"}}
	assert.Equal(t, []string{"lab-mgmt-hosted", "lab-mgmt-other"}, c.AgentExcluded())
}

// TestShieldConfigValidate checks that every entry must be a deployment's
// full name, since BOSH matches an exclude's names literally, and that a
// refusal names the entry's place in the list.
func TestShieldConfigValidate(t *testing.T) {
	t.Parallel()

	var none *ShieldConfig

	require.NoError(t, none.Validate())
	require.NoError(t, (&ShieldConfig{}).Validate())
	require.NoError(t, (&ShieldConfig{AgentExcludedDeployments: []string{"lab-mgmt-hosted", "lab_mgmt.v2"}}).Validate())

	for _, bad := range []string{"", "  ", "lab-mgmt-*", "lab-mgmt-[ab]", "lab-mgmt-?", "lab/mgmt", "lab mgmt", "lab-mgmt-$x"} {
		err := (&ShieldConfig{AgentExcludedDeployments: []string{"lab-mgmt-hosted", bad}}).Validate()
		require.ErrorIs(t, err, ErrShieldAgentExcludedInvalid, "%q", bad)
		assert.Contains(t, err.Error(), "shield.agent_excluded_deployments[1]", "%q", bad)
	}
}

// TestValidateRefusesABadShieldAgentExclude checks that the bloc's
// validation runs the section's checks.
func TestValidateRefusesABadShieldAgentExclude(t *testing.T) {
	t.Parallel()

	cfg := minimalPVEConfig("root@pam!ocfp-bosh=abc123", "secret-uuid", "", "")
	cfg.Shield = &ShieldConfig{AgentExcludedDeployments: []string{"lab-mgmt-*"}}
	require.ErrorIs(t, validate(cfg), ErrShieldAgentExcludedInvalid)

	cfg.Shield = &ShieldConfig{AgentExcludedDeployments: []string{"lab-mgmt-hosted"}}
	require.NoError(t, validate(cfg))
}

// TestShieldFilesNeverNameTheManagingSystem searches the section's files
// for the managing system's name, which the open CLI never uses. The name
// is spelled from code points so that this file never holds it.
func TestShieldFilesNeverNameTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})

	for _, path := range []string{"shield.go", "shield_test.go"} {
		b, err := os.ReadFile(path) //nolint:gosec // the package's own files
		require.NoError(t, err, path)
		assert.NotContains(t, strings.ToLower(string(b)), name, "%s holds the managing system's name", path)
	}
}
