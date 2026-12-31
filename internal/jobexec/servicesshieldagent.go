package jobexec

import (
	"context"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// shieldAgentAddon is the addon of the SHIELD kit's runtime config that
// puts the agent on the director's VMs.
const shieldAgentAddon = "shield-agent"

// shieldAgentExclude checks, once the kit's addon has uploaded the SHIELD
// agent's runtime config, that the director's copy keeps the agent off
// SHIELD's own deployment and each of the bloc's agent-excluded
// deployments. A bloc that names none leaves the kit's default exclude,
// so the check reads nothing. The director applies a runtime config to a
// deployment's next deploy, which the genesis diff never shows, so an
// exclude that is missing here would only surface when that deploy puts
// the agent on a VM that refuses it.
func (x *servicesRun) shieldAgentExclude(ctx context.Context, svc blocenv.RenderedService) error {
	if len(x.agentExcluded) == 0 {
		return nil
	}

	// The kit names the config <env>.<type>.agent, and the service's name
	// is its env type.
	name := svc.Env + "." + svc.Service + ".agent"

	rows, exit, err := x.boshList(ctx, svc.Service, "config", "--type=runtime", "--name="+name)
	if err != nil {
		return err
	}

	if exit != 0 {
		return mgmtenv.Refuse(svc.Code, "genesis bosh config exited %d for the runtime config %s; the job's log holds its output%s", exit, name, x.fatalNote())
	}

	content := ""
	if len(rows) == 1 {
		content = rowString(rows[0], "content")
	}

	excluded, ok := shieldAgentExcluded(content)
	if !ok {
		return mgmtenv.Refuse(svc.Code, "the %s director holds no runtime config %s with a %s addon after the kit's rc addon ran", x.tier.director, name, shieldAgentAddon)
	}

	var missing []string

	for _, d := range slices.Concat([]string{svc.Deployment}, x.agentExcluded) {
		if !slices.Contains(excluded, d) && !slices.Contains(missing, d) {
			missing = append(missing, d)
		}
	}

	if len(missing) > 0 {
		return mgmtenv.Refuse(svc.Code, "the runtime config %s still puts the SHIELD agent on %s, which the bloc config's shield.agent_excluded_deployments keeps it off; "+
			"the shield kit's rc addon must read params.agent_excluded_deployments", name, strings.Join(missing, ", "))
	}

	return nil
}

// shieldAgentExcluded returns the deployments that the shield-agent addon
// of a runtime config's content excludes by name, and whether the content
// holds that addon.
func shieldAgentExcluded(content string) ([]string, bool) {
	var rc struct {
		Addons []struct {
			Name    string `yaml:"name"`
			Exclude struct {
				Deployments []string `yaml:"deployments"`
			} `yaml:"exclude"`
		} `yaml:"addons"`
	}

	if yaml.Unmarshal([]byte(content), &rc) != nil {
		return nil, false
	}

	for _, a := range rc.Addons {
		if a.Name == shieldAgentAddon {
			return a.Exclude.Deployments, true
		}
	}

	return nil, false
}
