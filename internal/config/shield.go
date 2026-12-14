package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrShieldAgentExcludedInvalid refuses a shield.agent_excluded_deployments
// entry that is not a deployment's full name.
var ErrShieldAgentExcludedInvalid = errors.New("shield: each shield.agent_excluded_deployments entry must be a deployment's full name")

// deploymentNameChars are the characters a deployment's name holds. BOSH
// matches the names of a runtime config's exclude literally, so no glob
// character is taken.
var deploymentNameChars = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ValidAgentExcludedName reports whether name is one that
// shield.agent_excluded_deployments may hold: a deployment's full name,
// with no glob character and no surrounding space.
func ValidAgentExcludedName(name string) bool {
	return deploymentNameChars.MatchString(name)
}

// ShieldConfig is the bloc's shield section, which shapes the SHIELD that
// the mgmt tier's services deploy.
type ShieldConfig struct {
	// AgentExcludedDeployments lists the deployments, each by its full
	// name, that the SHIELD agent runtime config keeps the agent off, such
	// as a hosted control plane on the mgmt director whose VMs refuse jobs
	// they don't declare. The services' SHIELD step hands the list to the
	// kit, which excludes SHIELD's own deployment too, and checks that the
	// director's runtime config carries it. An empty list leaves the kit's
	// default, which keeps the agent off the VMs that already run it.
	AgentExcludedDeployments []string `json:"agent_excluded_deployments,omitempty" mapstructure:"agent_excluded_deployments" yaml:"agent_excluded_deployments,omitempty"`
}

// AgentExcluded returns the excluded deployments trimmed, each once, in
// the order the bloc config gives them.
func (c *ShieldConfig) AgentExcluded() []string {
	if c == nil {
		return nil
	}

	var out []string

	seen := map[string]bool{}

	for _, raw := range c.AgentExcludedDeployments {
		name := strings.TrimSpace(raw)
		if seen[name] {
			continue
		}

		seen[name] = true

		out = append(out, name)
	}

	return out
}

// Validate refuses an entry that is empty or holds a character no
// deployment's name holds. A refusal names the entry's place in the list.
func (c *ShieldConfig) Validate() error {
	if c == nil {
		return nil
	}

	for i, raw := range c.AgentExcludedDeployments {
		if !deploymentNameChars.MatchString(strings.TrimSpace(raw)) {
			return fmt.Errorf("%w: shield.agent_excluded_deployments[%d] is empty or holds a character that no deployment name holds", ErrShieldAgentExcludedInvalid, i)
		}
	}

	return nil
}
