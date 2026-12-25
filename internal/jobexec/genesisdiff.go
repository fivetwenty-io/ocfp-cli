package jobexec

import (
	"context"
	"time"
)

// verbGenesisDiff is the verb that shows how a deploy of one Genesis
// environment would change its deployment. A Genesis dry run is how Genesis
// shows that diff. It is not read-only, because a dry run still uploads the
// releases the director lacks.
const verbGenesisDiff = "genesis.diff"

// genesisDiffBudget is how long genesis.diff has to stop once a cancel
// arrives.
const genesisDiffBudget = 60 * time.Second

// The genesis.diff verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: verbGenesisDiff, cancelBudget: genesisDiffBudget, run: runGenesisDiff})

// genesisDiffArgs are the arguments that follow the environment name.
func genesisDiffArgs() []string {
	return []string{"deploy", "--dry-run", "--yes", "--redact"}
}

// runGenesisDiff runs `genesis <env> deploy --dry-run --yes --redact` for
// the one environment that OCFP_GENESIS_ENV names, in the repository of the
// deployment that OCFP_GENESIS_DEPLOYMENT names, against the host it runs on.
func runGenesisDiff(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runGenesisOnDeployment(ctx, j, hostGenesisRun(verbGenesisDiff, genesisDiffArgs(), genesisDiffBudget))
}
