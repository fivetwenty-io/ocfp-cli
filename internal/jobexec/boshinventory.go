package jobexec

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// boshNameVersion is one release or stemcell by its name and version. The
// version has to be there, because bosh deletes every version of a release
// that is named without one.
var boshNameVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}/[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

func boshReleaseDeleteArgs(value boshValue) ([]string, error) {
	release := value(envBOSHRelease)
	if !boshNameVersion.MatchString(release) {
		return nil, errors.New("the request names no one release, as name/version, to delete")
	}

	return []string{"bosh", "--self", "delete-release", "-n", release}, nil
}

func boshStemcellDeleteArgs(value boshValue) ([]string, error) {
	stemcell := value(envBOSHStemcell)
	if !boshNameVersion.MatchString(stemcell) {
		return nil, errors.New("the request names no one stemcell, as name/version, to delete")
	}

	return []string{"bosh", "--self", "delete-stemcell", "-n", stemcell}, nil
}

// checkHeld returns a check that refuses, with what missing returns, unless
// the director's list holds want, which is a name/version.
func checkHeld(list, want string, missing func() *mgmtenv.Refusal) func(context.Context, genesisAsk, string) error {
	return func(ctx context.Context, ask genesisAsk, target string) error {
		rows, err := boshList(ctx, ask, target, list)
		if err != nil {
			return err
		}

		// bosh puts a star after a version that a deployment uses.
		held := slices.ContainsFunc(rows, func(r map[string]any) bool {
			return rowString(r, "name")+"/"+strings.TrimSuffix(rowString(r, "version"), "*") == want
		})
		if !held {
			return missing()
		}

		return nil
	}
}

// The bosh.release-delete verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.release-delete", cancelBudget: boshOpBudget, run: runBOSHReleaseDelete})

func runBOSHReleaseDelete(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOpWith(ctx, j, "bosh.release-delete", false, boshReleaseDeleteArgs,
		boshHooks{check: checkHeld("releases", os.Getenv(envBOSHRelease), refuseNoRelease)})
}

// The bosh.stemcell-delete verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.stemcell-delete", cancelBudget: boshOpBudget, run: runBOSHStemcellDelete})

func runBOSHStemcellDelete(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOpWith(ctx, j, "bosh.stemcell-delete", false, boshStemcellDeleteArgs,
		boshHooks{check: checkHeld("stemcells", os.Getenv(envBOSHStemcell), refuseNoStemcell)})
}

func refuseNoRelease() *mgmtenv.Refusal {
	return mgmtenv.Refuse(codeBOSHReleaseNotFound, "the director has no such release; read its releases again, and choose one of them")
}

func refuseNoStemcell() *mgmtenv.Refusal {
	return mgmtenv.Refuse(codeBOSHStemcellNotFound, "the director has no such stemcell; read its stemcells again, and choose one of them")
}
