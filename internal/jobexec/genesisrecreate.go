package jobexec

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// verbGenesisDeployRecreate is the verb that deploys one Genesis
// environment and has BOSH recreate its VMs, or repair those that do not
// answer. It is a verb of its own, because a host that came before a value
// of genesis.deploy would ignore it and run the plain deploy.
const verbGenesisDeployRecreate = "genesis.deploy-recreate"

// envGenesisDeployMode says what the deploy does to the VMs, as recreate or
// fix. Genesis takes only one of the two.
const envGenesisDeployMode = "OCFP_GENESIS_DEPLOY_MODE"

// The genesis.deploy-recreate verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: verbGenesisDeployRecreate, cancelBudget: genesisDeployBudget, createEnv: createEnvOfMgmtDirector, run: runGenesisDeployRecreate})

// genesisDeployRecreateArgs are the arguments of a plain deploy and the one
// switch of the mode.
func genesisDeployRecreateArgs(mode string) ([]string, error) {
	switch mode {
	case "recreate":
		return append(genesisDeployArgs(), "--recreate"), nil
	case "fix":
		return append(genesisDeployArgs(), "--fix"), nil
	}

	return nil, errors.New("what to do to the VMs is neither recreate nor fix")
}

// runGenesisDeployRecreate runs genesis.deploy's command with the switch of
// the mode that OCFP_GENESIS_DEPLOY_MODE names. Every request for this verb
// names its deployment, so one that names none is refused.
func runGenesisDeployRecreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	refuse := func(err error) (int, error) {
		return 1, j.Log("stderr", verbGenesisDeployRecreate+": "+err.Error())
	}

	args, err := genesisDeployRecreateArgs(os.Getenv(envGenesisDeployMode))
	if err != nil {
		return refuse(err)
	}

	run := hostGenesisRun(verbGenesisDeployRecreate, args, genesisDeployBudget)
	run.claim = hostEnvLocks().claim

	run.kind, err = boshDeploymentKind(run.env, os.Getenv(envGenesisDeployment))
	if err != nil {
		return refuse(err)
	}

	// Genesis deploys the management director with create-env, which has no
	// way to repair a VM.
	run.check = func(context.Context, genesisAsk) error {
		if os.Getenv(envGenesisDeployMode) == "fix" && strings.HasSuffix(run.env, "-mgmt") && os.Getenv(envGenesisDeployment) == run.env+"-bosh" {
			return mgmtenv.Refuse(codeBOSHNoFix, "no director manages the management director's own VM, so a deploy can't repair it; deploy it with recreate, or run a plain deploy")
		}

		return nil
	}

	explainBOSH(&run, "--parent")

	return run.run(ctx, j)
}
