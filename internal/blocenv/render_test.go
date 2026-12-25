package blocenv

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

const testBloc = "ocfp-pve-lab-x"

// fakeVault is a vault of fixed paths. A path it lacks holds nothing, and
// a path in fail fails to read.
type fakeVault struct {
	paths map[string]map[string]any
	fail  map[string]bool
}

func (f *fakeVault) GetAll(p string) (map[string]any, error) {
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
	mgmt := "secret/config/" + testBloc + "/mgmt"
	ocf := "secret/config/" + testBloc + "/ocf"
	cpi := func(bridge string) map[string]any {
		return map[string]any{
			"host": "10.9.9.9", "node": "pve-0", "network_bridge": bridge,
			"vm_storage": "local-lvm", "disk_storage": "local-lvm-data",
			"stemcell_storage": "local", "iso_storage": "local",
			"port": "8006", "verify_ssl": "false", "vmid_range_start": "200",
			"api_token": "SECRET-TOKEN-VALUE",
		}
	}

	return &fakeVault{paths: map[string]map[string]any{
		mgmt + "/net/subnets/infra":              {"gateway": "10.1.16.1", "cidr_block": "10.1.16.0/22"},
		mgmt + "/net/subnets/infra/reserved-ips": {"bosh_ip": "10.1.16.4"},
		mgmt + "/cpi/pve":                        cpi("ocfp"),
		ocf + "/net/subnets/ocfp-0":              {"gateway": "10.1.16.1", "cidr_block": "10.1.16.0/20", "dns": "10.1.16.1"},
		ocf + "/net/subnets/ocfp-0/reserved-ips": {"bosh_ip": "10.1.20.64"},
		ocf + "/cpi/pve":                         cpi("ocfp-ocf"),
	}}
}

func labInputs() Inputs {
	return Inputs{Bloc: testBloc, Kit: "dev", Repo: "openbao", Vault: labVault(), Pins: mgmtenv.PVEPins()}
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
			t.Fatalf("%s: not a map at %q", strings.Join(keys, "."), k)
		}

		cur = m[k]
	}

	return cur
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()

	var r *mgmtenv.Refusal
	if !errors.As(err, &r) || r.Code != code {
		t.Fatalf("err = %v, want a refusal with %s", err, code)
	}

	if strings.Contains(r.Reason, "SECRET") || strings.Contains(r.Reason, "10.1.") {
		t.Errorf("the refusal %q quotes a value from vault", r.Reason)
	}
}

func TestRenderVaultWritesTheMgmtOpenbaoEnv(t *testing.T) {
	t.Parallel()

	r, err := RenderVault(labInputs())
	if err != nil {
		t.Fatal(err)
	}

	if r.Env != testBloc+"-mgmt" || r.Repo != "openbao" || r.Deployment != testBloc+"-mgmt-openbao" || r.MgmtDirectorIP != "10.1.16.4" {
		t.Errorf("rendered %+v", r)
	}

	// Genesis keeps the env's secrets under its name with each dash a
	// slash, then the kit's type.
	if want := "secret/" + strings.ReplaceAll(testBloc, "-", "/") + "/mgmt/openbao"; r.SecretsBase != want {
		t.Errorf("secrets base %q, want %q", r.SecretsBase, want)
	}

	doc := parsed(t, r.Body)

	for _, c := range []struct {
		keys []string
		want any
	}{
		{[]string{"genesis", "env"}, testBloc + "-mgmt"},
		{[]string{"genesis", "bosh_env"}, testBloc + "-mgmt@/secret/exodus/"},
		{[]string{"kit", "name"}, "dev"},
		{[]string{"kit", "iaas"}, "pve"},
		{[]string{"ocfp", "bloc"}, testBloc},
		{[]string{"params", "ocfp_vault_config_slug"}, testBloc + "/mgmt"},
		{[]string{"params", "ocfp_env_scale"}, "dev"},
		{[]string{"params", "stemcell_os"}, "ubuntu-noble"},
		{[]string{"bosh-configs", "cpi", "pve_network_bridge"}, "ocfp"},
		{[]string{"bosh-configs", "cpi", "pve_disk_storage"}, "local-lvm-data"},
		{[]string{"update", "serial"}, true},
		{[]string{"update", "canaries"}, uint64(1)},
		{[]string{"update", "update_watch_time"}, "300000-600000"},
	} {
		if got := at(t, doc, c.keys...); got != c.want {
			t.Errorf("%s = %#v, want %#v", strings.Join(c.keys, "."), got, c.want)
		}
	}

	if f := at(t, doc, "kit", "features"); fmt.Sprint(f) != "[ocfp]" {
		t.Errorf("features %v", f)
	}

	if bytes.Contains(r.Body, []byte("SECRET")) {
		t.Error("the env file carries the CPI token")
	}

	if !bytes.HasPrefix(r.Body, []byte("---\ngenesis:\n  env: ")) {
		t.Errorf("genesis.env is not where Genesis reads it:\n%s", r.Body)
	}
}

func TestRenderVaultNamesTheVaultKitWhenTheBlocUsesIt(t *testing.T) {
	t.Parallel()

	in := labInputs()
	in.Repo, in.Kit = "vault", "vault"

	r, err := RenderVault(in)
	if err != nil {
		t.Fatal(err)
	}

	if r.Deployment != testBloc+"-mgmt-vault" || at(t, parsed(t, r.Body), "kit", "name") != "vault" || !strings.HasSuffix(r.SecretsBase, "/mgmt/vault") {
		t.Errorf("rendered %+v", r)
	}
}

// The vault runs the stemcell that the mgmt env pins, which the mgmt
// director's CPI knows. A stemcell the director holds with no CPI is never
// picked as the latest.
func TestRenderVaultPinsTheMgmtEnvsStemcell(t *testing.T) {
	t.Parallel()

	r, err := RenderVault(labInputs())
	if err != nil {
		t.Fatal(err)
	}

	if v := at(t, parsed(t, r.Body), "params", "stemcell_version"); v != "1.647" {
		t.Errorf("stemcell_version = %#v, want the pinned 1.647\n%s", v, r.Body)
	}

	in := labInputs()
	in.MgmtOverrides = map[string]any{
		"stemcell_url":  "https://example.org/bosh-stemcell-1.700-openstack-kvm-ubuntu-noble.tgz",
		"stemcell_sha1": strings.Repeat("a", 40),
	}

	r, err = RenderVault(in)
	if err != nil {
		t.Fatal(err)
	}

	if v := at(t, parsed(t, r.Body), "params", "stemcell_version"); v != "1.700" {
		t.Errorf("stemcell_version = %#v, want the mgmt env's 1.700\n%s", v, r.Body)
	}
}

// A stemcell the mgmt env cannot pin, or one that is not ubuntu-noble, is
// refused with the vault env's code.
func TestRenderVaultRefusesAStemcellTheMgmtEnvCannotPin(t *testing.T) {
	t.Parallel()

	for _, o := range []map[string]any{
		{"stemcell_url": "https://example.org/bosh-stemcell-1.700-openstack-kvm-ubuntu-noble.tgz"},
		{"stemcell_url": "https://example.org/s.tgz", "stemcell_sha1": strings.Repeat("a", 40)},
		{"stemcell_url": "https://example.org/bosh-stemcell-1.500-openstack-kvm-ubuntu-jammy.tgz", "stemcell_sha1": strings.Repeat("a", 40)},
	} {
		in := labInputs()
		in.MgmtOverrides = o

		_, err := RenderVault(in)
		wantCode(t, err, CodeVaultConfigMissing)
	}
}

func TestRenderVaultRefusesWhatVaultLacks(t *testing.T) {
	t.Parallel()

	for _, drop := range []string{"/mgmt/cpi/pve", "/mgmt/net/subnets/infra/reserved-ips"} {
		in := labInputs()
		v := labVault()
		delete(v.paths, "secret/config/"+testBloc+drop)
		in.Vault = v

		_, err := RenderVault(in)
		wantCode(t, err, CodeVaultConfigMissing)
	}
}

func TestRenderVaultRefusesABadBlocOrRepo(t *testing.T) {
	t.Parallel()

	in := labInputs()
	in.Bloc = "Not A Bloc"

	_, err := RenderVault(in)
	wantCode(t, err, CodeVaultConfigMissing)

	in = labInputs()
	in.Repo = "credhub"

	if _, err := RenderVault(in); err == nil {
		t.Error("an unknown secrets backend rendered")
	}
}

func TestRenderVaultPassesOnAFailedRead(t *testing.T) {
	t.Parallel()

	in := labInputs()
	v := labVault()
	v.fail = map[string]bool{"secret/config/" + testBloc + "/mgmt/cpi/pve": true}
	in.Vault = v

	_, err := RenderVault(in)

	var r *mgmtenv.Refusal
	if err == nil || errors.As(err, &r) {
		t.Errorf("err = %v, want a read error that is no refusal", err)
	}
}

func ocfInputs() Inputs {
	in := labInputs()
	in.Repo = "bosh"
	in.Vault = ocfVault()
	in.Pools = ocfPools(ocfLabPools()...)

	return in
}

// ocfLabPools are a lab node's pools: an LVM-thin pool, the local
// directory with import content, and an NFS pool whose content allows
// import.
func ocfLabPools() []pvepool.Pool {
	return []pvepool.Pool{
		{Name: "local-lvm", Type: "lvmthin", Content: []string{"images", "rootdir"}, Active: true, Enabled: true, Avail: 400 << 30},
		{Name: "local", Type: "dir", Content: []string{"import", "iso"}, Active: true, Enabled: true, Avail: 14 << 30},
		{Name: "nfs-images", Type: "nfs", Content: []string{"images", "import"}, Shared: true, Active: true, Enabled: true, Avail: 300 << 30},
	}
}

// ocfPools is a lister that gives pools for node pve-0, or pve-1 as an
// override names it, and only when asked at the mgmt infra subnet's
// gateway with the ocf scope's token.
func ocfPools(pools ...pvepool.Pool) pvepool.Lister {
	return func(c pvepool.Conn, node string) ([]pvepool.Pool, error) {
		if c.APIToken != "SECRET-OCF-TOKEN" || c.Host != "10.1.16.1" || c.Port != 8006 || (node != "pve-0" && node != "pve-1") {
			return nil, fmt.Errorf("listed %+v node %q, want the infra gateway, the ocf token, and node pve-0 or pve-1", c.Redacted(), node)
		}

		return pools, nil
	}
}

// ocfVault is the lab vault with its own token in the ocf scope, so a
// test sees which scope's credentials the listing used.
func ocfVault() *fakeVault {
	v := labVault()
	v.paths["secret/config/"+testBloc+"/ocf/cpi/pve"]["api_token"] = "SECRET-OCF-TOKEN"

	return v
}

func TestRenderOCFWritesTheOCFDirectorEnv(t *testing.T) {
	t.Parallel()

	r, err := RenderOCF(ocfInputs())
	if err != nil {
		t.Fatal(err)
	}

	if r.Env != testBloc+"-ocf" || r.Repo != "bosh" || r.DirectorIP != "10.1.20.64" || r.MgmtDirectorIP != "10.1.16.4" {
		t.Errorf("rendered %+v", r)
	}

	if r.StemcellOS != "ubuntu-noble" || r.StemcellVersion != "1.647" || r.StemcellSHA1 != mgmtenv.PVEPins().StemcellSHA1 {
		t.Errorf("stemcell %+v", r)
	}

	doc := parsed(t, r.Body)

	for _, c := range []struct {
		keys []string
		want any
	}{
		{[]string{"genesis", "env"}, testBloc + "-ocf"},
		{[]string{"genesis", "bosh_env"}, testBloc + "-mgmt@/secret/exodus/"},
		{[]string{"genesis", "bosh_exodus_base"}, "/secret/exodus/" + testBloc + "-mgmt/bosh"},
		{[]string{"genesis", "entomb"}, true},
		{[]string{"kit", "name"}, "dev"},
		{[]string{"kit", "scale"}, "dev"},
		{[]string{"params", "ocfp_bloc"}, testBloc},
		{[]string{"params", "static_ip"}, "10.1.20.64"},
		{[]string{"params", "subnet_addr"}, "10.1.16.0/20"},
		{[]string{"params", "default_gateway"}, "10.1.16.1"},
		{[]string{"params", "ocfp_subnet"}, "ocfp-0"},
		{[]string{"params", "stemcell_os"}, "ubuntu-noble"},
		{[]string{"params", "stemcell_version"}, "1.647"},
		{[]string{"params", "stemcell_url"}, mgmtenv.PVEPins().StemcellURL},
		{[]string{"params", "stemcell_sha1"}, mgmtenv.PVEPins().StemcellSHA1},
		{[]string{"bosh-configs", "cpi", "pve_host"}, "10.1.16.1"},
		{[]string{"bosh-configs", "cpi", "pve_network_bridge"}, "ocfp-ocf"},
		{[]string{"bosh-configs", "cpi", "pve_port"}, uint64(8006)},
		{[]string{"bosh-configs", "cpi", "pve_verify_ssl"}, false},
		{[]string{"bosh-configs", "cpi", "pve_vmid_range_start"}, uint64(200)},
		{[]string{"bosh-configs", "cpi", "pve_parker_prefix"}, "bosh"},
	} {
		if got := at(t, doc, c.keys...); got != c.want {
			t.Errorf("%s = %#v, want %#v", strings.Join(c.keys, "."), got, c.want)
		}
	}

	if f := at(t, doc, "kit", "features"); fmt.Sprint(f) != "[ocfp internal-db source-releases internal-blobstore]" {
		t.Errorf("features %v", f)
	}

	if az := at(t, doc, "params", "availability_zones"); fmt.Sprint(az) != "["+testBloc+"-ocf-z1]" {
		t.Errorf("availability_zones %v", az)
	}

	if dns := at(t, doc, "bosh-configs", "cloud", "network_defaults", "subnets", "dns"); fmt.Sprint(dns) != "[10.1.16.1]" {
		t.Errorf("dns %v", dns)
	}

	// The director VM keeps the kit's size, as no evidence shows it is too
	// small.
	if at(t, doc, "bosh-configs", "cpi", "pve_bosh_ram") != nil {
		t.Error("the env file sizes the director VM")
	}

	if at(t, doc, "ocfp") != nil {
		t.Error("the ocf env declares an ocfp block, which would point the kit at its own config slug")
	}

	if bytes.Contains(r.Body, []byte("SECRET")) {
		t.Error("the env file carries the CPI token")
	}
}

// The CF blobstore's certificate comes from the bloc's internal CA, which
// the OCF director hands to every VM it deploys only when the env file
// adds it to the director's trusted certs. The env file looks the CA up
// in vault, so the file never holds the certificate.
func TestRenderOCFTrustsTheExternalCFBlobstoresCA(t *testing.T) {
	t.Parallel()

	store := "secret/config/" + testBloc + "/ocf/cf/blobstores/main"

	for _, c := range []struct {
		name  string
		entry map[string]any
		trust bool
	}{
		{"external with a CA", map[string]any{"mode": "external", "endpoint": "https://10.1.16.11:9000", "ca_cert": "PEM-OF-THE-BLOC-CA"}, true},
		{"external without TLS", map[string]any{"mode": "external", "endpoint": "http://10.1.16.11:9000"}, false},
		{"local", map[string]any{"mode": "local", "ca_cert": "PEM-OF-THE-BLOC-CA"}, false},
		{"not populated", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			in := ocfInputs()
			if c.entry != nil {
				in.Vault.(*fakeVault).paths[store] = c.entry
			}

			r, err := RenderOCF(in)
			if err != nil {
				t.Fatal(err)
			}

			doc := parsed(t, r.Body)

			if !c.trust {
				if doc["meta"] != nil {
					t.Errorf("the env file adds meta %v", doc["meta"])
				}

				return
			}

			trusted := at(t, doc, "meta", "ocfp", "certs", "trusted")

			want := `[(( append )) (( vault meta.ocfp.vault.config "/cf/blobstores/main:ca_cert" ))]`
			if fmt.Sprint(trusted) != want {
				t.Errorf("meta.ocfp.certs.trusted = %v, want %s", trusted, want)
			}

			if bytes.Contains(r.Body, []byte("PEM-OF-THE-BLOC-CA")) {
				t.Error("the env file carries the CA certificate itself")
			}
		})
	}
}

func TestRenderOCFTakesTheOverrides(t *testing.T) {
	t.Parallel()

	in := ocfInputs()
	in.Overrides = map[string]any{"node": "pve-1", "vmid_range_start": 4000, "parker_prefix": "lab"}

	r, err := RenderOCF(in)
	if err != nil {
		t.Fatal(err)
	}

	doc := parsed(t, r.Body)
	if at(t, doc, "bosh-configs", "cpi", "pve_node") != "pve-1" || at(t, doc, "bosh-configs", "cpi", "pve_vmid_range_start") != uint64(4000) ||
		at(t, doc, "bosh-configs", "cpi", "pve_parker_prefix") != "lab" {
		t.Errorf("rendered %+v\n%s", r, r.Body)
	}
}

// The OCF director runs the stemcell that the mgmt env pins, so both
// directors run the same one.
func TestRenderOCFTakesTheMgmtEnvsStemcell(t *testing.T) {
	t.Parallel()

	in := ocfInputs()
	in.MgmtOverrides = map[string]any{
		"stemcell_url":  "https://example.org/bosh-stemcell-1.700-openstack-kvm-ubuntu-noble.tgz",
		"stemcell_sha1": strings.Repeat("a", 40),
	}

	r, err := RenderOCF(in)
	if err != nil {
		t.Fatal(err)
	}

	doc := parsed(t, r.Body)
	if r.StemcellVersion != "1.700" || r.StemcellSHA1 != strings.Repeat("a", 40) ||
		at(t, doc, "params", "stemcell_url") != in.MgmtOverrides["stemcell_url"] || at(t, doc, "params", "stemcell_sha1") != r.StemcellSHA1 ||
		at(t, doc, "params", "stemcell_version") != "1.700" {
		t.Errorf("rendered %+v\n%s", r, r.Body)
	}
}

// A stemcell the mgmt env cannot pin, or one that is not ubuntu-noble, is
// refused with the OCF env's code.
func TestRenderOCFRefusesAStemcellTheMgmtEnvCannotPin(t *testing.T) {
	t.Parallel()

	for _, o := range []map[string]any{
		{"stemcell_url": "https://example.org/bosh-stemcell-1.700-openstack-kvm-ubuntu-noble.tgz"},
		{"stemcell_url": "http://example.org/s.tgz", "stemcell_sha1": strings.Repeat("a", 40)},
		{"stemcell_url": "https://example.org/s.tgz", "stemcell_sha1": strings.Repeat("a", 40)},
		{"stemcell_url": "https://example.org/bosh-stemcell-1.500-openstack-kvm-ubuntu-jammy.tgz", "stemcell_sha1": strings.Repeat("a", 40)},
	} {
		in := ocfInputs()
		in.MgmtOverrides = o

		_, err := RenderOCF(in)
		wantCode(t, err, CodeOCFConfigMissing)
	}
}

func TestRenderOCFRefusesBadOverrides(t *testing.T) {
	t.Parallel()

	for _, o := range []map[string]any{
		{"no_such_key": "x"},
		{"vmid_range_start": "lots"},
		// The OCF env has no stemcell of its own to set.
		{"stemcell_url": "https://example.org/bosh-stemcell-1.700-openstack-kvm-ubuntu-noble.tgz", "stemcell_sha1": strings.Repeat("a", 40)},
		{"node": "two\nlines"},
	} {
		in := ocfInputs()
		in.Overrides = o

		_, err := RenderOCF(in)
		wantCode(t, err, CodeOCFConfigMissing)
	}
}

func TestRenderOCFRefusesWhatVaultLacks(t *testing.T) {
	t.Parallel()

	for _, drop := range []string{"/ocf/cpi/pve", "/ocf/net/subnets/ocfp-0", "/ocf/net/subnets/ocfp-0/reserved-ips", "/mgmt/net/subnets/infra/reserved-ips"} {
		in := ocfInputs()
		v := labVault()
		delete(v.paths, "secret/config/"+testBloc+drop)
		in.Vault = v

		_, err := RenderOCF(in)
		wantCode(t, err, CodeOCFConfigMissing)
	}
}

func TestWriteRecodesAHandEditedFile(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "x.yml")

	changed, err := Write(p, []byte("a: 1\n"), CodeVaultEnvHandEdited)
	if err != nil || !changed {
		t.Fatalf("first write = %v, %v", changed, err)
	}

	changed, err = Write(p, []byte("a: 1\n"), CodeVaultEnvHandEdited)
	if err != nil || changed {
		t.Fatalf("same write = %v, %v", changed, err)
	}

	if err := os.WriteFile(p, []byte("a: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = Write(p, []byte("a: 1\n"), CodeOCFEnvHandEdited)
	wantCode(t, err, CodeOCFEnvHandEdited)
}

// The public CLI never names the closed product, and none of this
// package's files does either. The name is spelled out of its letters
// here, so that this file does not hold it.
func TestFilesNeverNameTheClosedProduct(t *testing.T) {
	t.Parallel()

	name := []byte{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73}

	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 3 {
		t.Fatalf("found %q, %v", files, err)
	}

	for _, p := range files {
		data, err := os.ReadFile(p) //nolint:gosec // a file of this package
		if err != nil {
			t.Fatal(err)
		}

		if bytes.Contains(bytes.ToLower(data), name) {
			t.Errorf("%s names the closed product", p)
		}
	}
}

func TestRenderOCFKeepsAStemcellPoolThatHoldsStemcells(t *testing.T) {
	t.Parallel()

	in := ocfInputs()

	r, err := RenderOCF(in)
	if err != nil {
		t.Fatal(err)
	}

	if v := at(t, parsed(t, r.Body), "bosh-configs", "cpi", "pve_stemcell_storage"); v != "local" || r.StemcellPool != "local" || r.StemcellPoolPicked {
		t.Errorf("pve_stemcell_storage = %v, pool %q picked %v, want vault's local, not picked", v, r.StemcellPool, r.StemcellPoolPicked)
	}
}

func TestRenderOCFReplacesABlockStemcellPool(t *testing.T) {
	t.Parallel()

	in := ocfInputs()
	v := ocfVault()
	v.paths["secret/config/"+testBloc+"/ocf/cpi/pve"]["stemcell_storage"] = "local-lvm"
	in.Vault = v

	r, err := RenderOCF(in)
	if err != nil {
		t.Fatal(err)
	}

	doc := parsed(t, r.Body)

	if v := at(t, doc, "bosh-configs", "cpi", "pve_stemcell_storage"); v != "local" {
		t.Errorf("pve_stemcell_storage = %v, want the local import pool, local", v)
	}

	if v := at(t, doc, "bosh-configs", "cpi", "pve_vm_storage"); v != "local-lvm" {
		t.Errorf("pve_vm_storage = %v, want vault's local-lvm", v)
	}

	if r.StemcellPool != "local" || !r.StemcellPoolPicked {
		t.Errorf("pool %q picked %v, want local, picked", r.StemcellPool, r.StemcellPoolPicked)
	}
}

func TestRenderOCFListsPoolsAtTheInfraGateway(t *testing.T) {
	t.Parallel()

	in := ocfInputs()
	v := ocfVault()
	v.paths["secret/config/"+testBloc+"/ocf/net/subnets/ocfp-0"]["gateway"] = "10.1.32.1"
	in.Vault = v

	r, err := RenderOCF(in)
	if err != nil {
		t.Fatal(err)
	}

	if host := at(t, parsed(t, r.Body), "bosh-configs", "cpi", "pve_host"); host != "10.1.32.1" {
		t.Errorf("pve_host = %v, want the ocfp-0 gateway", host)
	}
}

func TestRenderOCFRefusesStemcellPoolProblems(t *testing.T) {
	t.Parallel()

	for name, mod := range map[string]func(*Inputs){
		"an unfit override": func(in *Inputs) { in.Overrides = map[string]any{"stemcell_storage": "local-lvm"} },
		"no fit pool":       func(in *Inputs) { in.Pools = ocfPools(ocfLabPools()[0]) },
		"an unreadable list": func(in *Inputs) {
			in.Pools = func(pvepool.Conn, string) ([]pvepool.Pool, error) { return nil, errors.New("refused") }
		},
		"no credentials": func(in *Inputs) {
			v := ocfVault()
			delete(v.paths["secret/config/"+testBloc+"/ocf/cpi/pve"], "api_token")
			in.Vault = v
		},
		"no infra gateway": func(in *Inputs) {
			v := ocfVault()
			delete(v.paths, "secret/config/"+testBloc+"/mgmt/net/subnets/infra")
			in.Vault = v
		},
	} {
		in := ocfInputs()
		mod(&in)

		_, err := RenderOCF(in)
		if err == nil {
			t.Errorf("%s: rendered", name)

			continue
		}

		wantCode(t, err, CodeOCFConfigMissing)
	}
}

// oldOCFFile is an OCF env file rendered before local pools came first on
// one node, when this node's pick was the shared pool nfs-images.
const oldOCFFile = "testdata/ocf-shared-pool.yml"

// oldOCFInputs are the inputs that file was rendered from.
func oldOCFInputs(t *testing.T) Inputs {
	t.Helper()

	in := ocfInputs()
	v := ocfVault()
	v.paths["secret/config/"+testBloc+"/ocf/cpi/pve"]["stemcell_storage"] = "local-lvm"
	in.Vault = v

	written, err := mgmtenv.WrittenPool(oldOCFFile)
	if err != nil || written != "nfs-images" {
		t.Fatalf("written pool %q, %v, want nfs-images", written, err)
	}

	in.Written = written

	return in
}

func TestRenderOCFKeepsTheStemcellPoolTheEnvFileNames(t *testing.T) {
	t.Parallel()

	got, err := RenderOCF(oldOCFInputs(t))
	if err != nil {
		t.Fatal(err)
	}

	want, err := os.ReadFile(oldOCFFile)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(mgmtenv.Mark(got.Body), want) {
		t.Errorf("the render moved the file:\n%s", got.Body)
	}

	if got.UnfitPool != nil || got.StemcellPoolPicked || !strings.Contains(got.StemcellPoolNote, "keeping stemcell pool nfs-images") ||
		!strings.Contains(got.StemcellPoolNote, OCFOverridesKey+".stemcell_storage") {
		t.Errorf("unfit %v, picked %v, note %q", got.UnfitPool, got.StemcellPoolPicked, got.StemcellPoolNote)
	}
}

func TestRenderOCFMovesTheStemcellPoolWhenTheConfigNamesOne(t *testing.T) {
	t.Parallel()

	in := oldOCFInputs(t)
	in.Overrides = map[string]any{"stemcell_storage": "local"}

	got, err := RenderOCF(in)
	if err != nil {
		t.Fatal(err)
	}

	if got.StemcellPool != "local" || got.UnfitPool != nil {
		t.Errorf("pool %q, unfit %v, want local", got.StemcellPool, got.UnfitPool)
	}
}

func TestRenderOCFDoesNotMoveAnUnfitWrittenPool(t *testing.T) {
	t.Parallel()

	in := oldOCFInputs(t)
	pools := ocfLabPools()
	pools[2].ReadOnly = true
	in.Pools = ocfPools(pools...)

	got, err := RenderOCF(in)
	if err != nil {
		t.Fatal(err)
	}

	if got.StemcellPool != "nfs-images" {
		t.Errorf("pool %q, want nfs-images", got.StemcellPool)
	}

	wantCode(t, got.UnfitPool, CodeOCFConfigMissing)

	if got.UnfitPool != nil && !strings.Contains(got.UnfitPool.Error(), OCFOverridesKey+".stemcell_storage") {
		t.Errorf("refusal %q does not name the setting", got.UnfitPool)
	}
}
