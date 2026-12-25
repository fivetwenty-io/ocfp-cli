package commands

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/state"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
)

// tdcNukePVE is a cluster that holds one security group of the bloc and one of
// another bloc.
func tdcNukePVE() *tdcPVE {
	fake := newTdcPVE()
	fake.data["/cluster/firewall/groups"] = []interface{}{
		map[string]interface{}{"group": "lab-one-bosh"},
		map[string]interface{}{"group": "lab-two-bosh"},
	}

	return fake
}

// A nuke leaves the bloc's security groups, key pairs, and everything else it
// has no way to delete, so its plan names them. Nothing about them changes.
func TestTeardownCommand_NukeNamesWhatItLeaves(t *testing.T) {
	recorded := []*state.Resource{
		tdcSecurityGroup(),
		{ID: "lab-one-key", Type: "keypair", Name: "lab-one-key", Provider: "pve"},
		{ID: "lab-one-blobs", Type: "bucket", Name: "lab-one-blobs", Provider: "pve"},
	}

	for _, output := range []string{"table", "json", "yaml"} {
		for _, last := range []string{"--dry-run", "--empty"} {
			t.Run(output+last, func(t *testing.T) {
				fake := tdcNukePVE()

				out, err := tdcRun(t, fake, "", recorded, "--nuke", "--force", "--output", output, last)
				if err != nil {
					t.Fatalf("teardown: %v", err)
				}

				for _, want := range []string{"Left in place", "lab-one-bosh", "cloud and state file", "lab-one-key", "lab-one-blobs"} {
					if !strings.Contains(out, want) {
						t.Errorf("the plan doesn't mention %q:\n%s", want, out)
					}
				}

				if strings.Contains(out, "lab-two") {
					t.Errorf("the plan names another bloc's security group:\n%s", out)
				}

				// The command's closing line follows the plan.
				if output == "json" {
					var plan ui.Table
					if err = json.NewDecoder(strings.NewReader(out)).Decode(&plan); err != nil {
						t.Errorf("the plan isn't JSON: %v\n%s", err, out)
					}
				}

				if changes := fake.changed(); len(changes) != 0 {
					t.Errorf("the nuke changed %v", changes)
				}
			})
		}
	}
}

// Finding none is worth saying too, along with where teardown looked.
func TestTeardownCommand_NukeSaysWhereItLooked(t *testing.T) {
	out, err := tdcRun(t, newTdcPVE(), "", nil, "--nuke", "--force", "--dry-run")
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}

	for _, want := range []string{"security_group", "keypair", "none found", "Proxmox keeps no key pairs"} {
		if !strings.Contains(out, want) {
			t.Errorf("the plan doesn't mention %q:\n%s", want, out)
		}
	}
}

func TestTeardownCommand_NukeFailsWhenSecurityGroupsCannotBeListed(t *testing.T) {
	fake := newTdcPVE()
	fake.status["/cluster/firewall/groups"] = http.StatusInternalServerError

	_, err := tdcRun(t, fake, "", nil, "--nuke", "--force", "--dry-run")
	if err == nil || !strings.Contains(err.Error(), "--skip security_group") {
		t.Fatalf("teardown error = %v, want one that names --skip security_group", err)
	}

	out, err := tdcRun(t, fake, "", nil, "--nuke", "--force", "--dry-run", "--skip", "security_group")
	if err != nil {
		t.Fatalf("teardown without security groups: %v", err)
	}

	if strings.Contains(out, "looked in the cloud") {
		t.Errorf("the plan speaks for security groups it didn't list:\n%s", out)
	}
}

// Only a nuke leaves things behind on purpose.
func TestTeardownCommand_PlainPlanHasNothingLeftInPlace(t *testing.T) {
	out, err := tdcRun(t, tdcNukePVE(), "", []*state.Resource{tdcSecurityGroup()}, "--dry-run")
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}

	if strings.Contains(out, "Left in place") {
		t.Errorf("a plain teardown says it leaves something:\n%s", out)
	}
}
