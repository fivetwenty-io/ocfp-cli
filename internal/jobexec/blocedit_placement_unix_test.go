//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

const placementFile = `blocs:
  ocfp-lab-y:
    name: ocfp-lab-y
    provider: pve
    api_endpoint: https://pve.example.test:8006/api2/json
    auth_token: tok-id-value
    token_secret: tok-secret-value
    nodes:
      - pve1 # the old one
    vm_storage: local-lvm   # fast
    vmid_range_start: 1000
    vmid_range_end: 1999
    bastion:
      flavor: bastion
    deployments:
      url: https://git.example.test/deployments.git
      bosh: dev
      cf:
        mode: dev
    network:
      cidr: 10.20.0.0/16
  ocfp-lab-z:
    name: ocfp-lab-z
    provider: pve
    api_endpoint: https://pve.example.test:8006/api2/json
    vmid_range_start: 3000
    vmid_range_end: 3999
  ocfp-lab-far:
    name: ocfp-lab-far
    provider: pve
    api_endpoint: https://other.example.test:8006/api2/json
`

func wantShown(t *testing.T, f *editFake, section, key, want string) {
	t.Helper()

	s := f.section(t, section)
	i := slices.IndexFunc(s.Fields, func(b BlocField) bool { return b.Key == key })

	got := ""
	if i >= 0 {
		got = s.Fields[i].Value + strings.Join(s.Fields[i].List, " ")
	}

	if got != want {
		t.Errorf("%s.%s = %q, want %q", section, key, got, want)
	}
}

func TestBlocConfigSetAccessChangesWhereMachinesGo(t *testing.T) {
	f := editFakeWith(t, placementFile)

	for _, c := range []struct{ name, before, after, key, want string }{
		{"nodes", "pve1", "pve1,pve2", "nodes", "pve1 pve2"},
		{"pin_az_nodes", "true", "false", "pin_az_nodes", "false"},
		{"vm_storage", "local-lvm", "ceph", "vm_storage", "ceph"},
		{"disk_storage", "none", "ceph", "disk_storage", "ceph"},
		{"disk_storage_type", "none", "rbd", "disk_storage_type", "rbd"},
		{"stemcell_storage", "none", "local", "stemcell_storage", "local"},
		{"iso_storage", "none", "local", "iso_storage", "local"},
		{"template_bridge", "none", "vmbr2", "template_bridge", "vmbr2"},
		{"disk_storage", "ceph", "none", "disk_storage", ""},
		{"vmid_range", "1000-1999", "6000-6999", "vmid_range_start", "6000"},
	} {
		code, got := f.access(t, "provider", c.name, c.before, c.after)
		if code != 0 {
			t.Fatalf("%s: exit code %d: %q", c.name, code, got.logs)
		}

		wantShown(t, f, "provider", c.key, c.want)
	}

	wantShown(t, f, "provider", "vmid_range_end", "6999")

	for _, keep := range []string{"- pve1 # the old one", "vm_storage: ceph   # fast", "token_secret: tok-secret-value"} {
		if !strings.Contains(f.read(t), keep) {
			t.Errorf("the file lacks %q:\n%s", keep, f.read(t))
		}
	}
}

func TestBlocConfigSetAccessRefusesAPlacement(t *testing.T) {
	for name, c := range map[string]struct{ field, before, after, code, says string }{
		"endpoint":     {"api_endpoint", "none", "x", blocenv.CodeBlocConfigFieldRefused, ""},
		"cpiHost":      {"cpi_host", "none", "x", blocenv.CodeBlocConfigFieldRefused, ""},
		"verify":       {"verify_ssl", "false", "true", blocenv.CodeBlocConfigFieldRefused, ""},
		"startAbove":   {"vmid_range", "1000-1999", "7000-6000", blocenv.CodeBlocConfigInvalid, "start"},
		"startIsEnd":   {"vmid_range", "1000-1999", "7000-7000", blocenv.CodeBlocConfigInvalid, "start"},
		"belowPVE":     {"vmid_range", "1000-1999", "99-200", blocenv.CodeBlocConfigInvalid, "100"},
		"abovePVE":     {"vmid_range", "1000-1999", "100-1000000000", blocenv.CodeBlocConfigInvalid, "999999999"},
		"halfRange":    {"vmid_range", "1000-1999", "7000", blocenv.CodeBlocConfigInvalid, ""},
		"clearRange":   {"vmid_range", "1000-1999", "none", blocenv.CodeBlocConfigInvalid, ""},
		"overlap":      {"vmid_range", "1000-1999", "3999-4100", blocenv.CodeBlocConfigInvalid, "ocfp-lab-z"},
		"noNodes":      {"nodes", "pve1", "none", blocenv.CodeBlocConfigInvalid, ""},
		"badName":      {"vm_storage", "local-lvm", "a b", blocenv.CodeBlocConfigInvalid, ""},
		"twoValues":    {"vm_storage", "local-lvm", "a,b", blocenv.CodeBlocConfigInvalid, ""},
		"stale":        {"vm_storage", "other", "ceph", blocenv.CodeBlocConfigChanged, ""},
		"staleRange":   {"vmid_range", "1000-2999", "6000-6999", blocenv.CodeBlocConfigChanged, ""},
		"flagNotAFlag": {"pin_az_nodes", "true", "yes", blocenv.CodeBlocConfigInvalid, ""},
	} {
		f := editFakeWith(t, placementFile)

		code, got := f.access(t, "provider", c.field, c.before, c.after)
		if code == 0 || !strings.Contains(strings.Join(got.logs, " "), c.code) || !strings.Contains(strings.Join(got.logs, " "), c.says) {
			t.Errorf("%s: exit code %d: %q, want %s naming %q", name, code, got.logs, c.code, c.says)
		}

		if f.read(t) != placementFile {
			t.Errorf("%s: the file changed", name)
		}
	}
}

// A bloc that sets no range uses ocfp's default one, so a range inside it
// overlaps, and only on the same Proxmox.
func TestBlocConfigSetAccessComparesTheDefaultRange(t *testing.T) {
	body := strings.Replace(placementFile, "    vmid_range_start: 3000\n    vmid_range_end: 3999\n", "", 1)
	f := editFakeWith(t, body)

	code, got := f.access(t, "provider", "vmid_range", "1000-1999", "5999-6999")
	if code == 0 || !strings.Contains(strings.Join(got.logs, " "), "100-5999") || f.read(t) != body {
		t.Errorf("exit code %d: %q", code, got.logs)
	}

	if code, got := f.access(t, "provider", "vmid_range", "1000-1999", "6000-6999"); code != 0 {
		t.Errorf("exit code %d: %q", code, got.logs)
	}
}

// A bloc on another api_endpoint may or may not be the same Proxmox cluster,
// so an overlap with it is not refused, and the job's output names it.
func TestBlocConfigSetAccessNamesAnOverlapItDoesNotRefuse(t *testing.T) {
	f := editFakeWith(t, placementFile)

	code, got := f.access(t, "provider", "vmid_range", "1000-1999", "2000-2999")
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	all := strings.Join(got.logs, "\n")
	for _, want := range []string{`"ranges_not_checked":["ocfp-lab-far"]`, "ocfp-lab-far", "another api_endpoint"} {
		if !strings.Contains(all, want) {
			t.Errorf("the output lacks %q: %q", want, got.logs)
		}
	}

	// ocfp-lab-far sets no range, and 6000-6999 is outside its default one.
	code, got = f.access(t, "provider", "vmid_range", "2000-2999", "6000-6999")
	if code != 0 || strings.Contains(strings.Join(got.logs, "\n"), "ocfp-lab-far") {
		t.Errorf("exit code %d: %q", code, got.logs)
	}
}

// The operator's verb does not reach the platform administrator's fields.
func TestBlocConfigSetRefusesTheProviderSection(t *testing.T) {
	f := editFakeWith(t, placementFile)

	for _, patch := range []string{`{"vm_storage":"ceph"}`, `{"nodes":["pve2"]}`, `{"vmid_range":"6000-6999"}`} {
		code, got, _ := f.set(t, "provider", patch)
		wantRefused(t, code, got, blocStepRender, blocenv.CodeBlocConfigFieldRefused)
	}

	if f.read(t) != placementFile {
		t.Error("the file changed")
	}
}

func TestBlocConfigSetChangesTheBastionFlavorFromTheList(t *testing.T) {
	f := editFakeWith(t, placementFile)

	code, got, _ := f.set(t, "bastion", `{"flavor":"m1.huge"}`)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeBlocConfigInvalid)

	code, got, _ = f.set(t, "bastion", `{"flavor":"large"}`)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantShown(t, f, "bastion", "flavor", "large")

	s := f.section(t, "bastion")
	if i := slices.IndexFunc(s.Fields, func(b BlocField) bool { return b.Key == "flavor" }); i < 0 || !slices.Contains(s.Fields[i].Options, "large") {
		t.Errorf("the flavor names no options: %+v", s.Fields)
	}

	// The image is read only.
	code, got, _ = f.set(t, "bastion", `{"image":"x"}`)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeBlocConfigFieldRefused)
}

func TestBlocConfigSetRefusesAFlavorOutsideProxmox(t *testing.T) {
	body := "blocs:\n  ocfp-lab-y:\n    name: ocfp-lab-y\n    provider: aws\n    region: us-east-1\n    bastion:\n      flavor: t3.small\n"
	f := editFakeWith(t, body)

	code, got, _ := f.set(t, "bastion", `{"flavor":"large"}`)
	if code == 0 || f.read(t) != body {
		t.Errorf("exit code %d: %q", code, got.logs)
	}
}

func TestBlocConfigSetChangesADeploymentsMode(t *testing.T) {
	f := editFakeWith(t, placementFile)

	code, got, _ := f.set(t, "deployments", `{"entries":["bosh=release","cf=release","shield=dev"]}`)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	for _, want := range []string{"      bosh: release\n", "      cf:\n        mode: release\n", "      shield: dev\n", "url: https://git.example.test/deployments.git"} {
		if !strings.Contains(f.read(t), want) {
			t.Errorf("the file lacks %q:\n%s", want, f.read(t))
		}
	}
}

func TestBlocConfigSetRefusesADeploymentsMode(t *testing.T) {
	noURL := strings.Replace(placementFile, "      url: https://git.example.test/deployments.git\n", "", 1)

	for name, c := range map[string]struct{ body, patch, says string }{
		"noURL":     {noURL, `{"entries":["bosh=release"]}`, "deployments.url"},
		"removal":   {placementFile, `{"entries":["bosh="]}`, ""},
		"notAMode":  {placementFile, `{"entries":["bosh=prod"]}`, ""},
		"unknown":   {placementFile, `{"entries":["nonsense=dev"]}`, "nonsense"},
		"url":       {placementFile, `{"url":"https://elsewhere.example.test"}`, ""},
		"urlAsName": {placementFile, `{"entries":["url=dev"]}`, "url"},
	} {
		f := editFakeWith(t, c.body)

		code, got, _ := f.set(t, "deployments", c.patch)
		if code == 0 || !strings.Contains(strings.Join(got.logs, " "), c.says) || f.read(t) != c.body {
			t.Errorf("%s: exit code %d: %q", name, code, got.logs)
		}
	}
}

// A hand-edited env file would be refused at the next deploy, so the mode is
// refused now.
func TestBlocConfigSetRefusesAModeWhenTheEnvFileWasEdited(t *testing.T) {
	f := editFakeWith(t, placementFile)
	dir := filepath.Join(f.s.deployments, "bosh")
	must(t, os.MkdirAll(dir, 0o700))

	file := filepath.Join(dir, "ocfp-lab-y-mgmt.yml")
	written := mgmtenv.Mark([]byte("kit:\n  name: dev\n"))
	must(t, os.WriteFile(file, append(written, []byte("# mine\n")...), 0o600))

	code, got, _ := f.set(t, "deployments", `{"entries":["bosh=release"]}`)
	if code == 0 || !strings.Contains(strings.Join(got.logs, " "), "ocfp-lab-y-mgmt.yml") || f.read(t) != placementFile {
		t.Errorf("exit code %d: %q", code, got.logs)
	}

	must(t, os.WriteFile(file, written, 0o600))

	if code, got, _ := f.set(t, "deployments", `{"entries":["bosh=release"]}`); code != 0 {
		t.Errorf("exit code %d: %q", code, got.logs)
	}
}
