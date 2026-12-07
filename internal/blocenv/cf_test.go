package blocenv

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// cfVault is the lab vault with what `ocfp vault populate` writes for
// Cloud Foundry: the fqdns of the ocf scope and the HAProxy static.
func cfVault() *fakeVault {
	v := labVault()
	ocf := "secret/config/" + testBloc + "/ocf"
	v.paths[ocf+"/net/subnets/ocfp-0/reserved-ips"]["haproxy_ip"] = "10.1.20.97"
	v.paths[ocf+"/fqdns"] = map[string]any{
		"base": "ocf.x.example.org", "system": "system.ocf.x.example.org", "apps": "apps.ocf.x.example.org",
	}

	return v
}

func cfInputs() Inputs {
	in := labInputs()
	in.Repo = "cf"
	in.Kit = "cf"
	in.Vault = cfVault()

	return in
}

func TestRenderCFWritesTheCloudFoundryEnv(t *testing.T) {
	t.Parallel()

	r, err := RenderCF(cfInputs())
	if err != nil {
		t.Fatal(err)
	}

	if r.Env != testBloc+"-ocf" || r.Repo != "cf" || r.Deployment != testBloc+"-ocf-cf" || r.DirectorIP != "10.1.20.64" {
		t.Errorf("rendered %+v", r.Rendered)
	}

	if r.HAProxyIP != "10.1.20.97" || r.SystemDomain != "system.ocf.x.example.org" || r.AppsDomain != "apps.ocf.x.example.org" {
		t.Errorf("edge %q %q %q", r.HAProxyIP, r.SystemDomain, r.AppsDomain)
	}

	if r.StemcellOS != "ubuntu-noble" || r.StemcellVersion != "1.647" {
		t.Errorf("stemcell %q %q", r.StemcellOS, r.StemcellVersion)
	}

	doc := parsed(t, r.Body)

	for _, c := range []struct {
		keys []string
		want any
	}{
		{[]string{"genesis", "env"}, testBloc + "-ocf"},
		{[]string{"genesis", "bosh_env"}, testBloc + "-ocf@/secret/exodus/"},
		{[]string{"genesis", "entomb"}, true},
		{[]string{"genesis", "min_version"}, "3.2.0"},
		{[]string{"kit", "name"}, "cf"},
		{[]string{"kit", "iaas"}, "pve"},
		{[]string{"kit", "scale"}, "dev"},
		{[]string{"params", "ocfp_vault_config_slug"}, testBloc + "/ocf"},
		{[]string{"params", "ocfp_env_scale"}, "dev"},
		{[]string{"params", "stemcell_os"}, "ubuntu-noble"},
		{[]string{"params", "stemcell_version"}, "1.647"},
		{[]string{"params", "skip_ssl_validation"}, true},
		{[]string{"params", "dns_cache"}, true},
		{[]string{"params", "haproxy_instances"}, uint64(1)},
		{[]string{"params", "diego_cell_instances"}, uint64(1)},
		{[]string{"params", "router_instances"}, uint64(1)},
		{[]string{"params", "uaa_instances"}, uint64(1)},
		{[]string{"bosh-configs", "cpi", "pve_diego_cell_ram"}, uint64(16384)},
		{[]string{"bosh-configs", "cloud", "networks", "ocf", "allocation", "size"}, uint64(18)},
	} {
		if got := at(t, doc, c.keys...); got != c.want {
			t.Errorf("%s = %#v, want %#v", strings.Join(c.keys, "."), got, c.want)
		}
	}

	if f := at(t, doc, "kit", "features"); fmt.Sprint(f) != "[ocfp haproxy self-signed pve-blobstore source-releases]" {
		t.Errorf("features %v", f)
	}

	// The HAProxy static is a vault grab, so the env file holds no address
	// of the bloc and follows vault if the static moves.
	if ips := at(t, doc, "params", "haproxy_ips"); fmt.Sprint(ips) != `[(( vault meta.ocfp.vault.config "/net/subnets/ocfp-0/reserved-ips:haproxy_ip" ))]` {
		t.Errorf("haproxy_ips %v", ips)
	}

	// The trusted list is replaced, because the lab holds no org PKI for
	// the kit's default to read.
	if tr := at(t, doc, "meta", "ocfp", "certs", "trusted"); fmt.Sprint(tr) != "[(( replace ))]" {
		t.Errorf("certs.trusted %v", tr)
	}

	// The fqdns come from vault through the kit, never as literals here.
	if bytes.Contains(r.Body, []byte("example.org")) || bytes.Contains(r.Body, []byte("10.1.")) {
		t.Errorf("the env file carries a literal from vault:\n%s", r.Body)
	}

	if bytes.Contains(r.Body, []byte("SECRET")) {
		t.Error("the env file carries the CPI token")
	}
}

// The CF env pins the stemcell the mgmt env pins, so the deploy never
// follows whatever the director happens to hold.
func TestRenderCFTakesTheMgmtEnvsStemcell(t *testing.T) {
	t.Parallel()

	in := cfInputs()
	in.MgmtOverrides = map[string]any{
		"stemcell_url":  "https://example.org/bosh-stemcell-1.700-openstack-kvm-ubuntu-noble.tgz",
		"stemcell_sha1": strings.Repeat("a", 40),
	}

	r, err := RenderCF(in)
	if err != nil {
		t.Fatal(err)
	}

	if r.StemcellVersion != "1.700" || at(t, parsed(t, r.Body), "params", "stemcell_version") != "1.700" {
		t.Errorf("rendered %+v\n%s", r.Rendered, r.Body)
	}
}

func TestRenderCFRefusesWhatVaultLacks(t *testing.T) {
	t.Parallel()

	ocf := "secret/config/" + testBloc + "/ocf"

	for _, drop := range []struct{ path, key string }{
		{ocf + "/fqdns", "system"},
		{ocf + "/fqdns", "apps"},
		{ocf + "/fqdns", "base"},
		{ocf + "/net/subnets/ocfp-0/reserved-ips", "haproxy_ip"},
		{ocf + "/net/subnets/ocfp-0/reserved-ips", "bosh_ip"},
	} {
		in := cfInputs()
		v := cfVault()
		delete(v.paths[drop.path], drop.key)
		in.Vault = v

		_, err := RenderCF(in)
		wantCode(t, err, CodeCFConfigMissing)

		if err != nil && !strings.Contains(err.Error(), drop.key) {
			t.Errorf("the refusal %q does not name %s", err, drop.key)
		}
	}
}

func TestRenderCFRefusesOverridesAndABadBloc(t *testing.T) {
	t.Parallel()

	in := cfInputs()
	in.Overrides = map[string]any{"diego_cell_ram": 1}

	_, err := RenderCF(in)
	wantCode(t, err, CodeCFConfigMissing)

	in = cfInputs()
	in.Bloc = "Not A Bloc"

	_, err = RenderCF(in)
	wantCode(t, err, CodeCFConfigMissing)

	in = cfInputs()
	in.MgmtOverrides = map[string]any{"stemcell_url": "https://example.org/bosh-stemcell-1.500-openstack-kvm-ubuntu-jammy.tgz", "stemcell_sha1": strings.Repeat("a", 40)}

	_, err = RenderCF(in)
	wantCode(t, err, CodeCFConfigMissing)
}

func TestRenderCFPassesOnAFailedRead(t *testing.T) {
	t.Parallel()

	in := cfInputs()
	v := cfVault()
	v.fail = map[string]bool{"secret/config/" + testBloc + "/ocf/fqdns": true}
	in.Vault = v

	_, err := RenderCF(in)

	var r *mgmtenv.Refusal
	if err == nil || bytes.Contains([]byte(err.Error()), []byte("SECRET")) {
		t.Fatalf("err = %v", err)
	}

	if errors.As(err, &r) {
		t.Fatalf("a failed read is refused as %s, and should pass as an error", r.Code)
	}
}
