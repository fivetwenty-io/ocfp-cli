package jobexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// The verbs that change certificates of one deployment. The first renews
// certificates that exist and keeps their keys, and the second issues ones
// that are missing. Neither ever acts on a CA.
const (
	verbCertificatesRenew = "genesis.certificates-renew"
	verbCertificatesIssue = "genesis.certificates-issue"
)

// envCertificatePaths names the certificates to act on: their paths under
// the deployment's own secrets, with commas between them.
const envCertificatePaths = "OCFP_CERTIFICATE_PATHS"

// certificatesBudget is how long either verb has to stop once a cancel
// arrives, and certificatesReadBack how much of that is kept to read the
// certificates back after genesis has stopped.
const (
	certificatesBudget   = 60 * time.Second
	certificatesReadBack = 15 * time.Second
)

// The codes that begin a failure's reason. They are part of the verbs'
// contract with whoever reads their output, so they never change once they
// ship. Genesis has changed nothing after any but the last two.
const (
	codeCertsRequest    = "CERTIFICATES_REQUEST_INVALID"
	codeCertsPlan       = "CERTIFICATES_PLAN_UNREADABLE"
	codeCertsRefused    = "CERTIFICATES_REFUSED"
	codeCertsCA         = "CERTIFICATES_CA_REFUSED"
	codeCertsVault      = "CERTIFICATES_VAULT_REFUSED"
	codeCertsUnfinished = "CERTIFICATES_UNFINISHED"
	codeCertsCAChanged  = "CERTIFICATES_CA_CHANGED"
)

// The certificate verbs register themselves in the verb table.
var (
	_ = registerVerb(verbs, &verbErrs, verb{name: verbCertificatesRenew, cancelBudget: certificatesBudget, run: runCertificatesRenew})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbCertificatesIssue, cancelBudget: certificatesBudget, run: runCertificatesIssue})
)

// certificateVerb is what differs between the two verbs.
type certificateVerb struct {
	name string

	// args come before the paths on genesis's command line. Without a path
	// after them, genesis would act on every secret of the deployment.
	args []string

	// issue is set for the verb that issues what is missing, and done is
	// the word for what either did.
	issue bool
	done  string
}

// certificatesRenew renews certificates. Genesis has more options here, and
// each of them can change a key, a subject, or a secret that was not named,
// so none is ever passed.
func certificatesRenew() certificateVerb {
	return certificateVerb{name: verbCertificatesRenew, args: []string{"rotate-secrets", "--no-prompt"}, done: "renewed"}
}

// certificatesIssue issues certificates that are missing.
func certificatesIssue() certificateVerb {
	return certificateVerb{name: verbCertificatesIssue, args: []string{"add-secrets"}, issue: true, done: "issued"}
}

func runCertificatesRenew(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runCertificates(ctx, j, certificatesRenew())
}

func runCertificatesIssue(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runCertificates(ctx, j, certificatesIssue())
}

// runCertificates runs v for the certificates that OCFP_CERTIFICATE_PATHS
// names, of the deployment that OCFP_BOSH_DEPLOYMENT names in the
// environment that OCFP_GENESIS_ENV names, against the host it runs on. It
// refuses an environment of another bloc.
func runCertificates(ctx context.Context, j Job, v certificateVerb) (int, error) {
	refuse := func(err error) (int, error) {
		return 1, j.Log("stderr", v.name+": "+err.Error())
	}

	env := os.Getenv(envGenesisEnv)

	err := boshBlocOwns(env)
	if err != nil {
		return refuse(err)
	}

	bloc, err := boshBloc()
	if err != nil {
		return refuse(err)
	}

	run := hostGenesisRun(v.name, nil, certificatesBudget)
	run.margin = certificatesReadBack
	run.claim = hostEnvLocks().claim

	run.kind, err = boshDeploymentKind(env, os.Getenv(envBOSHDeployment))
	if err != nil {
		return refuse(err)
	}

	return certificateWork{
		genesis: run, verb: v, paths: os.Getenv(envCertificatePaths),
		vault:       func() (secretReader, string, error) { return openBlocVault(bloc) },
		safeCurrent: vault.CurrentSafeTargetAddress,
		now:         time.Now,
	}.run(ctx, j)
}

// openBlocVault opens the vault that holds the bloc's secrets, and returns
// its address with it.
func openBlocVault(bloc string) (secretReader, string, error) {
	addr, err := vault.BlocVaultAddress(bloc)
	if err != nil {
		return nil, "", err //nolint:wrapcheck // the caller never shows it
	}

	client, err := vault.NewClientForBloc(bloc)
	if err != nil {
		return nil, "", err //nolint:wrapcheck // the caller never shows it
	}

	return vault.NewSafe(client), addr, nil
}

// secretReader reads the keys of the secret at a path, and fails with
// vault.ErrSecretNotFound when the path holds none.
type secretReader interface {
	GetAll(path string) (map[string]any, error)
}

// certificateWork is one run of a certificate verb, with what it reads from
// its host made explicit.
//
// safe writes the secret of the CA whenever it signs, because the serial
// number and the revocation list are kept there. So the run settles which CA
// signs each certificate before genesis changes anything, refuses a CA
// that is not one of the deployment's own secrets, and checks afterward that
// the certificate and the key of each CA are what they were.
type certificateWork struct {
	genesis genesisRun
	verb    certificateVerb

	// paths is the request's list, as it came.
	paths string

	// vault opens the vault that holds the bloc's secrets and gives its
	// address, and safeCurrent is the address of safe's current target.
	vault       func() (secretReader, string, error)
	safeCurrent func() (string, error)

	now func() time.Time
}

// certificateError is a run that ended without what was asked. Its code goes
// in an event. Its text can name a secret's path, so it goes in the log
// alone, which fewer people can read.
type certificateError struct{ code, text string }

func (e *certificateError) Error() string { return e.code + ": " + e.text }

func certFail(code, format string, args ...any) error {
	return &certificateError{code: code, text: fmt.Sprintf(format, args...)}
}

// run does the work between a step_started and a step_finished record.
func (c certificateWork) run(ctx context.Context, j Job) (int, error) {
	step := c.genesis.step

	err := j.Emit(progress.Event{Kind: progress.EventStepStarted, Step: step})
	if err != nil {
		return 0, err
	}

	msg, code, err := c.change(ctx, j)

	var failure *certificateError
	if errors.As(err, &failure) {
		err = j.Log("stderr", failure.Error())
		msg, code = failure.code+": the job's log says why", 1
	}

	if err != nil {
		return 0, err
	}

	outcome := outcomeSucceeded
	if code != 0 {
		outcome = outcomeFailed
	}

	err = j.Emit(progress.Event{Kind: progress.EventStepFinished, Step: step, Outcome: outcome, Message: msg})
	if err != nil {
		return 0, err
	}

	return code, nil
}

// change checks the request, holds the environment, and does the work. Its
// error is a certificateError when the run refused or fell short.
func (c certificateWork) change(ctx context.Context, j Job) (string, int, error) {
	paths, err := certificatePaths(c.paths)
	if err != nil {
		return "", 0, err
	}

	if !genesisEnvName.MatchString(c.genesis.env) {
		return "", 0, certFail(codeCertsRequest, "the request names no Genesis environment")
	}

	bin, err := c.genesis.lookPath("genesis")
	if err != nil {
		return "", 0, certFail(codeCertsPlan, "genesis is not on this host's PATH")
	}

	target, reason := c.genesis.repo()
	if reason != "" {
		return "", 0, certFail(codeCertsRequest, "%s", reason)
	}

	if c.genesis.claim != nil {
		release, err := c.genesis.claim(ctx, target)
		if err != nil {
			code, msg, err := c.genesis.refused(j, err)

			return msg, code, err
		}
		defer release()
	}

	err = tidySafeTargets(ctx, j, c.genesis.step, c.genesis.tidy)
	if err != nil {
		return "", 0, err
	}

	return c.changeHeld(ctx, j, bin, target, paths)
}

// changeHeld does the work once the environment is held.
func (c certificateWork) changeHeld(ctx context.Context, j Job, bin string, target genesisTarget, paths []string) (string, int, error) {
	plan, err := c.plan(ctx, j, bin, target)
	if err != nil {
		return "", 0, err
	}

	signers, err := plan.signers(paths)
	if err != nil {
		return "", 0, err
	}

	secrets, err := c.openVault(target)
	if err != nil {
		return "", 0, err
	}

	set := certificateSet{base: plan.base, paths: paths, signers: signers, verb: c.verb, secrets: secrets, now: c.now}

	err = set.before()
	if err != nil {
		return "", 0, err
	}

	err = set.preview(j)
	if err != nil {
		return "", 0, err
	}

	// The last safe point before genesis changes anything.
	err = j.Checkpoint()
	if err != nil {
		return "", 0, err
	}

	exit, runErr := c.genesisQuiet(ctx, j, bin, target, append(append([]string{}, c.verb.args...), paths...), nil)

	// However genesis ended, some certificates may have changed.
	err = set.after(j, exit)

	if runErr != nil {
		var failure *certificateError
		if errors.As(err, &failure) {
			err = j.Log("stderr", failure.Error())
		}

		if err != nil {
			return "", 0, errors.Join(runErr, err)
		}

		return "", 0, runErr
	}

	if err != nil {
		return "", 0, err
	}

	return certificateCount(c.verb.done, len(paths)), 0, nil
}

// certificateCount is the sentence that ends a run that did all it was
// asked.
func certificateCount(done string, n int) string {
	msg := strings.ToUpper(done[:1]) + done[1:] + " " + strconv.Itoa(n) + " certificate"
	if n > 1 {
		msg += "s"
	}

	return msg + "."
}

// genesisQuiet runs genesis with args and keeps its output from the job and
// from genesis's own logs, because it can quote a secret. What it wrote to
// its standard output goes to stdout when that is set, which only a run that
// changes nothing does.
func (c certificateWork) genesisQuiet(ctx context.Context, j Job, bin string, target genesisTarget, args []string, stdout *boundedOutput) (int, error) {
	var unused, stderr boundedOutput

	defer unused.wipe()
	defer stderr.wipe()

	r := c.genesis
	r.args, r.stdout, r.stderr = args, stdout, &stderr
	r.readOnly = stdout != nil

	if !r.readOnly {
		r.stdout = &unused
		r.interrupted = "and the lines after this one say what it had changed by then"
	}

	r.environ = append(withoutEnv(r.environ, envRenewSubject), genesisQuietLogs()...)

	return r.runGenesis(ctx, j, bin, target)
}

// envRenewSubject makes genesis rewrite the subject of each certificate it
// renews, as its option --update-subjects does.
const envRenewSubject = "GENESIS_RENEW_SUBJECT"

// withoutEnv returns a copy of environ with no entry for name.
func withoutEnv(environ []string, name string) []string {
	out := make([]string, 0, len(environ)+genesisLogSlots)

	for _, kv := range environ {
		if !strings.HasPrefix(kv, name+"=") {
			out = append(out, kv)
		}
	}

	return out
}

// openVault opens the bloc's vault, and refuses unless it is the one that
// genesis would change for the repository of target. A repository that
// names no secrets provider uses safe's current target.
func (c certificateWork) openVault(target genesisTarget) (secretReader, error) {
	secrets, addr, err := c.vault()
	if err != nil {
		return nil, certFail(codeCertsVault, "the vault that holds the bloc's secrets can't be opened from this host")
	}

	_, used, err := repoProvider(target.dir)
	if err != nil {
		return nil, certFail(codeCertsVault, "the repository's .genesis/config can't be read")
	}

	if used == "" && c.safeCurrent != nil {
		used, err = c.safeCurrent()
	}

	if err != nil || !sameVault(used, addr) {
		return nil, certFail(codeCertsVault, "genesis would write this deployment's secrets to a vault other than the one that holds the bloc's")
	}

	return secrets, nil
}
