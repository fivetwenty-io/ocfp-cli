package jobexec

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
)

// The request variables the BOSH operation verbs read, beside the
// environment's name.
const (
	envBOSHDeployment   = "OCFP_BOSH_DEPLOYMENT"
	envBOSHInstance     = "OCFP_BOSH_INSTANCE"
	envBOSHStopHard     = "OCFP_BOSH_STOP_HARD"
	envBOSHDisk         = "OCFP_BOSH_DISK"
	envBOSHRelease      = "OCFP_BOSH_RELEASE"
	envBOSHStemcell     = "OCFP_BOSH_STEMCELL"
	envBOSHErrand       = "OCFP_BOSH_ERRAND"
	envBOSHCleanupAll   = "OCFP_BOSH_CLEANUP_ALL"
	envBOSHResurrection = "OCFP_BOSH_RESURRECTION"
	envBOSHConfigType   = "OCFP_BOSH_CONFIG_TYPE"
	envBOSHUploadURL    = "OCFP_BOSH_UPLOAD_URL"
	envBOSHUploadSHA1   = "OCFP_BOSH_UPLOAD_SHA1"
)

// boshOpEnvNames are the request variables of the BOSH operation verbs.
func boshOpEnvNames() []string {
	return []string{envBOSHDeployment, envBOSHInstance, envBOSHStopHard, envBOSHDisk, envBOSHRelease, envBOSHStemcell, envBOSHErrand, envBOSHTask, envBOSHResolutions, envBOSHCleanupAll, envBOSHResurrection, envBOSHConfigType, envBOSHUploadURL, envBOSHUploadSHA1}
}

// boshOpBudget is how long a BOSH operation has to stop once a cancel
// arrives.
const boshOpBudget = 60 * time.Second

// maxBOSHUploadURL bounds the URL of a release or a stemcell to upload.
const maxBOSHUploadURL = 1024

// envBloc names the host's bloc ahead of its enrollment, as the other ocfp
// commands on a bastion read it.
const envBloc = "OCFP_BLOC"

// directorKind is the deployment type of a director's own repository.
const directorKind = "bosh"

// The forms of the values a BOSH operation takes. None may begin with a
// dash, so no value is read as an option.
var (
	boshInstanceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}(/[A-Za-z0-9][A-Za-z0-9-]{0,63})?$`)
	boshErrandName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	boshDigest       = regexp.MustCompile(`^((sha1:)?[0-9a-f]{40}|(sha256:)?[0-9a-f]{64})$`)
)

// boshValue reads one of a request's values, empty when it holds none.
type boshValue func(name string) string

// Each operation builds what follows the environment's name on genesis's
// command line, and refuses a value that is not of its form without writing
// it out. Those on a deployment target the director that deployed the
// environment, and those on the director itself target the environment's
// own.

// boshRecreateArgs recreates the VMs. BOSH refuses one whose agent does not
// answer.
func boshRecreateArgs(value boshValue) ([]string, error) {
	return boshInstanceArgs("recreate", value)
}

// boshRecreateFixArgs recreates the VMs, those whose agent does not answer
// among them. It is a verb of its own, because a host that came before a
// value of bosh.recreate would ignore it and run the plain recreate.
func boshRecreateFixArgs(value boshValue) ([]string, error) {
	return boshInstanceArgs("recreate", value, "--fix")
}

func boshStartArgs(value boshValue) ([]string, error) {
	return boshInstanceArgs("start", value)
}

func boshRestartArgs(value boshValue) ([]string, error) {
	return boshInstanceArgs("restart", value)
}

// boshStopArgs stops the jobs and keeps the VMs, unless the request asks
// for a hard stop, which deletes the VMs and keeps the persistent disks.
func boshStopArgs(value boshValue) ([]string, error) {
	switch value(envBOSHStopHard) {
	case "", "false":
		return boshInstanceArgs("stop", value)
	case "true":
		return boshInstanceArgs("stop", value, "--hard")
	}

	return nil, errors.New("whether to delete the VMs is neither true nor false")
}

// boshInstanceArgs builds a command on a whole deployment, or on the
// instance group or the one instance that the request names, with the
// command's own switches. BOSH brings the whole deployment up to date with
// its manifest first, unless the command is on one instance and says not
// to, so a command on one instance touches no other.
func boshInstanceArgs(command string, value boshValue, switches ...string) ([]string, error) {
	args := append([]string{"bosh", "--parent", command, "-n"}, switches...)

	instance := value(envBOSHInstance)

	switch {
	case instance == "":
		return args, nil
	case !boshInstanceName.MatchString(instance):
		return nil, errors.New("the instance is not an instance group or a group/id")
	case strings.Contains(instance, "/"):
		args = append(args, "--no-converge")
	}

	return append(args, instance), nil
}

func boshErrandArgs(value boshValue) ([]string, error) {
	errand := value(envBOSHErrand)
	if !boshErrandName.MatchString(errand) {
		return nil, errors.New("the request names no errand to run")
	}

	return []string{"bosh", "--parent", "run-errand", "-n", errand}, nil
}

func boshCloudCheckArgs(boshValue) ([]string, error) {
	return []string{"bosh", "--parent", "cloud-check", "--report"}, nil
}

func boshCloudCheckFixArgs(boshValue) ([]string, error) {
	return []string{"bosh", "--parent", "cloud-check", "-n", "--auto"}, nil
}

func boshCleanupArgs(value boshValue) ([]string, error) {
	switch value(envBOSHCleanupAll) {
	case "", "false":
		return []string{"bosh", "--self", "clean-up", "-n"}, nil
	case "true":
		return []string{"bosh", "--self", "clean-up", "-n", "--all"}, nil
	}

	return nil, errors.New("whether to clean up everything is neither true nor false")
}

func boshResurrectionArgs(value boshValue) ([]string, error) {
	state := value(envBOSHResurrection)
	if state != "on" && state != "off" {
		return nil, errors.New("the resurrector can be turned on or off, and the request names neither")
	}

	return []string{"bosh", "--self", "update-resurrection", "-n", state}, nil
}

// boshConfigsUploadArgs requires a type, because an upload of every type on
// a director also rewrites its network claims record.
func boshConfigsUploadArgs(value boshValue) ([]string, error) {
	switch t := value(envBOSHConfigType); t {
	case "cloud", "runtime", "cpi":
		return []string{"bosh-configs", "upload", "--type", t, "-y"}, nil
	}

	return nil, errors.New("the request names no config type of cloud, runtime, or cpi")
}

func boshUploadReleaseArgs(value boshValue) ([]string, error) {
	return boshUploadArgs("upload-release", value)
}

func boshUploadStemcellArgs(value boshValue) ([]string, error) {
	return boshUploadArgs("upload-stemcell", value)
}

// boshUploadArgs builds an upload of the tarball at a URL, which the
// director fetches.
func boshUploadArgs(command string, value boshValue) ([]string, error) {
	raw := value(envBOSHUploadURL)

	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxBOSHUploadURL || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.ContainsAny(raw, " \t\r\n") {
		return nil, errors.New("the upload needs an https URL with no user or password in it")
	}

	args := []string{"bosh", "--self", command, "-n"}

	if sha := value(envBOSHUploadSHA1); sha != "" {
		if !boshDigest.MatchString(sha) {
			return nil, errors.New("the digest is not a SHA-1 or SHA-256 digest")
		}

		args = append(args, "--sha1="+sha)
	}

	return append(args, raw), nil
}

// runBOSHOp runs one operation with genesis for the environment that
// OCFP_GENESIS_ENV names, against the host it runs on. An operation on one
// deployment runs in the repository of that deployment's type, and one on a
// director runs in the director's own. When BOSH refuses the operation for a
// reason that has a code, the job fails with that code.
func runBOSHOp(ctx context.Context, j Job, step string, onDeployment bool, build func(boshValue) ([]string, error)) (int, error) {
	return runBOSHOpWith(ctx, j, step, onDeployment, build, boshHooks{})
}

// boshHooks is what an operation does beside its one command.
type boshHooks struct {
	// check, when set, reads the director before the command runs, and
	// its refusal keeps the command from running, as errNothingToRun does
	// with success. target is the flag that names the director.
	check func(ctx context.Context, ask genesisAsk, target string) error

	// hear, when set, takes each line of genesis's output, and worked says
	// afterwards whether a command that exited with 0 did its work.
	hear   func(line string)
	worked func() error
}

// runBOSHOpWith is runBOSHOp with the operation's hooks.
func runBOSHOpWith(ctx context.Context, j Job, step string, onDeployment bool, build func(boshValue) ([]string, error), hooks boshHooks) (int, error) {
	refuse := func(err error) (int, error) {
		return 1, j.Log("stderr", step+": "+err.Error())
	}

	args, err := build(os.Getenv)
	if err != nil {
		return refuse(err)
	}

	env := os.Getenv(envGenesisEnv)

	err = boshBlocOwns(env)
	if err != nil {
		return refuse(err)
	}

	run := hostGenesisRun(step, args, boshOpBudget)
	run.kind = directorKind

	// The check only reports, and the cancel of a task has to run beside the
	// run that holds the lock. Every other operation takes it.
	if step != verbBOSHCloudCheck && step != verbBOSHTaskCancel {
		run.claim = hostEnvLocks().claim
	}

	if onDeployment {
		run.kind, err = boshDeploymentKind(env, os.Getenv(envBOSHDeployment))
		if err != nil {
			return refuse(err)
		}
	}

	target := "--self"
	if onDeployment {
		target = "--parent"
	}

	if hooks.check != nil {
		run.check = func(ctx context.Context, ask genesisAsk) error { return hooks.check(ctx, ask, target) }
	}

	explainBOSH(&run, target)

	if hooks.hear != nil {
		heard, explain := run.heard, run.explain
		run.heard = func(line string) { heard(line); hooks.hear(line) }
		run.explain = func(ctx context.Context, code int, ask genesisAsk) error {
			if code == 0 {
				return hooks.worked()
			}

			return explain(ctx, code, ask)
		}
	}

	return run.run(ctx, j)
}

// boshBlocOwns refuses an environment that is not one of the host's bloc,
// since a deployments directory may hold the environments of other blocs.
func boshBlocOwns(env string) error {
	bloc, err := boshBloc()
	if err != nil {
		return err
	}

	if !blocenv.Owns(bloc, env) {
		return errors.New("the environment is not one of the bloc this host serves")
	}

	return nil
}

// boshBloc is the bloc this host serves.
func boshBloc() (string, error) {
	bloc := os.Getenv(envBloc)
	if bloc != "" {
		return bloc, nil
	}

	bloc, err := HostBloc()
	if err != nil {
		return "", errors.New("the bloc this host serves cannot be read from its enrollment")
	}

	return bloc, nil
}

// boshDeploymentKind reads the deployment type from a deployment's name,
// which Genesis forms as the environment's name, a dash, and the type.
func boshDeploymentKind(env, deployment string) (string, error) {
	kind, ok := strings.CutPrefix(deployment, env+"-")
	if !ok || !boshErrandName.MatchString(kind) {
		return "", errors.New("the request names no deployment that the environment made")
	}

	return kind, nil
}

// The bosh.recreate verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.recreate", cancelBudget: boshOpBudget, run: runBOSHRecreate})

func runBOSHRecreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.recreate", true, boshRecreateArgs)
}

// The bosh.recreate-fix verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.recreate-fix", cancelBudget: boshOpBudget, run: runBOSHRecreateFix})

func runBOSHRecreateFix(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.recreate-fix", true, boshRecreateFixArgs)
}

// The bosh.start verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.start", cancelBudget: boshOpBudget, run: runBOSHStart})

func runBOSHStart(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.start", true, boshStartArgs)
}

// The bosh.stop verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.stop", cancelBudget: boshOpBudget, run: runBOSHStop})

func runBOSHStop(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.stop", true, boshStopArgs)
}

// The bosh.restart verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.restart", cancelBudget: boshOpBudget, run: runBOSHRestart})

func runBOSHRestart(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.restart", true, boshRestartArgs)
}

// The bosh.errand verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.errand", cancelBudget: boshOpBudget, run: runBOSHErrand})

func runBOSHErrand(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.errand", true, boshErrandArgs)
}

// verbBOSHCloudCheck is the verb that reports what is wrong with a
// deployment and repairs nothing.
const verbBOSHCloudCheck = "bosh.cloudcheck"

// The bosh.cloudcheck verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: verbBOSHCloudCheck, cancelBudget: boshOpBudget, run: runBOSHCloudCheck})

func runBOSHCloudCheck(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, verbBOSHCloudCheck, true, boshCloudCheckArgs)
}

// The bosh.cloudcheck-fix verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.cloudcheck-fix", cancelBudget: boshOpBudget, run: runBOSHCloudCheckFix})

func runBOSHCloudCheckFix(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.cloudcheck-fix", true, boshCloudCheckFixArgs)
}

// The bosh.cleanup verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.cleanup", cancelBudget: boshOpBudget, run: runBOSHCleanup})

func runBOSHCleanup(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.cleanup", false, boshCleanupArgs)
}

// The bosh.resurrection verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.resurrection", cancelBudget: boshOpBudget, run: runBOSHResurrection})

func runBOSHResurrection(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.resurrection", false, boshResurrectionArgs)
}

// The bosh.configs-upload verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.configs-upload", cancelBudget: boshOpBudget, run: runBOSHConfigsUpload})

func runBOSHConfigsUpload(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.configs-upload", false, boshConfigsUploadArgs)
}

// The bosh.upload-release verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.upload-release", cancelBudget: boshOpBudget, run: runBOSHUploadRelease})

func runBOSHUploadRelease(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.upload-release", false, boshUploadReleaseArgs)
}

// The bosh.upload-stemcell verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.upload-stemcell", cancelBudget: boshOpBudget, run: runBOSHUploadStemcell})

func runBOSHUploadStemcell(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.upload-stemcell", false, boshUploadStemcellArgs)
}
