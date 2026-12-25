package leftover_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// answers answers each path with JSON, as fakePVE does, and records the
// parameters it was asked with.
type answers struct {
	fakePVE

	params map[string]map[string]interface{}
}

func answering(paths map[string]string) *answers {
	return &answers{fakePVE: fakePVE{paths: paths}, params: map[string]map[string]interface{}{}}
}

func (a *answers) GetCtx(ctx context.Context, path string, params map[string]interface{}) (interface{}, error) {
	a.params[path] = params

	return a.fakePVE.GetCtx(ctx, path, params)
}

func TestDeployedFindsTheVMsOfOneDeployment(t *testing.T) {
	t.Parallel()

	g := answering(map[string]string{"/cluster/resources": `[
		{"type":"qemu","node":"pve1","vmid":3200,"status":"unknown","tags":"bosh-cpi;deployment--lab-one-mgmt-bosh;director--bosh-init"},
		{"type":"qemu","node":"pve2","vmid":"3201","status":"stopped","tags":"Deployment--Lab-One-Mgmt-Bosh"},
		{"type":"qemu","node":"pve1","vmid":3202,"status":"running","tags":"deployment--lab-one-mgmt-openbao;director--lab-one-mgmt"},
		{"type":"qemu","node":"pve1","vmid":3203,"status":"running","tags":"deployment--lab-one-mgmt-bosh-2"},
		{"type":"lxc","node":"pve1","vmid":3204,"status":"running","tags":"deployment--lab-one-mgmt-bosh"},
		{"type":"qemu","node":"pve1","vmid":3205,"status":"running"}
	]`})

	got, err := leftover.Deployed(context.Background(), g, "lab-one-mgmt-bosh")
	if err != nil {
		t.Fatal(err)
	}

	if want := []leftover.VM{{VMID: "3200", Node: "pve1"}, {VMID: "3201", Node: "pve2"}}; !slices.Equal(got, want) {
		t.Errorf("Deployed = %v, want %v", got, want)
	}

	if g.params["/cluster/resources"]["type"] != "vm" {
		t.Errorf("asked with %v, want only the guests", g.params["/cluster/resources"])
	}
}

// The CPI writes a hyphen for what a tag may not hold and trims
// the hyphens at its ends, and Proxmox VE stores the tag in lower case.
func TestDeployedAsksForTheTagAsProxmoxStoresIt(t *testing.T) {
	t.Parallel()

	g := answering(map[string]string{"/cluster/resources": `[
		{"type":"qemu","node":"pve1","vmid":3200,"status":"running","tags":"bosh-cpi;deployment--lab-one-mgmt-bosh"},
		{"type":"qemu","node":"pve1","vmid":3201,"status":"running","tags":"bosh-cpi;deployment--labone-mgmt-bosh"}
	]`})

	for _, name := range []string{"lab-one-mgmt-bosh", "Lab-One-mgmt-bosh", "lab_one-mgmt-bosh", "LAB.ONE-mgmt-bosh", "_lab one-mgmt-bosh_"} {
		got, err := leftover.Deployed(context.Background(), g, name)
		if err != nil {
			t.Fatal(err)
		}

		if want := []leftover.VM{{VMID: "3200", Node: "pve1"}}; !slices.Equal(got, want) {
			t.Errorf("Deployed(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestDeployedFindsNoneOnAnEmptyCluster(t *testing.T) {
	t.Parallel()

	got, err := leftover.Deployed(context.Background(), answering(map[string]string{"/cluster/resources": `[]`}), "lab-one-mgmt-bosh")
	if err != nil || len(got) != 0 {
		t.Errorf("Deployed = %v, %v", got, err)
	}
}

// A list that did not come back, or that makes no sense, never reads as a
// cluster without the VM.
func TestAnUnreadListIsNeverAnEmptyOne(t *testing.T) {
	t.Parallel()

	for name, paths := range map[string]map[string]string{
		"failed":            {},
		"no answer":         {"/cluster/resources": `null`, "/access/permissions": `null`},
		"another shape":     {"/cluster/resources": `{"vms":[]}`, "/access/permissions": `[]`},
		"a VM with no ID":   {"/cluster/resources": `[{"type":"qemu","node":"pve1","tags":"deployment--d"}]`, "/access/permissions": `{"/vms":1}`},
		"a VM on no node":   {"/cluster/resources": `[{"type":"qemu","vmid":7,"tags":"deployment--d"}]`, "/access/permissions": `"no"`},
		"a node's bad name": {"/cluster/resources": `[{"type":"qemu","vmid":7,"node":"a\nb","tags":"deployment--d"}]`, "/access/permissions": `7`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			vms, err := leftover.Deployed(context.Background(), answering(paths), "d")
			if !errors.Is(err, leftover.ErrRead) || vms != nil {
				t.Errorf("Deployed = %v, %v, want ErrRead", vms, err)
			}

			if err != nil && strings.Contains(err.Error(), serverSecret) {
				t.Errorf("the error repeats what the server said: %v", err)
			}

			all, err := leftover.SeesEveryVM(context.Background(), answering(paths))
			if !errors.Is(err, leftover.ErrRead) || all {
				t.Errorf("SeesEveryVM = %v, %v, want ErrRead", all, err)
			}
		})
	}
}

func TestSeesEveryVMNeedsTheRightOnEveryVM(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]bool{
		`{"/vms":{"VM.Audit":1,"VM.Allocate":1}}`: true,
		`{"/vms":{"VM.Audit":"1"}}`:               true,
		`{"/vms":{"VM.Audit":true}}`:              true,
		`{"/vms":{"VM.Audit":0}}`:                 false,
		`{"/vms":{"VM.Allocate":1}}`:              false,
		`{"/vms/100":{"VM.Audit":1}}`:             false,
		`{}`:                                      false,
	} {
		g := answering(map[string]string{"/access/permissions": body})

		got, err := leftover.SeesEveryVM(context.Background(), g)
		if err != nil || got != want {
			t.Errorf("%s: SeesEveryVM = %v, %v, want %v", body, got, err, want)
		}

		if g.params["/access/permissions"]["path"] != "/vms" {
			t.Errorf("asked with %v, want the path of every VM", g.params["/access/permissions"])
		}
	}
}
