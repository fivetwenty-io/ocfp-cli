package bastion

import (
	"context"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/provision"
)

// syncDeploymentRepos makes a git repository of each deployment directory
// that is not in one, on every init. The ocfp_configure phase does it for a
// bastion that init is building, and this reaches the bastion that an older
// init built, where the phases no longer run. A bastion with no deployments
// yet has nothing to do. A failure only warns, because the bastion works
// without the repositories and the next init tries again.
func (m *Manager) syncDeploymentRepos(ctx context.Context) {
	if m.skipForDryRun("make a git repository of each deployment directory that is not in one") {
		return
	}

	ocfpMgr := provision.NewOCFPManager(m.config.Provider, m.config, m.deploymentModes)

	out, err := m.executeScriptOutput(ctx, ocfpMgr.GenerateDeploymentReposScript(ctx), "deployment-repos")
	if err != nil {
		m.log.Warnw("Could not make the deployment directories git repositories, continuing without them",
			"error", err)
	}

	m.sayUncheckedRepos(out)
}
