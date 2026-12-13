package blocenv

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// cfVault is the lab vault with what `ocfp vault populate` writes for
// Cloud Foundry: the fqdns of the ocf scope, the HAProxy static, and the
// CF blobstore in external mode.
func cfVault() *fakeVault {
	v := labVault()
	ocf := "secret/config/" + testBloc + "/ocf"
	v.paths[ocf+"/net/subnets/ocfp-0/reserved-ips"]["haproxy_ip"] = "10.1.20.97"
	v.paths[ocf+"/fqdns"] = map[string]any{
		"base": "ocf.x.example.org", "system": "system.ocf.x.example.org", "apps": "apps.ocf.x.example.org",
		"shield": "shield.system.ocf.x.example.org", "grafana": "grafana.system.ocf.x.example.org",
		"blacksmith": "blacksmith.system.ocf.x.example.org", "concourse": "concourse.system.ocf.x.example.org",
	}
	mgmt := "secret/config/" + testBloc + "/mgmt"
	v.paths[mgmt+"/net/subnets/ocfp-0/reserved-ips"] = map[string]any{
		"concourse_ip": "10.1.20.7", "prometheus_ip": "10.1.20.8", "shield_ip": "10.1.20.9",
	}
	v.paths[mgmt+"/net/subnets/ocfp-1/reserved-ips"] = map[string]any{"doomsday_ip": "10.1.24.18"}
	v.paths[ocf+"/net/subnets/ocfp-1/reserved-ips"] = map[string]any{"blacksmith_ip": "10.1.24.67"}
	v.paths[cfBlobstorePath] = map[string]any{"mode": "external", "endpoint": "https://10.1.20.20:9000"}

	return v
}

// cfBlobstorePath is where `ocfp vault populate` writes the mode of the
// bloc's CF blobstore.
const cfBlobstorePath = "secret/config/" + testBloc + "/ocf/cf/blobstores/main"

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

	if r.BlobstoreMode != CFBlobstoreExternal {
		t.Errorf("blobstore mode %q", r.BlobstoreMode)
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
		{[]string{"kit", "version"}, "3.2.1"},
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

	if f := at(t, doc, "kit", "features"); fmt.Sprint(f) != "[ocfp haproxy self-signed pve-blobstore source-releases stratos-integration]" {
		t.Errorf("features %v", f)
	}

	// The HAProxy static is a vault grab, so the env file holds no address
	// of the bloc and follows vault if the static moves.
	if ips := at(t, doc, "params", "haproxy_ips"); fmt.Sprint(ips) != `[(( vault meta.ocfp.vault.config "/net/subnets/ocfp-0/reserved-ips:haproxy_ip" ))]` {
		t.Errorf("haproxy_ips %v", ips)
	}

	// The env leaves the trusted list to the kit, which adds the HAProxy CA
	// for the self-signed certificate and reads an org CA only when vault
	// holds one. Replacing the list would leave the Diego cells without the
	// HAProxy CA, so apps on them could not verify the system domain.
	if meta, ok := doc["meta"]; ok {
		t.Errorf("meta %v", meta)
	}

	// The fqdns come from vault through the kit, never as literals here.
	// The service routes are the one exception, because the kit reads
	// them as literal host names and addresses, so each render writes
	// them afresh from vault.
	params, _ := doc["params"].(map[string]any)
	delete(params, "ocfp_haproxy_service_routes")

	rest, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(rest, []byte("example.org")) || bytes.Contains(rest, []byte("10.1.")) {
		t.Errorf("the env file carries a literal from vault:\n%s", rest)
	}

	if bytes.Contains(r.Body, []byte("SECRET")) {
		t.Error("the env file carries the CPI token")
	}
}

// The CF env pins the stemcell the mgmt env pins, so the deploy never
// follows whatever the director happens to hold.
// The CF HAProxy routes each service UI's ocf-scope hostname to the
// service's static, with doomsday, which the ocf scope names no host for,
// under the system domain, and grafana in plain HTTP on its own port.
func TestRenderCFRoutesTheServiceUIs(t *testing.T) {
	t.Parallel()

	r, err := RenderCF(cfInputs())
	if err != nil {
		t.Fatal(err)
	}

	got := fmt.Sprint(at(t, parsed(t, r.Body), "params", "ocfp_haproxy_service_routes"))
	want := fmt.Sprint([]any{
		map[string]any{"hostname": "shield.system.ocf.x.example.org", "backend": "10.1.20.9", "ssl": "noverify"},
		map[string]any{"hostname": "grafana.system.ocf.x.example.org", "backend": "10.1.20.8", "port": uint64(3000), "ssl": "none"},
		map[string]any{"hostname": "blacksmith.system.ocf.x.example.org", "backend": "10.1.24.67", "ssl": "noverify"},
		map[string]any{"hostname": "doomsday.system.ocf.x.example.org", "backend": "10.1.24.18", "ssl": "noverify"},
		map[string]any{"hostname": "concourse.system.ocf.x.example.org", "backend": "10.1.20.7", "ssl": "noverify"},
	})

	if got != want {
		t.Errorf("routes\n got %s\nwant %s", got, want)
	}
}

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

// A bloc built in local blobstore mode has no artifacts store, so its CF
// env leaves out pve-blobstore, and the kit keeps CF's blobs on CF's own
// internal blobstore.
func TestRenderCFLeavesOutTheBlobstoreFeatureInLocalMode(t *testing.T) {
	t.Parallel()

	in := cfInputs()
	v := cfVault()
	v.paths[cfBlobstorePath] = map[string]any{"mode": "local", "status": "configured"}
	in.Vault = v

	r, err := RenderCF(in)
	if err != nil {
		t.Fatal(err)
	}

	if r.BlobstoreMode != CFBlobstoreLocal {
		t.Errorf("blobstore mode %q", r.BlobstoreMode)
	}

	if f := at(t, parsed(t, r.Body), "kit", "features"); fmt.Sprint(f) != "[ocfp haproxy self-signed source-releases stratos-integration]" {
		t.Errorf("features %v", f)
	}
}

// A released kit is pinned to the release the env's features need, so the
// deploy never takes an older kit that the repository happens to hold. A
// kit checkout linked into the repository has no release, so its env
// names latest.
func TestRenderCFPinsTheKitRelease(t *testing.T) {
	t.Parallel()

	r, err := RenderCF(cfInputs())
	if err != nil {
		t.Fatal(err)
	}

	if r.KitVersion != CFKitVersion || CFKitVersion != "3.2.1" {
		t.Errorf("kit version %q, pinned %q", r.KitVersion, CFKitVersion)
	}

	in := cfInputs()
	in.Kit = "dev"

	r, err = RenderCF(in)
	if err != nil {
		t.Fatal(err)
	}

	if v := at(t, parsed(t, r.Body), "kit", "version"); v != "latest" || r.KitVersion != "" {
		t.Errorf("a dev kit's version %v, rendered %q", v, r.KitVersion)
	}
}

// NFS volume services are the operator's choice, off unless the bloc
// config's deployments.cf.ocf.nfs_volume_services turns them on.
func TestRenderCFTurnsOnNFSVolumeServicesFromTheBlocConfig(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		overrides map[string]any
		want      string
	}{
		{nil, "[ocfp haproxy self-signed pve-blobstore source-releases stratos-integration]"},
		{map[string]any{"nfs_volume_services": false}, "[ocfp haproxy self-signed pve-blobstore source-releases stratos-integration]"},
		{map[string]any{"nfs_volume_services": true}, "[ocfp haproxy self-signed pve-blobstore source-releases stratos-integration nfs-volume-services]"},
	} {
		in := cfInputs()
		in.Overrides = c.overrides

		r, err := RenderCF(in)
		if err != nil {
			t.Fatal(err)
		}

		if f := at(t, parsed(t, r.Body), "kit", "features"); fmt.Sprint(f) != c.want {
			t.Errorf("overrides %v: features %v, want %s", c.overrides, f, c.want)
		}
	}
}

func TestRenderCFRefusesANFSChoiceThatIsNotABool(t *testing.T) {
	t.Parallel()

	for _, v := range []any{"yes", 1, "true"} {
		in := cfInputs()
		in.Overrides = map[string]any{"nfs_volume_services": v}

		_, err := RenderCF(in)
		wantCode(t, err, CodeCFConfigMissing)

		if err != nil && !strings.Contains(err.Error(), CFOverridesKey+".nfs_volume_services") {
			t.Errorf("the refusal %q does not name the key", err)
		}
	}
}

// A blobstore mode the render does not know, or none at all, is refused
// by name rather than guessed at.
func TestRenderCFRefusesAnUnknownBlobstoreMode(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name string
		blob map[string]any
		want string
	}{
		{"no config", nil, "names no blobstore mode"},
		{"no mode", map[string]any{"status": "configured"}, "names no blobstore mode"},
		{"empty mode", map[string]any{"mode": ""}, "names no blobstore mode"},
		{"not a string", map[string]any{"mode": 3}, "names no blobstore mode"},
		{"internal", map[string]any{"mode": "internal"}, `the blobstore mode "internal"`},
		{"capitalized", map[string]any{"mode": "Local"}, `the blobstore mode "Local"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			in := cfInputs()
			v := cfVault()

			if c.blob == nil {
				delete(v.paths, cfBlobstorePath)
			} else {
				v.paths[cfBlobstorePath] = c.blob
			}

			in.Vault = v

			_, err := RenderCF(in)
			wantCode(t, err, CodeCFConfigMissing)

			if err != nil && (!strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), cfBlobstorePath)) {
				t.Errorf("the refusal %q does not say %q at %s", err, c.want, cfBlobstorePath)
			}
		})
	}
}

func TestRenderCFRefusesWhatVaultLacks(t *testing.T) {
	t.Parallel()

	ocf := "secret/config/" + testBloc + "/ocf"
	mgmt := "secret/config/" + testBloc + "/mgmt"

	for _, drop := range []struct{ path, key string }{
		{ocf + "/fqdns", "system"},
		{ocf + "/fqdns", "apps"},
		{ocf + "/fqdns", "base"},
		{ocf + "/net/subnets/ocfp-0/reserved-ips", "haproxy_ip"},
		{ocf + "/net/subnets/ocfp-0/reserved-ips", "bosh_ip"},
		{ocf + "/fqdns", "shield"},
		{ocf + "/fqdns", "grafana"},
		{ocf + "/fqdns", "blacksmith"},
		{ocf + "/fqdns", "concourse"},
		{mgmt + "/net/subnets/ocfp-0/reserved-ips", "shield_ip"},
		{mgmt + "/net/subnets/ocfp-0/reserved-ips", "prometheus_ip"},
		{mgmt + "/net/subnets/ocfp-0/reserved-ips", "concourse_ip"},
		{mgmt + "/net/subnets/ocfp-1/reserved-ips", "doomsday_ip"},
		{ocf + "/net/subnets/ocfp-1/reserved-ips", "blacksmith_ip"},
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
