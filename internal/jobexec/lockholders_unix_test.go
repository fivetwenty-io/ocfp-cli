//go:build unix

package jobexec

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// holdAsAChange holds what a job that changes the environment name of the
// deployment type kind holds, through the same claim that such a job makes. It
// returns what gives the hold back, which the test's end does otherwise.
func holdAsAChange(t *testing.T, stateHome, kind, name string) func() {
	t.Helper()

	l := envLocks{stateHome: stateHome, procs: func() ([]mgmtProc, error) { return nil, nil }}

	release, err := l.claim(context.Background(), genesisTarget{name: name, dir: filepath.Join(t.TempDir(), kind)})
	must(t, err)

	release = sync.OnceFunc(release)
	t.Cleanup(release)

	return release
}

// failureOf is what the step that failed says.
func failureOf(r mgmtRecords) string {
	for _, e := range r.events {
		if e.Kind == progress.EventStepFinished && e.Outcome == outcomeFailed {
			return e.Message
		}
	}

	return ""
}

// A job that changes an environment shares the lock that the verbs of that
// environment take alone, so a verb that cannot take it does not know which
// job holds it.
func TestAHeldEnvLockIsNotCalledAnotherRunOfTheVerb(t *testing.T) {
	t.Parallel()

	const ocf, mgmt = testBlocBloc + "-ocf", testBlocBloc + "-mgmt"

	for name, tc := range map[string]struct {
		env string
		run func(t *testing.T) mgmtRecords
	}{
		"ocf update": {ocf, func(t *testing.T) mgmtRecords {
			t.Helper()

			f := ocfBuiltFake(t)
			holdAsAChange(t, f.state, directorKind, ocf)
			_, got := updateOCF(t, f)

			return got
		}},
		"vault create": {mgmt, func(t *testing.T) mgmtRecords {
			t.Helper()

			f := vaultFakeWith(t)
			holdAsAChange(t, f.state, "vault", mgmt)
			_, got := runVault(t, f)

			return got
		}},
		"cf create": {ocf, func(t *testing.T) mgmtRecords {
			t.Helper()

			f := cfFakeWith(t)
			holdAsAChange(t, f.state, "cf", ocf)
			_, got := runCF(t, f, verbCFCreate)

			return got
		}},
		"services mgmt": {mgmt, func(t *testing.T) mgmtRecords {
			t.Helper()

			f := servicesFakeWith(t)
			holdAsAChange(t, f.state, "blacksmith", mgmt)
			_, got := runServices(t, f, servicesMgmtTier)

			return got
		}},
		"stratos deploy": {ocf, func(t *testing.T) mgmtRecords {
			t.Helper()

			f := stratosFakeWith(t)
			holdAsAChange(t, f.state, "cf", ocf)
			_, got := runStratos(t, f)

			return got
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			want := "another job on this host holds the lock of " + tc.env + ", and this run can't tell which job"
			if msg := failureOf(tc.run(t)); !strings.HasSuffix(msg, want) {
				t.Errorf("the refusal %q, want it to end %q", msg, want)
			}
		})
	}
}
