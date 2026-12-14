package jobexec

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// The request's agent-excluded deployments join the bloc config's own:
// the bloc's entries first, as the operator wrote them, then each of the
// request's that the bloc does not already hold, each once. A run merged
// again from the same inputs gives the same list, and the bloc's list is
// never changed in place.
func TestAgentExcludedMergesTheRequest(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		bloc    []string
		request string
		want    []string
	}{
		"from scratch":        {nil, "core-a", []string{"core-a"}},
		"no request":          {[]string{"lab-a"}, "", []string{"lab-a"}},
		"neither":             {nil, "", nil},
		"beside the operator": {[]string{"lab-a", "lab-b"}, "core-a", []string{"lab-a", "lab-b", "core-a"}},
		"one the bloc holds":  {[]string{"core-a", "lab-a"}, "core-a", []string{"core-a", "lab-a"}},
		"a list":              {[]string{"lab-a"}, "core-a,lab-a, core-b ,core-a", []string{"lab-a", "core-a", "core-b"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			bloc := slices.Clip(slices.Clone(tc.bloc))
			before := slices.Clone(bloc)

			got, err := agentExcluded(bloc, tc.request)
			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(got, tc.want) {
				t.Errorf("agentExcluded = %q, want %q", got, tc.want)
			}

			again, err := agentExcluded(got, tc.request)
			if err != nil || !slices.Equal(again, got) {
				t.Errorf("merged again = %q, %v; want %q", again, err, got)
			}

			if !slices.Equal(bloc, before) {
				t.Errorf("the bloc's list changed to %q", bloc)
			}
		})
	}
}

// A request entry that no deployment's name holds, such as a glob, is
// refused before anything is rendered, and the refusal names the request
// variable and never the value.
func TestAgentExcludedRefusesAMalformedRequest(t *testing.T) {
	t.Parallel()

	for _, request := range []string{"core-*", "a b", "a/b", ",", "a,,b", "core-a,", " ", "a\tb"} {
		_, err := agentExcluded([]string{"lab-a"}, request)

		var r *mgmtenv.Refusal
		if !errors.As(err, &r) || r.Code != blocenv.CodeServicesConfigMissing {
			t.Errorf("%q: err = %v, want %s", request, err, blocenv.CodeServicesConfigMissing)

			continue
		}

		if !strings.Contains(err.Error(), envShieldAgentExcluded) {
			t.Errorf("%q: the refusal %q does not name the variable", request, err)
		}
	}
}

// The request's agent-excluded deployments reach the verb process, and
// nothing else a request names does.
func TestAgentExcludedRidesTheRequestEnv(t *testing.T) {
	t.Parallel()

	if envShieldAgentExcluded != "OCFP_SHIELD_AGENT_EXCLUDED" {
		t.Fatalf("the variable is %q", envShieldAgentExcluded)
	}

	got := passedEnv(map[string]string{"PATH": "/evil", envShieldAgentExcluded: "core-a"})
	if want := []string{envShieldAgentExcluded + "=core-a"}; !slices.Equal(got, want) {
		t.Errorf("passedEnv = %q, want %q", got, want)
	}
}
