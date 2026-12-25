package jobexec

import (
	"context"
	"os"
	"time"
)

// envGenesisDeployment names the one deployment of the environment that
// genesis.deploy and genesis.diff act on. The environments of an OCFP bloc
// have the same name in the repository of every kit, so the environment
// alone does not say which repository to act in.
const envGenesisDeployment = "OCFP_GENESIS_DEPLOYMENT"

// runGenesisOnDeployment runs genesis for the environment that
// OCFP_GENESIS_ENV names, in the repository of the type of the deployment
// that OCFP_GENESIS_DEPLOYMENT names. It refuses a deployment that the
// environment did not make. A request of a contract before the fifth names
// no deployment, and runs only when one repository holds the environment.
func runGenesisOnDeployment(ctx context.Context, j Job, step string, args []string, budget time.Duration) (int, error) {
	run := hostGenesisRun(step, args, budget)

	deployment, named := os.LookupEnv(envGenesisDeployment)
	if named {
		kind, err := boshDeploymentKind(run.env, deployment)
		if err != nil {
			return 1, j.Log("stderr", step+": "+err.Error())
		}

		run.kind = kind
	}

	return run.run(ctx, j)
}
