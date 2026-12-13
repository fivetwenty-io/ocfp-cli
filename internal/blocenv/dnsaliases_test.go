package blocenv

import (
	"fmt"
	"regexp"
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

// testHAProxyTarget is the target every alias points at, CF's HAProxy.
func testHAProxyTarget() map[string]any {
	return map[string]any{
		"deployment":     testBloc + "-ocf-cf",
		"domain":         "bosh",
		"instance_group": "haproxy",
		"network":        testBloc + "-ocf.cf.net-ocf",
		"query":          "*",
	}
}

// aliasesOf returns the domain and the targets of each alias in list.
func aliasesOf(t *testing.T, list []any) ([]string, []string) {
	t.Helper()

	domains := make([]string, 0, len(list))
	targets := make([]string, 0, len(list))

	for _, a := range list {
		m, ok := a.(map[string]any)
		if !ok {
			t.Fatalf("an alias is not a map: %#v", a)
		}

		d, _ := m["domain"].(string)
		domains = append(domains, d)
		targets = append(targets, fmt.Sprint(m["targets"]))
	}

	return domains, targets
}

// The runtime config names the bloc's system and apps domains, each as
// itself and as `_.` for any one label in front of it, and points every
// alias at CF's HAProxy. It goes on every deployment of the OCF director
// but CF's, whose own aliases addon carries the same aliases.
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
	if want := fmt.Sprint([]any{map[string]any{
		"name": "bosh-dns-aliases", "version": "0.0.5",
		"url":  "https://bosh.io/d/github.com/cloudfoundry/bosh-dns-aliases-release?v=0.0.5",
		"sha1": "sha256:a140a3e0aef083c1b356970ddd27fe6a84d7d9272a4dded7c3cb4e55d0e4247e",
	}}); releases != want {
		t.Errorf("releases\n got %s\nwant %s", releases, want)
	}

	addons, ok := at(t, doc, "addons").([]any)
	if !ok || len(addons) != 1 {
		t.Fatalf("addons %#v", at(t, doc, "addons"))
	}

	addon, _ := addons[0].(map[string]any)
	if addon["name"] != "ocfp-dns-aliases" {
		t.Errorf("addon name %v", addon["name"])
	}

	if _, ok := addon["include"]; ok {
		t.Errorf("the addon limits itself with an include: %v", addon["include"])
	}

	if got := fmt.Sprint(addon["exclude"]); got != fmt.Sprint(map[string]any{"deployments": []any{testBloc + "-ocf-cf"}}) {
		t.Errorf("exclude %s", got)
	}

	jobs, _ := addon["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("jobs %#v", addon["jobs"])
	}

	job, _ := jobs[0].(map[string]any)
	if job["name"] != "bosh-dns-aliases" || job["release"] != "bosh-dns-aliases" {
		t.Errorf("job %v of release %v", job["name"], job["release"])
	}

	list, _ := at(t, job, "properties", "aliases").([]any)
	domains, targets := aliasesOf(t, list)

	if !slices.Equal(domains, testDNSAliasDomains) {
		t.Errorf("alias domains %q", domains)
	}

	want := fmt.Sprint([]any{testHAProxyTarget()})
	for i, got := range targets {
		if got != want {
			t.Errorf("targets of %s\n got %s\nwant %s", domains[i], got, want)
		}
	}
}

// The apply compares the director's copy with the render, so the same vault
// renders the same bytes.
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

	if string(a.Body) != string(b.Body) {
		t.Errorf("two renders differ\n%s\n%s", a.Body, b.Body)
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

// cfAliasExpr matches the two forms the CF env names an aliased domain in,
// both of which read the domain from the env's own vault lookup.
var cfAliasExpr = regexp.MustCompile(`^\(\( (concat "_\." |grab )meta\.ocfp\.dns_aliases\.([a-z]+) \)\)$`)

// CF carries the runtime config's aliases in its own aliases addon, which
// the runtime config leaves CF out of, so the two must always alias the
// same domains to the same target. The CF env reads each domain with the
// vault operator, which the test resolves from the same vault the runtime
// config was rendered from.
func TestRenderCFCarriesTheRuntimeConfigsAliases(t *testing.T) {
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

	excluded := fmt.Sprint(at(t, parsed(t, rc.Body), "addons").([]any)[0].(map[string]any)["exclude"])
	if want := fmt.Sprint(map[string]any{"deployments": []any{cf.Deployment}}); excluded != want {
		t.Errorf("the runtime config excludes %s, not the CF env's deployment %s", excluded, cf.Deployment)
	}

	fqdns := in.Vault.(*fakeVault).paths["secret/config/"+testBloc+"/ocf/fqdns"]
	lookups, _ := at(t, doc, "meta", "ocfp", "dns_aliases").(map[string]any)
	resolved := map[string]string{}

	for key, v := range lookups {
		if want := `(( vault meta.ocfp.vault.config "/fqdns:` + key + `" ))`; v != want {
			t.Errorf("meta.ocfp.dns_aliases.%s = %v, want %s", key, v, want)
		}

		resolved[key], _ = fqdns[key].(string)
	}

	addons, _ := at(t, doc, "addons").([]any)
	if len(addons) != 1 {
		t.Fatalf("addons %#v", at(t, doc, "addons"))
	}

	addon, _ := addons[0].(map[string]any)
	jobs, _ := addon["jobs"].([]any)
	job, _ := jobs[0].(map[string]any)

	if addon["name"] != "bosh-dns-aliases" || job["name"] != "bosh-dns-aliases" || len(jobs) != 1 {
		t.Fatalf("the CF env does not extend cf-deployment's aliases addon: %v", addon)
	}

	list, _ := at(t, job, "properties", "aliases").([]any)
	if len(list) == 0 || list[0] != "(( append ))" {
		t.Fatalf("the CF env replaces cf-deployment's aliases in place of appending to them: %v", list)
	}

	exprs, targets := aliasesOf(t, list[1:])

	domains := make([]string, 0, len(exprs))
	for _, e := range exprs {
		m := cfAliasExpr.FindStringSubmatch(e)
		if m == nil || resolved[m[2]] == "" {
			t.Fatalf("the CF env names an aliased domain as %q, which reads no vault lookup", e)
		}

		if strings.HasPrefix(m[1], "concat") {
			domains = append(domains, "_."+resolved[m[2]])
		} else {
			domains = append(domains, resolved[m[2]])
		}
	}

	if !slices.Equal(domains, rc.Domains) {
		t.Errorf("CF aliases %q, the runtime config %q", domains, rc.Domains)
	}

	rcList, _ := at(t, parsed(t, rc.Body), "addons").([]any)[0].(map[string]any)["jobs"].([]any)[0].(map[string]any)["properties"].(map[string]any)["aliases"].([]any)
	_, rcTargets := aliasesOf(t, rcList)

	if !slices.Equal(targets, rcTargets) {
		t.Errorf("CF targets %q, the runtime config's %q", targets, rcTargets)
	}
}
