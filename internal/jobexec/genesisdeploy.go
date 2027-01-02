package jobexec

import (
	"context"
	"time"
)

// verbGenesisDeploy is the verb that deploys one Genesis environment to its
// BOSH director.
const verbGenesisDeploy = "genesis.deploy"

// genesisDeployBudget is how long genesis.deploy has to stop once a cancel
// arrives. Genesis gets an interrupt and most of this budget to stop on its
// own, as it would after a Ctrl-C in a terminal.
const genesisDeployBudget = 60 * time.Second

// The genesis.deploy verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: verbGenesisDeploy, cancelBudget: genesisDeployBudget, createEnv: createEnvOfMgmtDirector, run: runGenesisDeploy})

// genesisDeployArgs are the arguments that follow the environment name.
// --yes answers Genesis's own questions, since nobody is at a terminal, and
// --redact keeps secrets out of the diff that Genesis prints whatever it
// decides about the terminal it writes to.
func genesisDeployArgs() []string {
	return []string{"deploy", "--yes", "--redact"}
}

// runGenesisDeploy runs `genesis <env> deploy --yes --redact` for the one
// environment that OCFP_GENESIS_ENV names, in the repository of the
// deployment that OCFP_GENESIS_DEPLOYMENT names, against the host it runs on.
// When BOSH refuses the deploy, or someone cancels its task, the job fails
// with the code that says so.
func runGenesisDeploy(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	run := hostGenesisRun(verbGenesisDeploy, genesisDeployArgs(), genesisDeployBudget)
	run.claim = hostEnvLocks().claim
	explainBOSH(&run, "--parent")

	return runGenesisOnDeployment(ctx, j, run)
}
