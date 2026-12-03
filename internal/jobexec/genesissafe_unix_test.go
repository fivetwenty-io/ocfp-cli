//go:build unix

package jobexec

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// tidyBeforeGenesis is a safe tidy that answers dropped and err, and fails
// the test when genesis has already run by the time it is called.
func tidyBeforeGenesis(t *testing.T, ran func() bool, dropped []string, err error) (safeTidy, *int) {
	t.Helper()

	calls := 0

	return func(context.Context) ([]string, error) {
		calls++

		if ran() {
			t.Error("genesis ran before the safe targets were tidied")
		}

		return dropped, err
	}, &calls
}

// Genesis refuses every command while two safe targets share a URL, so a
// genesis verb removes a redundant target before genesis starts, and says
// which it removed. A tidy that fails leaves genesis to run and to refuse
// in its own words, and the verb says what it could not remove.
func TestGenesisRunTidiesSafeTargetsFirst(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		dropped []string
		err     error
		want    []string
	}{
		"one removed": {dropped: []string{"lab-inception-local"}, want: []string{"lab-inception-local"}},
		"none":        {},
		"a failed delete": {
			dropped: []string{"a-inception-local"}, err: errors.New("deleting safe target b-inception-local: exit status 1"),
			want: []string{"a-inception-local", "b-inception-local"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "lab-a", map[string][]string{"ocf": {"lab-a"}})

			var calls *int

			f.r.tidy, calls = tidyBeforeGenesis(t, func() bool { return f.ran(t) }, tc.dropped, tc.err)
			j, buf := newTestJob(t)

			if code, err := f.r.run(t.Context(), j); err != nil || code != 0 {
				t.Fatalf("run = %d, %v, want 0", code, err)
			}

			if *calls != 1 || !f.ran(t) {
				t.Fatalf("tidy ran %d times and genesis ran %v, want once and true", *calls, f.ran(t))
			}

			warnings := warningsOf(t, buf)
			if len(warnings) != len(tc.want) {
				t.Fatalf("warnings %q, want one each for %q", warnings, tc.want)
			}

			for i, target := range tc.want {
				if !strings.Contains(warnings[i], target) {
					t.Errorf("warning %q does not name %s", warnings[i], target)
				}
			}
		})
	}
}

// genesis.info tidies the targets the same way, once, before its first
// genesis.
func TestGenesisInfoTidiesSafeTargetsFirst(t *testing.T) {
	t.Parallel()

	g := deploymentsWith(t, map[string][]string{"ocf": {"lab-a", "lab-b"}})

	var calls *int

	g.tidy, calls = tidyBeforeGenesis(t, func() bool { return false }, []string{"lab-inception-local"}, nil)
	j, buf := newTestJob(t)

	if code, err := g.run(t.Context(), j); err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	if *calls != 1 {
		t.Fatalf("tidy ran %d times, want once", *calls)
	}

	got := outputOf(t, buf)
	if !slices.Contains(got, "stdout: lab-b info in ocf") {
		t.Errorf("output %q lacks genesis's report", got)
	}

	if w := warningsOf(t, buf); len(w) != 1 || !strings.Contains(w[0], "lab-inception-local") {
		t.Errorf("warnings %q, want one naming the removed target", w)
	}
}
