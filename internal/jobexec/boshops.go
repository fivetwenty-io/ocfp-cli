package jobexec

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// The request variables the BOSH operation verbs read, beside the
// environment's name.
const (
	envBOSHInstance     = "OCFP_BOSH_INSTANCE"
	envBOSHErrand       = "OCFP_BOSH_ERRAND"
	envBOSHCleanupAll   = "OCFP_BOSH_CLEANUP_ALL"
	envBOSHResurrection = "OCFP_BOSH_RESURRECTION"
	envBOSHConfigType   = "OCFP_BOSH_CONFIG_TYPE"
	envBOSHUploadURL    = "OCFP_BOSH_UPLOAD_URL"
	envBOSHUploadSHA1   = "OCFP_BOSH_UPLOAD_SHA1"
)

// boshOpEnvNames are the request variables of the BOSH operation verbs.
func boshOpEnvNames() []string {
	return []string{envBOSHInstance, envBOSHErrand, envBOSHCleanupAll, envBOSHResurrection, envBOSHConfigType, envBOSHUploadURL, envBOSHUploadSHA1}
}

// boshOpBudget is how long a BOSH operation has to stop once a cancel
// arrives.
const boshOpBudget = 60 * time.Second

// maxBOSHUploadURL bounds the URL of a release or a stemcell to upload.
const maxBOSHUploadURL = 1024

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

func boshRecreateArgs(value boshValue) ([]string, error) {
	instance := value(envBOSHInstance)

	switch {
	case instance == "":
		return []string{"bosh", "--parent", "recreate", "-n"}, nil
	case !boshInstanceName.MatchString(instance):
		return nil, errors.New("the instance to recreate is not an instance group or a group/id")
	}

	return []string{"bosh", "--parent", "recreate", "-n", instance}, nil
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
// OCFP_GENESIS_ENV names, against the host it runs on.
func runBOSHOp(ctx context.Context, j Job, step string, build func(boshValue) ([]string, error)) (int, error) {
	args, err := build(os.Getenv)
	if err != nil {
		return 1, j.Log("stderr", step+": "+err.Error())
	}

	return hostGenesisRun(step, args, boshOpBudget).run(ctx, j)
}

// The bosh.recreate verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.recreate", cancelBudget: boshOpBudget, run: runBOSHRecreate})

func runBOSHRecreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.recreate", boshRecreateArgs)
}

// The bosh.errand verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.errand", cancelBudget: boshOpBudget, run: runBOSHErrand})

func runBOSHErrand(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.errand", boshErrandArgs)
}

// The bosh.cloudcheck verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.cloudcheck", cancelBudget: boshOpBudget, run: runBOSHCloudCheck})

func runBOSHCloudCheck(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.cloudcheck", boshCloudCheckArgs)
}

// The bosh.cloudcheck-fix verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.cloudcheck-fix", cancelBudget: boshOpBudget, run: runBOSHCloudCheckFix})

func runBOSHCloudCheckFix(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.cloudcheck-fix", boshCloudCheckFixArgs)
}

// The bosh.cleanup verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.cleanup", cancelBudget: boshOpBudget, run: runBOSHCleanup})

func runBOSHCleanup(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.cleanup", boshCleanupArgs)
}

// The bosh.resurrection verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.resurrection", cancelBudget: boshOpBudget, run: runBOSHResurrection})

func runBOSHResurrection(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.resurrection", boshResurrectionArgs)
}

// The bosh.configs-upload verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.configs-upload", cancelBudget: boshOpBudget, run: runBOSHConfigsUpload})

func runBOSHConfigsUpload(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.configs-upload", boshConfigsUploadArgs)
}

// The bosh.upload-release verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.upload-release", cancelBudget: boshOpBudget, run: runBOSHUploadRelease})

func runBOSHUploadRelease(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.upload-release", boshUploadReleaseArgs)
}

// The bosh.upload-stemcell verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.upload-stemcell", cancelBudget: boshOpBudget, run: runBOSHUploadStemcell})

func runBOSHUploadStemcell(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOp(ctx, j, "bosh.upload-stemcell", boshUploadStemcellArgs)
}
