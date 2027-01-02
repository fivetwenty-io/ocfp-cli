package commands

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// pvckBloc is the bloc every pve-check test checks.
const pvckBloc = "lab-one"

// pvckSecret is a credential no check output or error may ever show.
const pvckSecret = "s3cr3t-pve-token-secret-value"

// pvckFake answers reads from a map of paths to JSON. A path it does not
// hold fails with an answer that carries the secret.
type pvckFake struct {
	paths map[string]string
}

func (f *pvckFake) GetCtx(_ context.Context, path string, _ map[string]interface{}) (interface{}, error) {
	body, ok := f.paths[path]
	if !ok {
		return nil, fmt.Errorf("401 authentication failure for %s", pvckSecret) //nolint:err113 // a fake server error
	}

	var data interface{}

	err := json.Unmarshal([]byte(body), &data)

	return data, err
}

// pvckCluster is a one-node cluster with a bastion VM, plus the director's
// VM when withDirector is set.
func pvckCluster(t *testing.T, withDirector bool) *pvckFake {
	t.Helper()

	resources := []map[string]interface{}{
		{"type": "node", "node": "pve1", "status": "online"},
		{"type": "storage", "node": "pve1", "storage": "local-lvm", "status": "available", "shared": 0},
		{"type": "qemu", "node": "pve1", "vmid": 101, "tags": "bastion"},
	}
	content := []map[string]interface{}{{"volid": "local-lvm:vm-101-disk-0", "vmid": 101}}
	paths := map[string]string{
		"/nodes/pve1/qemu/101/config": `{"scsi0":"local-lvm:vm-101-disk-0,size=32G"}`,
	}

	if withDirector {
		resources = append(resources, map[string]interface{}{"type": "qemu", "node": "pve1", "vmid": 2271, "tags": "bosh-cpi;bosh-cid--deadbeef"})
		content = append(content, map[string]interface{}{"volid": "local-lvm:vm-9001-disk-0", "vmid": 9001})
		paths["/nodes/pve1/qemu/2271/config"] = `{"scsi0":"local-lvm:vm-2271-disk-0"}`
	}

	for path, v := range map[string]interface{}{"/cluster/resources": resources, "/nodes/pve1/storage/local-lvm/content": content} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}

		paths[path] = string(raw)
	}

	return &pvckFake{paths: paths}
}

// pvckState is a create-env state naming VM 2271 and one disk.
func pvckState(t *testing.T) string {
	t.Helper()

	env, err := json.Marshal(map[string]interface{}{"v": "local-lvm:vm-9001-disk-0", "m": map[string]string{"id": "bpd-0123456789abcdef"}})
	if err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(map[string]interface{}{
		"director_id":    "0f1e2d3c-aaaa-bbbb-cccc-000011112222",
		"current_vm_cid": "2271-a1b2c3d4-deadbeef",
		"disks":          []map[string]string{{"cid": "pvd-" + base64.RawURLEncoding.EncodeToString(env)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// writePvckRescue writes a rescue export into dir.
func writePvckRescue(t *testing.T, dir, state string) {
	t.Helper()

	files := map[string]string{
		pvckBloc + "-mgmt.yml":        "name: lab-one-mgmt-bosh\ninstance_groups: []\n",
		pvckBloc + "-mgmt.vars":       "admin_password: " + pvckSecret + "\n",
		"config-export.json":          `{"token_secret":"` + pvckSecret + `"}`,
		pvckBloc + "-mgmt-state.json": state,
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func pvckConfig() *config.Config {
	return &config.Config{Provider: "pve", APIEndpoint: "https://pve.example.test:8006", AuthToken: "ocfp@pve!check", TokenSecret: pvckSecret}
}

// runPvck runs the check against fake with the rescue root and --rescue
// given.
func runPvck(t *testing.T, root, rescue string, fake leftover.Getter) (string, error) {
	t.Helper()

	var out bytes.Buffer

	x := &pveChecker{
		bloc:   pvckBloc,
		rescue: rescue,
		root:   root,
		load:   func() (*config.Config, error) { return pvckConfig(), nil },
		dial: func(cfg *config.Config) (leftover.Getter, error) {
			if cfg.TokenSecret != pvckSecret {
				t.Fatal("the check did not dial with the bloc's config")
			}

			return fake, nil
		},
		out: &out,
	}

	err := x.check(context.Background())

	return out.String(), err
}

func wantPvckCode(t *testing.T, err error, code string) {
	t.Helper()

	var perr *pveCheckError
	if !errors.As(err, &perr) {
		t.Fatalf("want a %s refusal, got %v", code, err)
	}

	if perr.Code != code {
		t.Fatalf("want code %s, got %s (%v)", code, perr.Code, err)
	}

	if strings.Contains(err.Error(), pvckSecret) {
		t.Fatalf("the refusal shows a secret: %v", err)
	}
}

func TestPVECheckSaysNothingIsLeft(t *testing.T) {
	root := t.TempDir()
	writePvckRescue(t, filepath.Join(root, "20261209T120000Z"), pvckState(t))

	out, err := runPvck(t, root, "", pvckCluster(t, false))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}

	if !strings.Contains(out, "Nothing is left on Proxmox VE for the mgmt director of bloc lab-one.") {
		t.Fatalf("output lacks the nothing-left line:\n%s", out)
	}

	if !strings.Contains(out, "Read 1 nodes, 1 guests, and 1 volumes.") {
		t.Fatalf("output lacks the counts:\n%s", out)
	}

	if strings.Contains(out, pvckSecret) {
		t.Fatalf("output shows a secret:\n%s", out)
	}
}

func TestPVECheckRefusesWithEveryLeftover(t *testing.T) {
	root := t.TempDir()
	writePvckRescue(t, filepath.Join(root, "20261209T120000Z"), pvckState(t))

	out, err := runPvck(t, root, "", pvckCluster(t, true))
	wantPvckCode(t, err, codePVELeftover)

	for _, want := range []string{
		"VM 2271 on node pve1",
		"volume local-lvm:vm-2271-disk-0, VMID 2271, on node pve1",
		"volume local-lvm:vm-9001-disk-0, VMID 9001, on node pve1",
	} {
		if !strings.Contains(err.Error(), want) || !strings.Contains(out, want) {
			t.Errorf("the refusal or output lacks %q:\n%v\n%s", want, err, out)
		}
	}

	if strings.Contains(out, pvckSecret) {
		t.Fatalf("output shows a secret:\n%s", out)
	}
}

func TestPVECheckReadsTheNewestCompleteRescue(t *testing.T) {
	root := t.TempDir()
	writePvckRescue(t, filepath.Join(root, "20261201T000000Z"), `{"current_vm_cid":"not-a-cid"}`)
	writePvckRescue(t, filepath.Join(root, "20261209T120000Z"), pvckState(t))
	writePvckRescue(t, filepath.Join(root, "20261210T000000Z"+rescueExportIncompleteSuffix), `{`)
	writePvckRescue(t, filepath.Join(root, "notes"), `{`)

	out, err := runPvck(t, root, "", pvckCluster(t, false))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}

	if !strings.Contains(out, filepath.Join(root, "20261209T120000Z")) {
		t.Fatalf("the check did not read the newest complete rescue:\n%s", out)
	}
}

func TestPVECheckReadsTheRescueItIsGiven(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "elsewhere")
	writePvckRescue(t, dir, pvckState(t))

	out, err := runPvck(t, filepath.Join(t.TempDir(), "none"), dir, pvckCluster(t, false))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}

	if !strings.Contains(out, dir) {
		t.Fatalf("the check did not read --rescue:\n%s", out)
	}
}

func TestPVECheckRefusesWithoutARescue(t *testing.T) {
	root := t.TempDir()

	_, err := runPvck(t, filepath.Join(root, "absent"), "", pvckCluster(t, false))
	wantPvckCode(t, err, codePVERescueMissing)

	if !strings.Contains(err.Error(), "teardown rescue-export") {
		t.Fatalf("the refusal does not say how to get a rescue: %v", err)
	}

	writePvckRescue(t, filepath.Join(root, "20261210T000000Z"+rescueExportIncompleteSuffix), pvckState(t))

	_, err = runPvck(t, root, "", pvckCluster(t, false))
	wantPvckCode(t, err, codePVERescueMissing)

	_, err = runPvck(t, root, t.TempDir(), pvckCluster(t, false))
	wantPvckCode(t, err, codePVERescueMissing)
}

func TestPVECheckRefusesAStateItCannotRead(t *testing.T) {
	for name, state := range map[string]string{
		"not json": `{`,
		"empty":    `{"director_id":"x"}`,
		"bad cid":  `{"current_vm_cid":"vm-2271"}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writePvckRescue(t, dir, state)

			_, err := runPvck(t, "", dir, pvckCluster(t, false))
			wantPvckCode(t, err, codePVERescueInvalid)
		})
	}
}

func TestPVECheckRefusesAConfigThatCannotReachProxmox(t *testing.T) {
	dir := t.TempDir()
	writePvckRescue(t, dir, pvckState(t))

	x := &pveChecker{
		bloc: pvckBloc, rescue: dir, out: &bytes.Buffer{},
		load: func() (*config.Config, error) {
			return nil, fmt.Errorf("yaml: line 3: token_secret: %s", pvckSecret) //nolint:err113 // a parse error that quotes the file
		},
		dial: leftover.Dial,
	}

	wantPvckCode(t, x.check(context.Background()), codePVEConfigMissing)

	x.load = func() (*config.Config, error) {
		return &config.Config{Provider: "pve", APIEndpoint: "pve.example.test", TokenSecret: pvckSecret}, nil
	}

	wantPvckCode(t, x.check(context.Background()), codePVEConfigMissing)
}

func TestPVECheckRefusesWhenAReadFails(t *testing.T) {
	dir := t.TempDir()
	writePvckRescue(t, dir, pvckState(t))

	fake := pvckCluster(t, false)
	delete(fake.paths, "/nodes/pve1/qemu/101/config")

	out, err := runPvck(t, "", dir, fake)
	wantPvckCode(t, err, codePVECheckFailed)

	if strings.Contains(out, "Nothing is left") {
		t.Fatalf("a failed check said nothing is left:\n%s", out)
	}
}

func TestPVECheckIsATeardownSubcommand(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)

	cmd := NewTeardownCmd()

	sub, _, err := cmd.Find([]string{"pve-check"})
	if err != nil || sub.Name() != "pve-check" {
		t.Fatalf("teardown has no pve-check: %v", err)
	}

	if sub.Flags().Lookup("rescue") == nil {
		t.Fatal("pve-check has no --rescue flag")
	}

	sub.SetOut(&bytes.Buffer{})

	err = sub.RunE(sub, nil)
	if !errors.Is(err, ErrBlocIsRequired) {
		t.Fatalf("err = %v, want ErrBlocIsRequired", err)
	}

	viper.Set("bloc", "../escape")

	err = sub.RunE(sub, nil)
	wantPvckCode(t, err, codePVERescueInvalid)
}

func TestPVECheckFindsTheRescueInTheStateHome(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)

	home := t.TempDir()
	t.Setenv("OCFP_HOME", home)

	writePvckRescue(t, filepath.Join(home, pvckBloc, "rescue", "20261209T120000Z"), pvckState(t))

	viper.Set("bloc", pvckBloc)
	viper.Set("config", filepath.Join(t.TempDir(), "absent.yml"))

	sub, _, err := NewTeardownCmd().Find([]string{"pve-check"})
	if err != nil {
		t.Fatal(err)
	}

	sub.SetOut(&bytes.Buffer{})

	// The rescue is found and read, and the absent config file then stops
	// the check before anything is dialed.
	err = sub.RunE(sub, nil)
	wantPvckCode(t, err, codePVEConfigMissing)
}

// TestPVECheckHelpSaysWhyItRunsHere holds the help to the real reason. The
// bastion has the bloc's Proxmox VE token, so the token is not why.
func TestPVECheckHelpSaysWhyItRunsHere(t *testing.T) {
	t.Parallel()

	sub, _, err := NewTeardownCmd().Find([]string{"pve-check"})
	if err != nil {
		t.Fatal(err)
	}

	help := strings.Join(strings.Fields(sub.Long), " ")
	if strings.Contains(help, "the bastion holds no") {
		t.Error("the help says that the bastion holds no Proxmox VE credentials, and it does")
	}

	if want := "it keeps that copy after the bastion is gone"; !strings.Contains(help, want) {
		t.Errorf("the help does not say %q", want)
	}
}
