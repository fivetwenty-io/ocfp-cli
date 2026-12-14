//go:build unix

package jobexec

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// shieldEnvFile reads the SHIELD env file the run rendered.
func shieldEnvFile(t *testing.T, f *servicesFake) []byte {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.repos, "shield", testBlocBloc+"-mgmt.yml")) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	return data
}

// A request that names an agent-excluded deployment on a bloc whose
// config names none renders SHIELD's env file with that deployment alone,
// and checks the director's runtime config for it.
func TestServicesMgmtCreateExcludesTheRequestsDeploymentFromScratch(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.s.agentExcludedRequest = "core-a"
	f.write(t, "config.json", shieldAgentConfig(t, "    deployments:\n    - "+testBlocBloc+"-mgmt-shield\n    - core-a\n"))

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if data := shieldEnvFile(t, f); !bytes.Contains(data, []byte("  agent_excluded_deployments:\n    - core-a\n")) {
		t.Errorf("SHIELD's env file is %q", data)
	}

	if !slices.Contains(f.lines(t, "calls"), "shield bosh config --type=runtime --name="+testBlocBloc+"-mgmt.shield.agent --json") {
		t.Errorf("the run did not read the agent's runtime config: %q", f.lines(t, "calls"))
	}
}

// A request's deployment joins the operator's own entries after them,
// a deployment both name is listed once, and the bloc's list is left as
// the operator wrote it.
func TestServicesMgmtCreateAddsTheRequestsDeploymentBesideTheOperators(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.agentExcluded = []string{"lab-a", "core-a"}
	f.s.agentExcludedRequest = "core-a,core-b"
	f.write(t, "config.json", shieldAgentConfig(t, "    deployments:\n    - "+testBlocBloc+"-mgmt-shield\n    - lab-a\n    - core-a\n    - core-b\n"))

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if data := shieldEnvFile(t, f); !bytes.Contains(data, []byte("  agent_excluded_deployments:\n    - lab-a\n    - core-a\n    - core-b\n")) {
		t.Errorf("SHIELD's env file is %q", data)
	}

	if !slices.Equal(f.agentExcluded, []string{"lab-a", "core-a"}) {
		t.Errorf("the bloc's list changed to %q", f.agentExcluded)
	}
}

// A run again with the same request renders the same SHIELD env file, so
// a rerun neither grows the list nor changes the file.
func TestServicesMgmtUpdateKeepsTheAgentExcludeTheSame(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.agentExcluded = []string{"lab-a"}
	f.s.agentExcludedRequest = "core-a"
	f.write(t, "config.json", shieldAgentConfig(t, "    deployments:\n    - "+testBlocBloc+"-mgmt-shield\n    - lab-a\n    - core-a\n"))

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	first := shieldEnvFile(t, f)

	code, got = runServices(t, f, servicesMgmtUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if second := shieldEnvFile(t, f); !bytes.Equal(first, second) {
		t.Errorf("the rerun changed SHIELD's env file from %q to %q", first, second)
	}

	if !bytes.Contains(first, []byte("  agent_excluded_deployments:\n    - lab-a\n    - core-a\n")) {
		t.Errorf("SHIELD's env file is %q", first)
	}
}

// A malformed request is refused at the render, before any env file is
// written or any deploy runs.
func TestServicesMgmtCreateRefusesAMalformedAgentExclude(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.s.agentExcludedRequest = "core-*"

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, "render", "SERVICES_CONFIG_MISSING")

	if _, err := os.Stat(filepath.Join(f.repos, "shield", testBlocBloc+"-mgmt.yml")); !os.IsNotExist(err) {
		t.Errorf("SHIELD's env file was written: %v", err)
	}
}
