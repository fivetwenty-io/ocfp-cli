package jobexec

import (
	"context"
	"os"
	"strconv"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// verbSecretsCheck is the verb that has Genesis check the secrets that a
// kit defines for one deployment. It writes no secret.
const verbSecretsCheck = "genesis.secrets-check"

// secretsCheckBudget is how long genesis.secrets-check has to stop once a
// cancel arrives.
const secretsCheckBudget = 60 * time.Second

// secretsCheckMax bounds the output of genesis that a check reads.
const secretsCheckMax = 4 << 20

// secretsListMax bounds how many secrets a check lists.
const secretsListMax = 200

// The codes that begin a failed check's reason. They are part of the verb's
// contract with whoever reads its output, so they never change once they
// ship.
const (
	codeSecretsProblems   = "SECRETS_CHECK_PROBLEMS"
	codeSecretsNotChecked = "SECRETS_CHECK_NOT_RUN"
	codeSecretsUnreadable = "SECRETS_CHECK_UNREADABLE"
)

// The genesis.secrets-check verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: verbSecretsCheck, cancelBudget: secretsCheckBudget, run: runSecretsCheck})

// secretsCheckArgs are the arguments that follow the environment name.
func secretsCheckArgs() []string { return []string{"secrets-check"} }

// runSecretsCheck checks the secrets of the deployment that
// OCFP_BOSH_DEPLOYMENT names, in the environment that OCFP_GENESIS_ENV
// names, against the host it runs on. It refuses an environment of another
// bloc.
func runSecretsCheck(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	refuse := func(err error) (int, error) {
		return 1, j.Log("stderr", verbSecretsCheck+": "+err.Error())
	}

	env := os.Getenv(envGenesisEnv)

	err := boshBlocOwns(env)
	if err != nil {
		return refuse(err)
	}

	run := hostGenesisRun(verbSecretsCheck, secretsCheckArgs(), secretsCheckBudget)

	run.kind, err = boshDeploymentKind(env, os.Getenv(envBOSHDeployment))
	if err != nil {
		return refuse(err)
	}

	return secretsCheck{genesis: run}.run(ctx, j)
}

// secretsCheck is one check of a deployment's secrets. Genesis quotes the
// value of a secret that fails some checks, so none of its output reaches
// the job. The check reads the output, and reports each problem in words of
// its own.
type secretsCheck struct {
	genesis genesisRun
}

// run checks the secrets between a step_started and a step_finished record.
// The paths and key names of secrets go in log lines alone, because more
// people can read a job's events than its log.
func (c secretsCheck) run(ctx context.Context, j Job) (int, error) {
	err := j.Emit(progress.Event{Kind: progress.EventStepStarted, Step: verbSecretsCheck})
	if err != nil {
		return 0, err
	}

	msg, code, err := c.check(ctx, j)
	if err != nil {
		return 0, err
	}

	outcome := outcomeSucceeded
	if code != 0 {
		outcome = outcomeFailed
	}

	if msg != "" {
		stream := "stdout"
		if code != 0 {
			stream = "stderr"
		}

		// A success's counts end the list on the stream that holds it.
		err = j.Log(stream, msg)
		if err != nil {
			return 0, err
		}
	}

	err = j.Emit(progress.Event{Kind: progress.EventStepFinished, Step: verbSecretsCheck, Outcome: outcome, Message: msg})
	if err != nil {
		return 0, err
	}

	return code, nil
}

// check runs genesis, lists the problems it found, and returns a summary
// and the job's exit code.
func (c secretsCheck) check(ctx context.Context, j Job) (string, int, error) {
	var stdout, stderr boundedOutput

	defer stdout.wipe()
	defer stderr.wipe()

	r := c.genesis
	r.stdout, r.stderr, r.readOnly = &stdout, &stderr, true
	r.environ = append(append([]string{}, r.environ...), genesisQuietLogs()...)
	r.environ = append(r.environ, "GENESIS_OUTPUT_COLUMNS="+strconv.Itoa(relayColumns))

	exit, err := r.deploy(ctx, j)
	if err != nil {
		return "", 0, err
	}

	if exit != 0 && stdout.size+stderr.size == 0 {
		return codeSecretsNotChecked + ": genesis did not run, so no secret was checked", 1, nil
	}

	report, state := readSecretsCheck(&stderr)

	switch {
	case state == secretsNone && exit == 0:
		return "The kit defines no secrets for this deployment.", 0, nil
	case state == secretsNotStarted && exit != 0:
		return codeSecretsNotChecked + ": genesis exited " + strconv.Itoa(exit) + " before it checked a secret, and its output is held back because it can quote a secret", 1, nil
	case state != secretsRead || (exit != 0) != (report.invalid+report.missing > 0):
		return codeSecretsUnreadable + ": the result of the check could not be read with certainty, so nothing of it is listed", 1, nil
	}

	err = report.list(j)
	if err != nil {
		return "", 0, err
	}

	msg, code := report.summary()

	return msg, code, nil
}

// list logs a line for each secret with a problem, the worst first.
func (r secretsReport) list(j Job) error {
	for i, s := range r.problems {
		if i == secretsListMax {
			return j.Log("stdout", "and "+strconv.Itoa(len(r.problems)-i)+" more, which this list leaves out")
		}

		err := j.Log("stdout", s.line())
		if err != nil {
			return err
		}
	}

	return nil
}

// summary gives the counts of the check, which name no secret, and the
// job's exit code.
func (r secretsReport) summary() (string, int) {
	if len(r.problems) == 0 {
		return "All " + strconv.Itoa(r.valid) + " secrets are valid.", 0
	}

	counts := strconv.Itoa(r.invalid) + " invalid, " + strconv.Itoa(r.missing) + " missing, " +
		strconv.Itoa(r.warned) + " with a warning, and " + strconv.Itoa(r.valid) + " valid"

	if r.invalid+r.missing == 0 {
		return "The check found " + counts + ".", 0
	}

	return codeSecretsProblems + ": " + counts, 1
}
