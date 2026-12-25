package mgmtenv

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

const testBloc = "ocfp-pve-lab-x"

// fakeVault is a vault of fixed paths. A path it lacks holds nothing, and
// a path in fail fails to read.
type fakeVault struct {
	paths map[string]map[string]any
	fail  map[string]bool
	reads []string
}

func (f *fakeVault) GetAll(p string) (map[string]any, error) {
	f.reads = append(f.reads, p)

	if f.fail[p] {
		return nil, errors.New("vault read operation failed")
	}

	data, ok := f.paths[p]
	if !ok {
		return nil, fmt.Errorf("%w at path %s", vault.ErrSecretNotFound, p)
	}

	return data, nil
}

// labVault is the vault of a bloc that `ocfp vault populate` wrote, every
// value a string.
func labVault() *fakeVault {
	base := "secret/config/" + testBloc + "/mgmt"

	return &fakeVault{paths: map[string]map[string]any{
		base + "/net/subnets/infra":              {"gateway": "10.1.16.1", "cidr_block": "10.1.16.0/22"},
		base + "/net/subnets/infra/reserved-ips": {"bosh_ip": "10.1.16.4"},
		base + "/cpi/pve": {
			"host": "10.9.9.9", "node": "pve-0", "network_bridge": "ocfp",
			"vm_storage": "local-lvm", "disk_storage": "local-lvm",
			"stemcell_storage": "local", "iso_storage": "local",
			"port": "8006", "verify_ssl": "false", "vmid_range_start": "200",
			"api_token": "SECRET-TOKEN-VALUE",
		},
	}}
}

func labInputs() Inputs {
	return Inputs{Bloc: testBloc, Kit: "bosh", Vault: labVault(), Pins: PVEPins(), Pools: poolsOf(labPools()...)}
}

// labPools are a lab node's pools: an LVM-thin pool, the local directory
// with import content, and an NFS pool whose content allows import.
func labPools() []pvepool.Pool {
	return []pvepool.Pool{
		{Name: "local-lvm", Type: "lvmthin", Content: []string{"images", "rootdir"}, Active: true, Enabled: true, Avail: 400 << 30},
		{Name: "local", Type: "dir", Content: []string{"import", "iso", "vztmpl"}, Active: true, Enabled: true, Avail: 14 << 30},
		{Name: "nfs-images", Type: "nfs", Content: []string{"images", "import"}, Shared: true, Active: true, Enabled: true, Avail: 300 << 30},
	}
}

// poolsOf is a lister that gives pools for vault's node pve-0, or pve-1
// as an override names it, and only when asked at the infra subnet's
// gateway with vault's token.
func poolsOf(pools ...pvepool.Pool) pvepool.Lister {
	return func(c pvepool.Conn, node string) ([]pvepool.Pool, error) {
		if c.APIToken != "SECRET-TOKEN-VALUE" || c.Host != "10.1.16.1" || c.Port != 8006 || (node != "pve-0" && node != "pve-1") {
			return nil, fmt.Errorf("listed %+v node %q, want the infra gateway, the vault's token, and node pve-0 or pve-1", c.Redacted(), node)
		}

		return pools, nil
	}
}

// parsed reads a rendered env file back.
func parsed(t *testing.T, body []byte) map[string]any {
	t.Helper()

	var doc map[string]any

	err := yaml.Unmarshal(body, &doc)
	if err != nil {
		t.Fatalf("the env file does not parse: %v\n%s", err, body)
	}

	return doc
}

func at(t *testing.T, doc map[string]any, keys ...string) any {
	t.Helper()

	var cur any = doc

	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("%s is not a map", strings.Join(keys, "."))
		}

		cur = m[k]
	}

	return cur
}

func wantRefusal(t *testing.T, err error, code string, mentions ...string) {
	t.Helper()

	var r *Refusal
	if !errors.As(err, &r) {
		t.Fatalf("err = %v, want a refusal %s", err, code)
	}

	if r.Code != code {
		t.Errorf("code = %s, want %s", r.Code, code)
	}

	for _, m := range mentions {
		if !strings.Contains(r.Reason, m) {
			t.Errorf("reason %q does not mention %q", r.Reason, m)
		}
	}
}

func TestRenderTheLabBloc(t *testing.T) {
	t.Parallel()

	got, err := Render(labInputs())
	if err != nil {
		t.Fatal(err)
	}

	if got.Env != testBloc+"-mgmt" || got.DirectorIP != "10.1.16.4" {
		t.Errorf("env %q at %q, want %s-mgmt at 10.1.16.4", got.Env, got.DirectorIP, testBloc)
	}

	pins := PVEPins()
	if got.StemcellURL != pins.StemcellURL || got.StemcellSHA1 != pins.StemcellSHA1 {
		t.Errorf("stemcell %q %q, want the pins", got.StemcellURL, got.StemcellSHA1)
	}

	doc := parsed(t, got.Body)

	for _, c := range []struct {
		keys []string
		want any
	}{
		{[]string{"genesis", "env"}, testBloc + "-mgmt"},
		{[]string{"genesis", "use_create_env"}, true},
		{[]string{"kit", "name"}, "bosh"},
		{[]string{"kit", "iaas"}, "pve"},
		{[]string{"ocfp", "bloc"}, testBloc},
		{[]string{"params", "ocfp_bloc"}, testBloc},
		{[]string{"params", "ocfp_subnet"}, "infra"},
		{[]string{"params", "stemcell_sha1"}, pins.StemcellSHA1},
		{[]string{"bosh-configs", "cpi", "pve_host"}, "10.1.16.1"},
		{[]string{"bosh-configs", "cpi", "pve_host_operator"}, "10.1.16.1"},
		{[]string{"bosh-configs", "cpi", "pve_node"}, "pve-0"},
		{[]string{"bosh-configs", "cpi", "pve_iso_storage"}, "local"},
		{[]string{"bosh-configs", "cpi", "pve_port"}, uint64(8006)},
		{[]string{"bosh-configs", "cpi", "pve_verify_ssl"}, false},
		{[]string{"bosh-configs", "cpi", "pve_vmid_range_start"}, uint64(200)},
		{[]string{"bosh-configs", "cpi", "pve_parker_prefix"}, "bosh"},
	} {
		if v := at(t, doc, c.keys...); v != c.want {
			t.Errorf("%s = %#v, want %#v", strings.Join(c.keys, "."), v, c.want)
		}
	}

	// The kit adds the internal blobstore's secrets and its variables to an
	// ocfp env only when the env names internal-blobstore, while the
	// director keeps its blobstore job whatever the env names, so an env
	// that leaves it out fails at create-env on undefined variables.
	if feats := fmt.Sprint(at(t, doc, "kit", "features")); feats != "[ocfp internal-db source-releases internal-blobstore]" {
		t.Errorf("features %s", feats)
	}

	if bytes.Contains(got.Body, []byte("SECRET-TOKEN-VALUE")) || bytes.Contains(got.Body, []byte("10.9.9.9")) {
		t.Error("the env file carries a vault value it has no use for")
	}

	if _, ok := at(t, doc, "params").(map[string]any)["pve_director_cpu"]; ok {
		t.Error("director sizing written with no override")
	}
}

// The kit's cpi-config hook reads params.static_ip from the env file, not
// from the merged manifest, to point the CPI's agent.mbus at the
// director's own NATS after create-env. An env without it fails the
// cpi-config upload once the director is up, so the render names the
// same address the kit's ocfp feature gives the director.
func TestRenderGivesTheKitTheDirectorIP(t *testing.T) {
	t.Parallel()

	got, err := Render(labInputs())
	if err != nil {
		t.Fatal(err)
	}

	if v := at(t, parsed(t, got.Body), "params", "static_ip"); v != "10.1.16.4" {
		t.Errorf("params.static_ip = %#v, want the director's reserved bosh_ip 10.1.16.4", v)
	}
}

// The lab's overrides: a VMID base and parker prefix of the bloc's own, and
// a smaller director.
func TestRenderAppliesTheOverrides(t *testing.T) {
	t.Parallel()

	in := labInputs()
	in.Kit = "dev"
	in.Overrides = map[string]any{
		"vmid_range_start": uint64(3200),
		"parker_prefix":    "md",
		"director_cpu":     uint64(4),
		"director_memory":  "8192",
		"director_disk":    65536,
		"node":             "pve-1",
	}

	got, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}

	doc := parsed(t, got.Body)

	for _, c := range []struct {
		keys []string
		want any
	}{
		{[]string{"kit", "name"}, "dev"},
		{[]string{"bosh-configs", "cpi", "pve_vmid_range_start"}, uint64(3200)},
		{[]string{"bosh-configs", "cpi", "pve_parker_prefix"}, "md"},
		{[]string{"bosh-configs", "cpi", "pve_node"}, "pve-1"},
		{[]string{"params", "pve_director_cpu"}, uint64(4)},
		{[]string{"params", "pve_director_memory"}, uint64(8192)},
		{[]string{"params", "pve_director_disk"}, uint64(65536)},
	} {
		if v := at(t, doc, c.keys...); v != c.want {
			t.Errorf("%s = %#v, want %#v", strings.Join(c.keys, "."), v, c.want)
		}
	}
}

func TestRenderIsTheSameBytesEachTime(t *testing.T) {
	t.Parallel()

	a, err := Render(labInputs())
	if err != nil {
		t.Fatal(err)
	}

	for range 5 {
		b, err := Render(labInputs())
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(a.Body, b.Body) {
			t.Fatal("two renders of the same inputs differ")
		}
	}
}

func TestRenderTakesAStemcellPairFromTheOverrides(t *testing.T) {
	t.Parallel()

	in := labInputs()
	in.Overrides = map[string]any{"stemcell_url": "https://example.invalid/s.tgz", "stemcell_sha1": strings.Repeat("ab", 20)}

	got, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}

	if got.StemcellURL != "https://example.invalid/s.tgz" || got.StemcellSHA1 != strings.Repeat("ab", 20) {
		t.Errorf("stemcell %q %q", got.StemcellURL, got.StemcellSHA1)
	}

	in.Overrides = map[string]any{"stemcell_url": "https://example.invalid/s.tgz"}

	_, err = Render(in)
	wantRefusal(t, err, CodeConfigMissing, "stemcell_sha1")
}

// The stemcell that the mgmt env pins is what another env of the bloc
// reads, and a bad pair is refused with that env's own code.
func TestPinnedStemcellIsTheMgmtEnvsStemcell(t *testing.T) {
	t.Parallel()

	got, err := PinnedStemcell(nil, PVEPins(), "OTHER_CODE")
	if err != nil || got != PVEPins() {
		t.Errorf("pinned %+v, %v, want the pins", got, err)
	}

	over := map[string]any{"stemcell_url": "https://example.invalid/s.tgz", "stemcell_sha1": strings.Repeat("ab", 20)}

	got, err = PinnedStemcell(over, PVEPins(), "OTHER_CODE")
	if err != nil || got.StemcellURL != "https://example.invalid/s.tgz" || got.StemcellSHA1 != strings.Repeat("ab", 20) {
		t.Errorf("pinned %+v, %v, want the overrides", got, err)
	}

	for _, o := range []map[string]any{
		{"stemcell_url": "https://example.invalid/s.tgz"},
		{"stemcell_url": 7, "stemcell_sha1": strings.Repeat("ab", 20)},
		{"stemcell_url": "http://example.invalid/s.tgz", "stemcell_sha1": strings.Repeat("ab", 20)},
		{"stemcell_url": "https://example.invalid/s.tgz", "stemcell_sha1": "short"},
	} {
		_, err = PinnedStemcell(o, PVEPins(), "OTHER_CODE")
		wantRefusal(t, err, "OTHER_CODE")
	}
}

// Each missing or unusable key is refused by its name, and the reason never
// quotes a value.
func TestRenderRefusesAMissingOrBadKeyByName(t *testing.T) {
	t.Parallel()

	base := "secret/config/" + testBloc + "/mgmt"

	for _, c := range []struct {
		name    string
		mutate  func(*fakeVault, *Inputs)
		mention string
	}{
		{"no gateway", func(f *fakeVault, _ *Inputs) { delete(f.paths[base+"/net/subnets/infra"], "gateway") }, "net/subnets/infra:gateway"},
		{"no subnet", func(f *fakeVault, _ *Inputs) { delete(f.paths, base+"/net/subnets/infra") }, "net/subnets/infra:gateway"},
		{"no director ip", func(f *fakeVault, _ *Inputs) { delete(f.paths, base+"/net/subnets/infra/reserved-ips") }, "reserved-ips:bosh_ip"},
		{"director ip not an address", func(f *fakeVault, _ *Inputs) {
			f.paths[base+"/net/subnets/infra/reserved-ips"]["bosh_ip"] = "SECRET-VALUE"
		}, "reserved-ips:bosh_ip"},
		{"no node", func(f *fakeVault, _ *Inputs) { delete(f.paths[base+"/cpi/pve"], "node") }, "cpi/pve:node"},
		{"two-line bridge", func(f *fakeVault, _ *Inputs) { f.paths[base+"/cpi/pve"]["network_bridge"] = "SECRET\nVALUE" }, "cpi/pve:network_bridge"},
		{"bad port", func(f *fakeVault, _ *Inputs) { f.paths[base+"/cpi/pve"]["port"] = "SECRET-VALUE" }, "cpi/pve:port"},
		{"bad tls check", func(f *fakeVault, _ *Inputs) { f.paths[base+"/cpi/pve"]["verify_ssl"] = "SECRET-VALUE" }, "cpi/pve:verify_ssl"},
		{"no vmid base", func(f *fakeVault, _ *Inputs) { delete(f.paths[base+"/cpi/pve"], "vmid_range_start") }, "vmid_range_start"},
		{"bad override", func(_ *fakeVault, in *Inputs) { in.Overrides = map[string]any{"director_cpu": "SECRET-VALUE"} }, "deployments.bosh.mgmt.director_cpu"},
		{"unknown override", func(_ *fakeVault, in *Inputs) { in.Overrides = map[string]any{"pve_password": "SECRET-VALUE"} }, "deployments.bosh.mgmt.pve_password"},
		{"credentials in the stemcell url", func(_ *fakeVault, in *Inputs) {
			in.Overrides = map[string]any{"stemcell_url": "https://SECRET:VALUE@example.invalid/s", "stemcell_sha1": strings.Repeat("ab", 20)}
		}, "stemcell URL"},
		{"bad bloc", func(_ *fakeVault, in *Inputs) { in.Bloc = "../SECRET-VALUE" }, "bloc"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			in := labInputs()
			f := labVault()
			in.Vault = f
			c.mutate(f, &in)

			_, err := Render(in)
			wantRefusal(t, err, CodeConfigMissing, c.mention)

			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the refusal %q quotes a value", err)
			}
		})
	}
}

// A read that fails is not a refusal, since the config is not known to be
// missing anything.
func TestRenderReportsAFailedReadAsAnError(t *testing.T) {
	t.Parallel()

	in := labInputs()
	f := labVault()
	f.fail = map[string]bool{"secret/config/" + testBloc + "/mgmt/cpi/pve": true}
	in.Vault = f

	_, err := Render(in)

	var r *Refusal
	if err == nil || errors.As(err, &r) {
		t.Fatalf("err = %v, want an error that is not a refusal", err)
	}
}

func TestRefusalTextLeadsWithItsCode(t *testing.T) {
	t.Parallel()

	r := Refuse(CodeEnvBusy, "genesis is running for %s", "x-mgmt")
	if r.Error() != "MGMT_ENV_BUSY: genesis is running for x-mgmt" {
		t.Errorf("Error() = %q", r.Error())
	}
}

// The codes are a contract, so they never change.
func TestRefusalCodesAreStable(t *testing.T) {
	t.Parallel()

	got := []string{CodeConfigMissing, CodeEnvHandEdited, CodeEnvBusy, CodeDirectorExists, CodeStateLost, CodeVMExists, CodeVMUnknown, CodeStemcellDigest, CodeGateFailed, CodeEnvLoadFailed, CodeKitFetchFailed}
	want := []string{"MGMT_CONFIG_MISSING", "MGMT_ENV_HAND_EDITED", "MGMT_ENV_BUSY", "MGMT_DIRECTOR_EXISTS", "MGMT_STATE_LOST", "MGMT_VM_EXISTS", "MGMT_VM_UNKNOWN", "MGMT_STEMCELL_DIGEST", "MGMT_GATE_FAILED", "ENV_LOAD_FAILED", "KIT_FETCH_FAILED"}

	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("codes %q, want %q", got, want)
	}
}

// The public CLI never names the closed product, and no file of this
// package does either. The name is spelled out of its letters here, so that
// this file does not hold it.
func TestPackageFilesNeverNameTheClosedProduct(t *testing.T) {
	t.Parallel()

	name := []byte{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73}

	files, err := filepath.Glob("*")
	if err != nil {
		t.Fatal(err)
	}

	if len(files) < 4 {
		t.Fatalf("found only %q", files)
	}

	for _, p := range files {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}

		data, err := os.ReadFile(p) //nolint:gosec // a file of this package
		if err != nil {
			t.Fatal(err)
		}

		if bytes.Contains(bytes.ToLower(data), name) {
			t.Errorf("%s names the closed product", p)
		}
	}
}

func TestRenderKeepsAStemcellPoolThatHoldsStemcells(t *testing.T) {
	t.Parallel()

	got, err := Render(labInputs())
	if err != nil {
		t.Fatal(err)
	}

	if v := at(t, parsed(t, got.Body), "bosh-configs", "cpi", "pve_stemcell_storage"); v != "local" {
		t.Errorf("pve_stemcell_storage = %v, want vault's local", v)
	}

	if got.StemcellPool != "local" || got.StemcellPoolPicked {
		t.Errorf("pool %q picked %v, want vault's local, not picked", got.StemcellPool, got.StemcellPoolPicked)
	}
}

// The check for an earlier director asks the same Proxmox VE that listed the
// pools. A render without that connection would refuse every first build, so
// each way to settle on a pool has to carry it.
func TestRenderGivesHowItReachedProxmoxForEachPool(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		in   func(t *testing.T) Inputs
		pool string
	}{
		"vault's pool as it is": {func(*testing.T) Inputs { return labInputs() }, "local"},
		"a pool from the node": {func(*testing.T) Inputs {
			in := labInputs()
			in.Pools = poolsOf(labPools()[2])

			return in
		}, "nfs-images"},
		"a pool from the config": {func(*testing.T) Inputs {
			in := labInputs()
			in.Overrides = map[string]any{"stemcell_storage": "nfs-images"}

			return in
		}, "nfs-images"},
		"the env file's pool": {oldFileInputs, "nfs-images"},
		"the env file's unfit pool": {func(t *testing.T) Inputs {
			t.Helper()

			in := oldFileInputs(t)
			in.Pools = poolsOf(labPools()[1])

			return in
		}, "nfs-images"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			in := c.in(t)

			var asked pvepool.Conn

			list := in.Pools
			in.Pools = func(conn pvepool.Conn, node string) ([]pvepool.Pool, error) {
				asked = conn

				return list(conn, node)
			}

			got, err := Render(in)
			if err != nil {
				t.Fatal(err)
			}

			if got.StemcellPool != c.pool {
				t.Errorf("pool %q, want %s", got.StemcellPool, c.pool)
			}

			if got.PVE.Host == "" || got.PVE != asked {
				t.Errorf("the render gives %+v, and it listed the pools with %+v", got.PVE.Redacted(), asked.Redacted())
			}
		})
	}
}

func TestRenderReplacesABlockStemcellPool(t *testing.T) {
	t.Parallel()

	in := labInputs()
	v := labVault()
	v.paths["secret/config/"+testBloc+"/mgmt/cpi/pve"]["stemcell_storage"] = "local-lvm"
	in.Vault = v

	got, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}

	doc := parsed(t, got.Body)

	if v := at(t, doc, "bosh-configs", "cpi", "pve_stemcell_storage"); v != "local" {
		t.Errorf("pve_stemcell_storage = %v, want the local import pool, local", v)
	}

	if v := at(t, doc, "bosh-configs", "cpi", "pve_vm_storage"); v != "local-lvm" {
		t.Errorf("pve_vm_storage = %v, want vault's local-lvm", v)
	}

	if got.StemcellPool != "local" || !got.StemcellPoolPicked {
		t.Errorf("pool %q picked %v, want local, picked", got.StemcellPool, got.StemcellPoolPicked)
	}
}

// oldEnvFile is a file rendered before local pools came first on one
// node, when this node's pick was the shared pool nfs-images.
const oldEnvFile = "testdata/mgmt-shared-pool.yml"

// oldFileInputs are the inputs that file was rendered from.
func oldFileInputs(t *testing.T) Inputs {
	t.Helper()

	in := labInputs()
	v := labVault()
	v.paths["secret/config/"+testBloc+"/mgmt/cpi/pve"]["stemcell_storage"] = "local-lvm"
	in.Vault = v

	written, err := WrittenPool(oldEnvFile)
	if err != nil || written != "nfs-images" {
		t.Fatalf("written pool %q, %v, want nfs-images", written, err)
	}

	in.Written = written

	return in
}

func TestRenderKeepsTheStemcellPoolTheEnvFileNames(t *testing.T) {
	t.Parallel()

	got, err := Render(oldFileInputs(t))
	if err != nil {
		t.Fatal(err)
	}

	want, err := os.ReadFile(oldEnvFile)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(Mark(got.Body), want) {
		t.Errorf("the render moved the file:\n%s", got.Body)
	}

	if got.UnfitPool != nil || got.StemcellPoolPicked || !strings.Contains(got.StemcellPoolNote, "keeping stemcell pool nfs-images") {
		t.Errorf("unfit %v, picked %v, note %q", got.UnfitPool, got.StemcellPoolPicked, got.StemcellPoolNote)
	}
}

func TestRenderMovesTheStemcellPoolWhenTheConfigNamesOne(t *testing.T) {
	t.Parallel()

	in := oldFileInputs(t)
	in.Overrides = map[string]any{"stemcell_storage": "local"}

	got, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}

	if got.StemcellPool != "local" || got.UnfitPool != nil {
		t.Errorf("pool %q, unfit %v, want local", got.StemcellPool, got.UnfitPool)
	}
}

// A written pool that can no longer take a stemcell is still not moved:
// the render says so, and the file is not to be written.
func TestRenderDoesNotMoveAnUnfitWrittenPool(t *testing.T) {
	t.Parallel()

	in := oldFileInputs(t)
	pools := labPools()
	pools[2].ReadOnly = true
	in.Pools = poolsOf(pools...)

	got, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}

	if got.StemcellPool != "nfs-images" {
		t.Errorf("pool %q, want nfs-images", got.StemcellPool)
	}

	wantRefusal(t, got.UnfitPool, CodeConfigMissing, "writable", OverridesKey+".stemcell_storage")
}

func TestRenderSaysWhyItPickedAPool(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		clustered    bool
		pool, reason string
	}{
		{false, "local", "a local pool comes before a share"},
		{true, "nfs-images", "every node can read a shared pool"},
	} {
		in := labInputs()
		v := labVault()
		v.paths["secret/config/"+testBloc+"/mgmt/cpi/pve"]["stemcell_storage"] = "local-lvm"
		in.Vault = v

		pools := labPools()
		for i := range pools {
			pools[i].Clustered = tt.clustered
		}

		in.Pools = poolsOf(pools...)

		got, err := Render(in)
		if err != nil {
			t.Fatal(err)
		}

		if got.StemcellPool != tt.pool || !strings.Contains(got.StemcellPoolNote, tt.reason) {
			t.Errorf("clustered %v: pool %q, note %q", tt.clustered, got.StemcellPool, got.StemcellPoolNote)
		}
	}
}

func TestRenderRefusesAStemcellPoolOverrideThatCannotHoldOne(t *testing.T) {
	t.Parallel()

	in := labInputs()
	in.Overrides = map[string]any{"stemcell_storage": "local-lvm"}

	_, err := Render(in)
	wantRefusal(t, err, CodeConfigMissing, OverridesKey+".stemcell_storage", "allows import")
}

func TestRenderTakesAStemcellPoolOverrideThatHoldsOne(t *testing.T) {
	t.Parallel()

	in := labInputs()
	in.Overrides = map[string]any{"stemcell_storage": "nfs-images"}

	got, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}

	if got.StemcellPool != "nfs-images" || got.StemcellPoolPicked {
		t.Errorf("pool %q picked %v, want the override nfs-images, not picked", got.StemcellPool, got.StemcellPoolPicked)
	}
}

func TestRenderRefusesANodeWithNoStemcellPool(t *testing.T) {
	t.Parallel()

	in := labInputs()
	in.Pools = poolsOf(labPools()[0])

	_, err := Render(in)
	wantRefusal(t, err, CodeConfigMissing, "no writable, enabled, active file pool", "allows import", OverridesKey+".stemcell_storage")
}

func TestRenderRefusesUnreadablePools(t *testing.T) {
	t.Parallel()

	in := labInputs()
	in.Pools = func(pvepool.Conn, string) ([]pvepool.Pool, error) {
		return nil, errors.New("dial tcp: connection refused")
	}

	_, err := Render(in)
	wantRefusal(t, err, CodeConfigMissing, "did not list the node's storage pools")

	if strings.Contains(err.Error(), "connection refused") {
		t.Errorf("refusal %q carries the lister's error text", err)
	}
}

func TestRenderRefusesAVaultWithNoProxmoxCredentials(t *testing.T) {
	t.Parallel()

	in := labInputs()
	v := labVault()
	delete(v.paths["secret/config/"+testBloc+"/mgmt/cpi/pve"], "api_token")
	in.Vault = v

	_, err := Render(in)
	wantRefusal(t, err, CodeConfigMissing, "no Proxmox VE credentials")

	if strings.Contains(err.Error(), "SECRET-TOKEN-VALUE") {
		t.Error("the refusal carries the token")
	}
}
