package jobexec

import (
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// envShieldAgentExcluded is the request variable that names deployments,
// each by its full name and comma separated, that the run adds to the
// bloc config's shield.agent_excluded_deployments, so the SHIELD agent's
// runtime config keeps its addon off them too. The requester names the
// deployments it knows the bloc config cannot, such as its own. The bloc
// config file is never changed: the list is joined for the run alone.
const envShieldAgentExcluded = "OCFP_SHIELD_AGENT_EXCLUDED"

// agentExcluded joins the request's agent-excluded deployments to the
// bloc config's own. The bloc's come first, in the order the operator
// wrote them, and then each of the request's that is not already listed,
// so a deployment is named once and a run merged again from the same
// inputs gives the same list. The bloc's slice is never written to. An
// empty request leaves the bloc's list as it is, and a request entry that
// is empty or is no deployment's full name, such as a glob, is refused
// before anything is rendered.
func agentExcluded(bloc []string, request string) ([]string, error) {
	if request == "" {
		return bloc, nil
	}

	out := slices.Clone(bloc)

	for i, raw := range strings.Split(request, ",") {
		name := strings.TrimSpace(raw)
		if !config.ValidAgentExcludedName(name) {
			return nil, mgmtenv.Refuse(blocenv.CodeServicesConfigMissing,
				"the request's %s entry %d is empty or holds a character that no deployment's full name holds", envShieldAgentExcluded, i)
		}

		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}

	return out, nil
}
