//go:build unix

package jobexec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// beganDeploy is what a deploy prints that fails after BOSH began.
const beganDeploy = "Task 4242 | 10:00:00 | Creating missing vms: openbao/2\n"

func keptNodesFile(stateHome string) string {
	return filepath.Join(stateHome, "vault", testBlocBloc+"-mgmt", "nodes.json")
}

// wantKeptNodes fails unless the host with this state home keeps these nodes
// of the test bloc's vault.
func wantKeptNodes(t *testing.T, stateHome string, want ...string) {
	t.Helper()

	data, err := os.ReadFile(keptNodesFile(stateHome))
	if err != nil {
		t.Errorf("the host keeps no list of the vault's nodes: %v", err)

		return
	}

	var got struct {
		Kit   string   `json:"kit"`
		Nodes []string `json:"nodes"`
	}

	must(t, json.Unmarshal(data, &got))
	slices.Sort(got.Nodes)

	if got.Kit != "openbao" || !slices.Equal(got.Nodes, want) {
		t.Errorf("the host keeps the nodes %q of %s, want %q", got.Nodes, got.Kit, want)
	}
}

func writeKeptNodes(t *testing.T, stateHome, text string) {
	t.Helper()

	must(t, os.MkdirAll(filepath.Dir(keptNodesFile(stateHome)), 0o700))
	must(t, os.WriteFile(keptNodesFile(stateHome), []byte(text), 0o600))
}

// twoOfThree has the director list the vault with two of the nodes that the
// deploy leaves it with.
func twoOfThree(t *testing.T, f *vaultFake) {
	t.Helper()

	f.write(t, "deployments.json", f.read(t, "deploy-lists"))
	f.write(t, "vms.json", rows(`{"instance":"openbao/0","ips":"192.0.2.10"}`, `{"instance":"openbao/1","ips":"192.0.2.11"}`))
}

// A sealed vault can't say which nodes it has, and the director can be down
// with it, so the job leaves the list on the host for ocfp vault unseal.
func TestVaultCreateKeepsTheVaultsNodesOnTheHost(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)

	code, got := runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantKeptNodes(t, f.state, "192.0.2.10", "192.0.2.11", "192.0.2.12")
}

// A deploy that fails can have added a node first. The record of the last good
// deploy doesn't name that one, so the host's list has to.
func TestVaultCreateKeepsTheNodesThatAFailedDeployAdded(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	twoOfThree(t, f)
	writeKeptNodes(t, f.state, `{"kit":"openbao","nodes":["192.0.2.9"]}`)
	f.write(t, "fail-deploy", beganDeploy)
	f.write(t, "fail-adds", "")

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepDeploy, blocenv.CodeVaultDeployFailed)

	// The list only grows, so the old address stays in it.
	wantKeptNodes(t, f.state, "192.0.2.10", "192.0.2.11", "192.0.2.12", "192.0.2.9")
}

// A failed deploy stays the reason that the job failed, whatever the director
// answers after it.
func TestVaultCreateNamesTheFailedDeployWhenTheListFailsToo(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	twoOfThree(t, f)
	f.write(t, "fail-deploy", beganDeploy)
	f.write(t, "fail-adds", "")
	f.write(t, "deploy-vms", "not JSON")

	code, got := runVault(t, f)
	wantRefused(t, code, got, blocStepDeploy, blocenv.CodeVaultDeployFailed)
	wantWarning(t, got, blocStepDeploy, "ocfp vault unseal")
	wantKeptNodes(t, f.state, "192.0.2.10", "192.0.2.11")
}

// A run that reaches a sealed vault goes by the director's list, and it leaves
// the same list for the holders even when it can't open the vault itself.
func TestVaultCreateLeavesTheHoldersTheListOfASealedVault(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	f.write(t, "deployments.json", f.read(t, "deploy-lists"))
	f.write(t, "vms.json", f.read(t, "deploy-vms"))
	f.write(t, "shares-held", "")
	writeKeptNodes(t, f.state, `{"kit":"openbao","nodes":["192.0.2.10"]}`)

	for ip := range f.seals {
		f.seals[ip] = sealState{Initialized: true, Sealed: true}
	}

	f.stuck = []string{"192.0.2.11"}

	code, got := runVault(t, f)
	wantRefused(t, code, got, vaultStepUnseal, blocenv.CodeVaultUnsealFailed)
	wantKeptNodes(t, f.state, "192.0.2.10", "192.0.2.11", "192.0.2.12")
}

// A list that can't be read may name a node that the director no longer lists,
// so the job says so once and leaves the file as it is.
func TestVaultCreateNeverReplacesANodeListThatItCannotRead(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	writeKeptNodes(t, f.state, "{")

	code, got := runVault(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	data, err := os.ReadFile(keptNodesFile(f.state))
	if err != nil || string(data) != "{" {
		t.Errorf("the file holds %q, %v", data, err)
	}

	n := 0

	for _, e := range got.events {
		if e.Kind == progress.EventWarning && strings.Contains(e.Message, "--node") {
			n++
		}
	}

	if n != 1 {
		t.Errorf("%d warnings send a person to ocfp vault unseal --node, want 1", n)
	}
}

// A bloc whose vault was made before the list existed gets one when it
// migrates.
func TestVaultMigrateKeepsTheVaultsNodesOnTheHost(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)

	code, recs, _ := runMigrate(t, f)
	if code != 0 {
		t.Fatalf("migrate = %d with logs %v", code, recs.logs)
	}

	wantKeptNodes(t, f.state, "192.0.2.10", "192.0.2.11")
}
