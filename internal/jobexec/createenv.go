package jobexec

import "strings"

// A job that runs bosh create-env or delete-env takes no cancel. Both write
// what they built or removed into a state file as they go, so a stop partway
// can leave a director that nothing tracks. A verb says which of its jobs run
// either one with its createEnv, and a run records the answer in its status,
// since a cancel request names no verb.

// runsCreateEnv reports whether a job of v with env runs create-env or
// delete-env.
func (v verb) runsCreateEnv(env map[string]string) bool {
	return v.createEnv != nil && v.createEnv(env)
}

// alwaysCreateEnv is the createEnv of a verb whose every job runs create-env
// or delete-env.
func alwaysCreateEnv(map[string]string) bool { return true }

// createEnvOfMgmtDirector is the createEnv of a verb that deploys the
// environment that env names: only the management director is deployed with
// create-env. A request that names no deployment may be for it, so it counts.
func createEnvOfMgmtDirector(env map[string]string) bool {
	name, deployment := env[envGenesisEnv], env[envGenesisDeployment]

	return strings.HasSuffix(name, "-mgmt") && (deployment == "" || deployment == name+"-bosh")
}
