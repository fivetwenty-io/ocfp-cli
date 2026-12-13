package blocenv

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The domains the test vault's ocf fqdns alias, in the order the aliases
// list them.
var testDNSAliasDomains = []string{ //nolint:gochecknoglobals // the test's fixed list
	"_.system.ocf.x.example.org", "system.ocf.x.example.org",
	"_.apps.ocf.x.example.org", "apps.ocf.x.example.org",
}

// testHAProxyTarget is the name every alias points at: every healthy
// instance of CF's HAProxy, with each label in the form bosh-dns answers
// for, which drops the dots of the cf kit's network name.
func testHAProxyTarget() string {
	return "*.haproxy." + testBloc + "-ocfcfnet-ocf." + testBloc + "-ocf-cf.bosh"
}

// The runtime config names the bloc's system and apps domains, each as
// itself and as `_.` for any one label in front of it, and points every
// alias at CF's HAProxy. Its job comes from ocfp's own release, whose name
// no deployment pins, so it goes on every deployment of the OCF director,
// CF's and those that carry their own bosh-dns-aliases among them.
func TestRenderOCFDNSAliasesPointsTheDomainsAtCFsHAProxy(t *testing.T) {
	t.Parallel()

	r, err := RenderOCFDNSAliases(cfInputs(), CodeCFConfigMissing)
	if err != nil {
		t.Fatal(err)
	}

	if r.Name != DNSAliasesConfig || DNSAliasesConfig != "ocfp-dns-aliases" {
		t.Errorf("name %q", r.Name)
	}

	if !slices.Equal(r.Domains, testDNSAliasDomains) {
		t.Errorf("domains %q", r.Domains)
	}

	doc := parsed(t, r.Body)

	releases := fmt.Sprint(at(t, doc, "releases"))
	if want := fmt.Sprint([]any{map[string]any{"name": r.Release.Name, "version": r.Release.Version}}); releases != want {
		t.Errorf("releases\n got %s\nwant %s", releases, want)
	}

	if r.Release.Name != "ocfp-dns-aliases" || r.Release.Name == "bosh-dns-aliases" {
		t.Errorf("release %q", r.Release.Name)
	}

	addons, ok := at(t, doc, "addons").([]any)
	if !ok || len(addons) != 1 {
		t.Fatalf("addons %#v", at(t, doc, "addons"))
	}

	addon, _ := addons[0].(map[string]any)
	if addon["name"] != "ocfp-dns-aliases" {
		t.Errorf("addon name %v", addon["name"])
	}

	for _, k := range []string{"include", "exclude"} {
		if v, ok := addon[k]; ok {
			t.Errorf("the addon limits itself with an %s: %v", k, v)
		}
	}

	jobs, _ := addon["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("jobs %#v", addon["jobs"])
	}

	job, _ := jobs[0].(map[string]any)
	if job["name"] != dnsAliasesJob || job["release"] != r.Release.Name || dnsAliasesJob == "aliases" {
		t.Errorf("job %v of release %v", job["name"], job["release"])
	}

	aliases, _ := at(t, job, "properties", "aliases").(map[string]any)
	if len(aliases) != len(testDNSAliasDomains) {
		t.Errorf("aliases %v", aliases)
	}

	for _, d := range testDNSAliasDomains {
		if got := fmt.Sprint(aliases[d]); got != fmt.Sprint([]any{testHAProxyTarget()}) {
			t.Errorf("%s answers with %s, want [%s]", d, got, testHAProxyTarget())
		}
	}
}

// The apply compares the director's copy with the render, so the same vault
// renders the same config and the same release.
func TestRenderOCFDNSAliasesIsStable(t *testing.T) {
	t.Parallel()

	a, err := RenderOCFDNSAliases(cfInputs(), CodeCFConfigMissing)
	if err != nil {
		t.Fatal(err)
	}

	b, err := RenderOCFDNSAliases(cfInputs(), CodeCFConfigMissing)
	if err != nil {
		t.Fatal(err)
	}

	if string(a.Body) != string(b.Body) || string(a.Release.Tarball) != string(b.Release.Tarball) {
		t.Error("two renders differ")
	}
}

// bosh-dns answers for a target name in its canonical form: lowercase, with
// an underscore as a hyphen and every other character but a letter, a digit,
// a hyphen, or the query's star dropped.
func TestDNSAliasLabelIsWhatBoshDNSAnswersFor(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"haproxy":              "haproxy",
		"x-ocf.cf.net-ocf":     "x-ocfcfnet-ocf",
		"Diego_Cell":           "diego-cell",
		"cf_123.default/a b!c": "cf-123defaultabc",
	} {
		if got := dnsAliasLabel(in); got != want {
			t.Errorf("dnsAliasLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderOCFDNSAliasesRefusesWhatVaultLacks(t *testing.T) {
	t.Parallel()

	fqdns := "secret/config/" + testBloc + "/ocf/fqdns"

	for _, key := range []string{"system", "apps"} {
		in := cfInputs()
		v := cfVault()
		delete(v.paths[fqdns], key)
		in.Vault = v

		_, err := RenderOCFDNSAliases(in, CodeServicesConfigMissing)
		wantCode(t, err, CodeServicesConfigMissing)

		if err != nil && !strings.Contains(err.Error(), key) {
			t.Errorf("the refusal %q does not name %s", err, key)
		}
	}

	for _, bad := range []string{"", "Not A Domain", "system..example.org", "-system.example.org", "_.system.example.org"} {
		in := cfInputs()
		v := cfVault()
		v.paths[fqdns]["apps"] = bad
		in.Vault = v

		_, err := RenderOCFDNSAliases(in, CodeCFConfigMissing)
		wantCode(t, err, CodeCFConfigMissing)
	}

	in := cfInputs()
	in.Bloc = "Not A Bloc"

	_, err := RenderOCFDNSAliases(in, CodeCFConfigMissing)
	wantCode(t, err, CodeCFConfigMissing)
}

// CF takes the aliases from the runtime config like every other deployment,
// so its env file adds no aliases of its own, and its render carries the
// same runtime config as the services'.
func TestRenderCFTakesTheRuntimeConfigsAliases(t *testing.T) {
	t.Parallel()

	in := cfInputs()

	cf, err := RenderCF(in)
	if err != nil {
		t.Fatal(err)
	}

	rc, err := RenderOCFDNSAliases(in, CodeCFConfigMissing)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(cf.DNSAliases.Domains, rc.Domains) || string(cf.DNSAliases.Body) != string(rc.Body) {
		t.Errorf("the CF render's runtime config differs from the services'\n%s\n%s", cf.DNSAliases.Body, rc.Body)
	}

	doc := parsed(t, cf.Body)
	if v, ok := doc["addons"]; ok {
		t.Errorf("the CF env adds addons of its own: %v", v)
	}

	if strings.Contains(string(cf.Body), "dns_aliases") || strings.Contains(string(cf.Body), "bosh-dns-aliases") {
		t.Errorf("the CF env still carries aliases of its own:\n%s", cf.Body)
	}
}
