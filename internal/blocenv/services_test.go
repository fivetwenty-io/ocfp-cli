package blocenv

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// servicesVault is the lab vault with what `ocfp vault populate` writes for
// the platform services: the statics of the tiered reserved-IP map in each
// scope and the fqdns the kits read.
func servicesVault() *fakeVault {
	v := labVault()
	mgmt := "secret/config/" + testBloc + "/mgmt"
	ocf := "secret/config/" + testBloc + "/ocf"

	v.paths[mgmt+"/net/subnets/ocfp-0/reserved-ips"] = map[string]any{
		"jumpbox_ip": "10.1.20.6", "concourse_ip": "10.1.20.7", "prometheus_ip": "10.1.20.8", "shield_ip": "10.1.20.9",
	}
	v.paths[mgmt+"/net/subnets/ocfp-1/reserved-ips"] = map[string]any{"jumpbox_ip": "10.1.24.6", "doomsday_ip": "10.1.24.18"}
	v.paths[mgmt+"/fqdns"] = map[string]any{
		"shield": "shield.x.example.org", "prometheus": "prometheus.x.example.org", "grafana": "grafana.x.example.org",
		"alertmanager": "alertmanager.x.example.org", "concourse": "concourse.x.example.org",
	}
	v.paths[ocf+"/net/subnets/ocfp-0/reserved-ips"]["haproxy_ip"] = "10.1.20.97"
	v.paths[ocf+"/net/subnets/ocfp-1/reserved-ips"] = map[string]any{"blacksmith_ip": "10.1.24.67"}
	v.paths[ocf+"/fqdns"] = map[string]any{"blacksmith": "blacksmith.x.example.org", "system": "system.x.example.org"}
	v.paths[ocf+"/cf/blobstores/main"] = map[string]any{"mode": CFBlobstoreExternal}

	return v
}

// localServicesInputs are servicesInputs for a bloc whose CF keeps its
// blobs locally, so the bloc has no artifacts store.
func localServicesInputs() ServicesInputs {
	in := servicesInputs()
	v := servicesVault()
	v.paths["secret/config/"+testBloc+"/ocf/cf/blobstores/main"] = map[string]any{"mode": CFBlobstoreLocal}
	in.Vault = v

	return in
}

func servicesInputs() ServicesInputs {
	in := labInputs()
	in.Kit, in.Repo = "", ""
	in.Vault = servicesVault()

	return ServicesInputs{Inputs: in}
}

// service returns the rendered service of the name, or fails the test.
func service(t *testing.T, r RenderedServices, name string) RenderedService {
	t.Helper()

	for _, s := range r.Services {
		if s.Service == name {
			return s
		}
	}

	t.Fatalf("no service %s in %+v", name, r.Services)

	return RenderedService{}
}

func TestRenderServicesMgmtRendersEachServiceInOrder(t *testing.T) {
	t.Parallel()

	r, err := RenderServicesMgmt(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	if r.Env != testBloc+"-mgmt" || r.DirectorIP != "10.1.16.4" {
		t.Errorf("rendered env %q director %q", r.Env, r.DirectorIP)
	}

	var names []string
	for _, s := range r.Services {
		names = append(names, s.Service)
	}

	// SHIELD goes first so that its runtime config reaches every later
	// deploy.
	if !slices.Equal(names, []string{"shield", "prometheus", "doomsday", "concourse", "jumpbox"}) {
		t.Fatalf("services %q", names)
	}

	for _, c := range []struct{ name, repo, static string }{
		{"shield", "shield", "10.1.20.9"},
		{"prometheus", "prometheus", "10.1.20.8"},
		{"doomsday", "doomsday", "10.1.24.18"},
		{"concourse", "concourse", "10.1.20.7"},
		{"jumpbox", "jumpbox", "10.1.24.6"},
	} {
		s := service(t, r, c.name)
		if s.Env != testBloc+"-mgmt" || s.Repo != c.repo || s.Deployment != testBloc+"-mgmt-"+c.repo {
			t.Errorf("%s: env %q repo %q deployment %q", c.name, s.Env, s.Repo, s.Deployment)
		}

		if s.StaticIP != c.static || s.DirectorIP != "10.1.16.4" || s.MgmtDirectorIP != "10.1.16.4" {
			t.Errorf("%s: static %q director %q", c.name, s.StaticIP, s.DirectorIP)
		}

		doc := parsed(t, s.Body)

		for _, k := range []struct {
			keys []string
			want any
		}{
			{[]string{"genesis", "env"}, testBloc + "-mgmt"},
			{[]string{"genesis", "bosh_env"}, testBloc + "-mgmt"},
			{[]string{"genesis", "min_version"}, "3.2.0"},
			{[]string{"kit", "iaas"}, "pve"},
			{[]string{"kit", "scale"}, "dev"},
			{[]string{"ocfp", "bloc"}, testBloc},
			{[]string{"params", "ocfp_vault_config_slug"}, testBloc + "/mgmt"},
			{[]string{"params", "stemcell_os"}, "ubuntu-noble"},
			{[]string{"params", "stemcell_version"}, "1.647"},
			{[]string{"bosh-configs", "cpi", "pve_network_bridge"}, "ocfp"},
			{[]string{"bosh-configs", "cpi", "pve_disk_storage"}, "local-lvm-data"},
		} {
			if got := at(t, doc, k.keys...); got != k.want {
				t.Errorf("%s: %s = %#v, want %#v", c.name, strings.Join(k.keys, "."), got, k.want)
			}
		}

		// Only the kits that size their VMs by it read the scale, and no
		// service kit reads dns_cache.
		wantScale := map[string]any{"shield": "dev", "prometheus": "dev", "concourse": "dev"}[c.name]
		if got := at(t, doc, "params", "ocfp_env_scale"); got != wantScale {
			t.Errorf("%s: params.ocfp_env_scale = %#v, want %#v", c.name, got, wantScale)
		}

		if got := at(t, doc, "params", "dns_cache"); got != nil {
			t.Errorf("%s: params.dns_cache = %#v", c.name, got)
		}

		// The statics and fqdns reach the kit through vault, never as
		// literals in the env file.
		if bytes.Contains(s.Body, []byte("example.org")) || bytes.Contains(s.Body, []byte("10.1.")) || bytes.Contains(s.Body, []byte("SECRET")) {
			t.Errorf("%s: the env file carries a literal from vault:\n%s", c.name, s.Body)
		}
	}
}

func TestRenderServicesMgmtNamesEachKitsFeatures(t *testing.T) {
	t.Parallel()

	r, err := RenderServicesMgmt(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]string{
		"shield":     "[ocfp]",
		"prometheus": "[ocfp self-signed-cert]",
		"doomsday":   "[ocfp]",
		"concourse":  "[ocfp internal-db self-signed-cert prometheus]",
		"jumpbox":    "[ocfp]",
	} {
		doc := parsed(t, service(t, r, name).Body)
		if got := fmt.Sprint(at(t, doc, "kit", "features")); got != want {
			t.Errorf("%s features %s, want %s", name, got, want)
		}
	}

	// Concourse's links resolve by address, since the bloc's BOSH DNS does
	// not resolve its dotted network names.
	if got := at(t, parsed(t, service(t, r, "concourse").Body), "features", "use_dns_addresses"); got != false {
		t.Errorf("concourse use_dns_addresses %#v", got)
	}

	if got := at(t, parsed(t, service(t, r, "shield").Body), "features"); got != nil {
		t.Errorf("shield has a features overlay %#v", got)
	}
}

// Each service names where Genesis keeps its secrets, so a step that
// reads one of them, such as SHIELD's webdav store password, finds it.
func TestRenderServicesNameEachSecretsBase(t *testing.T) {
	t.Parallel()

	r, err := RenderServicesMgmt(localServicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	base := "secret/" + strings.ReplaceAll(testBloc, "-", "/") + "/mgmt/"
	for name, kit := range map[string]string{"shield": "shield", "doomsday": "doomsday", "jumpbox": "jumpbox"} {
		if got := service(t, r, name).SecretsBase; got != base+kit {
			t.Errorf("%s secrets base %q, want %q", name, got, base+kit)
		}
	}
}

// The prometheus kit builds the director's exodus path in spruce from
// genesis.bosh_env plus "/bosh", so the env must name its director
// bare. A Genesis "@<mount>" suffix there leaves the kit reading a
// path that does not exist.
func TestRenderServicesNameTheirDirectorBare(t *testing.T) {
	t.Parallel()

	mgmt, err := RenderServicesMgmt(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	ocf, err := RenderServicesOCF(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range append(mgmt.Services, ocf.Services...) {
		doc := parsed(t, s.Body)
		env := at(t, doc, "genesis", "env")

		if got := at(t, doc, "genesis", "bosh_env"); got != env {
			t.Errorf("%s bosh_env %v, want %v", s.Service, got, env)
		}
	}
}

// A bloc that keeps its blobs locally has no bucket for SHIELD's s3
// plugin, so SHIELD runs its own webdav store to back up into.
func TestRenderServicesMgmtRunsAWebdavStoreOnALocalBloc(t *testing.T) {
	t.Parallel()

	r, err := RenderServicesMgmt(localServicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]string{
		"shield":     "[ocfp webdav-store]",
		"prometheus": "[ocfp self-signed-cert]",
		"doomsday":   "[ocfp]",
		"concourse":  "[ocfp internal-db self-signed-cert prometheus]",
		"jumpbox":    "[ocfp]",
	} {
		doc := parsed(t, service(t, r, name).Body)
		if got := fmt.Sprint(at(t, doc, "kit", "features")); got != want {
			t.Errorf("%s features %s, want %s", name, got, want)
		}
	}

	ocf, err := RenderServicesOCF(localServicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	if got := fmt.Sprint(at(t, parsed(t, service(t, ocf, "blacksmith").Body), "kit", "features")); strings.Contains(got, "webdav") {
		t.Errorf("blacksmith features %s", got)
	}
}

// The bloc's agent-excluded deployments reach only SHIELD's env file, as
// the kit param its runtime-config addon reads, and a bloc that names none
// leaves the param out so the kit keeps its default exclude.
func TestRenderServicesMgmtHandsSHIELDTheAgentExcludedDeployments(t *testing.T) {
	t.Parallel()

	in := servicesInputs()
	in.AgentExcludedDeployments = []string{"lab-mgmt-hosted", "lab-mgmt-other"}

	r, err := RenderServicesMgmt(in)
	if err != nil {
		t.Fatal(err)
	}

	if got := fmt.Sprint(at(t, parsed(t, service(t, r, "shield").Body), "params", "agent_excluded_deployments")); got != "[lab-mgmt-hosted lab-mgmt-other]" {
		t.Errorf("shield agent_excluded_deployments %s", got)
	}

	for _, s := range r.Services {
		if s.Service != "shield" && strings.Contains(string(s.Body), "agent_excluded_deployments") {
			t.Errorf("%s's env file names agent_excluded_deployments", s.Service)
		}
	}

	r, err = RenderServicesMgmt(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(service(t, r, "shield").Body), "agent_excluded_deployments") {
		t.Error("a bloc with no agent-excluded deployments names the param")
	}
}

// The scheduler's released kit is named scheduler, as its kit.yml and
// release assets name it; ocf-scheduler is only the old repository name.
func TestRenderServicesNamesTheSchedulerKitScheduler(t *testing.T) {
	t.Parallel()

	ocf, err := RenderServicesOCF(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	s := service(t, ocf, "scheduler")
	doc := parsed(t, s.Body)

	if at(t, doc, "kit", "name") != "scheduler" || at(t, doc, "kit", "version") != "1.1.1" || s.Kit != "scheduler" {
		t.Errorf("scheduler kit %v %v, want scheduler 1.1.1", at(t, doc, "kit", "name"), at(t, doc, "kit", "version"))
	}
}

// A released kit is named and pinned, and a kit checkout linked into its
// repository is named dev at version latest.
func TestRenderServicesNamesAndPinsEachKit(t *testing.T) {
	t.Parallel()

	in := servicesInputs()
	in.DevKits = map[string]bool{"doomsday": true, "scheduler": true}

	mgmt, err := RenderServicesMgmt(in)
	if err != nil {
		t.Fatal(err)
	}

	ocf, err := RenderServicesOCF(in)
	if err != nil {
		t.Fatal(err)
	}

	all := RenderedServices{Services: append(slices.Clone(mgmt.Services), ocf.Services...)}

	for name, want := range map[string][2]string{
		"shield":     {"shield", "2.3.0"},
		"prometheus": {"prometheus", "3.0.1"},
		"doomsday":   {"dev", "latest"},
		"concourse":  {"concourse", "6.0.0"},
		"jumpbox":    {"jumpbox", "3.1.0"},
		"blacksmith": {"blacksmith", "1.6.5"},
		"autoscaler": {"cf-app-autoscaler", "5.1.1"},
		"scheduler":  {"dev", "latest"},
	} {
		s := service(t, all, name)
		doc := parsed(t, s.Body)

		if at(t, doc, "kit", "name") != want[0] || at(t, doc, "kit", "version") != want[1] || s.Kit != want[0] {
			t.Errorf("%s kit %v %v, want %v", name, at(t, doc, "kit", "name"), at(t, doc, "kit", "version"), want)
		}

		// The job fetches the release the env file pins, and a linked
		// checkout pins none.
		pinned := want[1]
		if want[0] == DevKit {
			pinned = ""
		}

		if s.KitVersion != pinned {
			t.Errorf("%s pins kit release %q, want %q", name, s.KitVersion, pinned)
		}
	}
}

func TestRenderServicesOCFRendersEachServiceInOrder(t *testing.T) {
	t.Parallel()

	r, err := RenderServicesOCF(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	if r.Env != testBloc+"-ocf" || r.DirectorIP != "10.1.20.64" {
		t.Errorf("rendered env %q director %q", r.Env, r.DirectorIP)
	}

	// The broker's registration and the autoscaler's binding reach CF
	// through HAProxy by the system domain.
	if r.HAProxyIP != "10.1.20.97" || r.SystemDomain != "system.x.example.org" {
		t.Errorf("edge %q %q", r.HAProxyIP, r.SystemDomain)
	}

	var names []string
	for _, s := range r.Services {
		names = append(names, s.Service)
	}

	if !slices.Equal(names, []string{"blacksmith", "autoscaler", "scheduler"}) {
		t.Fatalf("services %q", names)
	}

	for _, c := range []struct{ name, static, features string }{
		{"blacksmith", "10.1.24.67", "[ocfp valkey postgresql cf-haproxy-ca]"},
		{"autoscaler", "", "[ocfp internal-db]"},
		{"scheduler", "", "[ocfp internal-postgres]"},
	} {
		s := service(t, r, c.name)
		if s.Env != testBloc+"-ocf" || s.Repo != c.name || s.Deployment != testBloc+"-ocf-"+c.name {
			t.Errorf("%s: env %q repo %q deployment %q", c.name, s.Env, s.Repo, s.Deployment)
		}

		if s.StaticIP != c.static || s.DirectorIP != "10.1.20.64" || s.MgmtDirectorIP != "10.1.16.4" {
			t.Errorf("%s: static %q director %q mgmt %q", c.name, s.StaticIP, s.DirectorIP, s.MgmtDirectorIP)
		}

		doc := parsed(t, s.Body)

		for _, k := range []struct {
			keys []string
			want any
		}{
			{[]string{"genesis", "env"}, testBloc + "-ocf"},
			{[]string{"genesis", "bosh_env"}, testBloc + "-ocf"},
			{[]string{"ocfp", "bloc"}, testBloc},
			{[]string{"params", "ocfp_vault_config_slug"}, testBloc + "/ocf"},
			{[]string{"params", "stemcell_os"}, "ubuntu-noble"},
			{[]string{"bosh-configs", "cpi", "pve_network_bridge"}, "ocfp-ocf"},
		} {
			if got := at(t, doc, k.keys...); got != k.want {
				t.Errorf("%s: %s = %#v, want %#v", c.name, strings.Join(k.keys, "."), got, k.want)
			}
		}

		if got := fmt.Sprint(at(t, doc, "kit", "features")); got != c.features {
			t.Errorf("%s features %s, want %s", c.name, got, c.features)
		}

		if bytes.Contains(s.Body, []byte("example.org")) || bytes.Contains(s.Body, []byte("10.1.")) {
			t.Errorf("%s: the env file carries a literal from vault:\n%s", c.name, s.Body)
		}
	}

	// Blacksmith's stemcell version flows into its forge plans, where YAML
	// would read 1.460 as 1.46, so the kit's own latest stands.
	if v := at(t, parsed(t, service(t, r, "blacksmith").Body), "params", "stemcell_version"); v != nil {
		t.Errorf("blacksmith pins stemcell_version %#v", v)
	}

	for _, name := range []string{"autoscaler", "scheduler"} {
		doc := parsed(t, service(t, r, name).Body)
		if at(t, doc, "params", "cf_deployment_env") != testBloc+"-ocf" || at(t, doc, "params", "cf_deployment_type") != "cf" {
			t.Errorf("%s does not name the CF deployment:\n%s", name, service(t, r, name).Body)
		}

		if at(t, doc, "params", "stemcell_version") != "1.647" {
			t.Errorf("%s stemcell_version %#v", name, at(t, doc, "params", "stemcell_version"))
		}
	}

	if got := at(t, parsed(t, service(t, r, "autoscaler").Body), "features", "use_dns_addresses"); got != false {
		t.Errorf("autoscaler use_dns_addresses %#v", got)
	}
}

// The scheduler verifies the certificate of CF's API and stops at startup
// when it cannot, and CF's HAProxy presents one that the cf kit's own CA
// signed. The file names the CA's place in vault and holds no certificate.
func TestSchedulerTrustsTheCAOfCFsHAProxy(t *testing.T) {
	t.Parallel()

	r, err := RenderServicesOCF(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	want := `(( vault "secret/` + strings.ReplaceAll(testBloc, "-", "/") + `/ocf/cf/haproxy_ca:certificate" ))`

	for _, s := range r.Services {
		got := at(t, parsed(t, s.Body), "params", "ca_certs")

		if s.Service == "scheduler" && got != want {
			t.Errorf("scheduler ca_certs %#v, want %q", got, want)
		}

		if s.Service != "scheduler" && got != nil {
			t.Errorf("%s sets ca_certs %#v, which its kit does not read", s.Service, got)
		}
	}
}

func TestRenderServicesRefuseWhatVaultLacks(t *testing.T) {
	t.Parallel()

	mgmt := "secret/config/" + testBloc + "/mgmt"
	ocf := "secret/config/" + testBloc + "/ocf"

	for _, drop := range []struct {
		path, key string
		ocfTier   bool
	}{
		{mgmt + "/net/subnets/ocfp-0/reserved-ips", "shield_ip", false},
		{mgmt + "/net/subnets/ocfp-0/reserved-ips", "prometheus_ip", false},
		{mgmt + "/net/subnets/ocfp-1/reserved-ips", "doomsday_ip", false},
		{mgmt + "/net/subnets/ocfp-0/reserved-ips", "concourse_ip", false},
		{mgmt + "/net/subnets/ocfp-1/reserved-ips", "jumpbox_ip", false},
		{mgmt + "/fqdns", "shield", false},
		{mgmt + "/fqdns", "grafana", false},
		{mgmt + "/fqdns", "alertmanager", false},
		{mgmt + "/fqdns", "concourse", false},
		{mgmt + "/cpi/pve", "network_bridge", false},
		{ocf + "/cf/blobstores/main", "mode", false},
		{mgmt + "/net/subnets/infra/reserved-ips", "bosh_ip", false},
		{ocf + "/net/subnets/ocfp-1/reserved-ips", "blacksmith_ip", true},
		{ocf + "/fqdns", "blacksmith", true},
		{ocf + "/cpi/pve", "disk_storage", true},
		{ocf + "/net/subnets/ocfp-0/reserved-ips", "bosh_ip", true},
		{ocf + "/net/subnets/ocfp-0/reserved-ips", "haproxy_ip", true},
		{ocf + "/fqdns", "system", true},
	} {
		in := servicesInputs()
		v := servicesVault()
		delete(v.paths[drop.path], drop.key)
		in.Vault = v

		var err error
		if drop.ocfTier {
			_, err = RenderServicesOCF(in)
		} else {
			_, err = RenderServicesMgmt(in)
		}

		t.Run(drop.key, func(t *testing.T) {
			t.Parallel()
			wantCode(t, err, CodeServicesConfigMissing)
		})
	}
}

func TestRenderServicesRefuseABadBlocAndOverrides(t *testing.T) {
	t.Parallel()

	in := servicesInputs()
	in.Bloc = "Not A Bloc"

	_, err := RenderServicesMgmt(in)
	wantCode(t, err, CodeServicesConfigMissing)

	in = servicesInputs()
	in.Overrides = map[string]any{"shield_ip": "10.0.0.1"}

	_, err = RenderServicesOCF(in)
	wantCode(t, err, CodeServicesConfigMissing)
}

func TestRenderServicesPassOnAFailedRead(t *testing.T) {
	t.Parallel()

	in := servicesInputs()
	v := servicesVault()
	v.fail = map[string]bool{"secret/config/" + testBloc + "/mgmt/fqdns": true}
	in.Vault = v

	_, err := RenderServicesMgmt(in)
	if err == nil || strings.Contains(err.Error(), CodeServicesConfigMissing) {
		t.Fatalf("err = %v, want the failed read", err)
	}
}

// TestServicesFilesNameNoClosedProduct keeps the closed product's name out
// of the services renderers' files.
func TestServicesFilesNameNoClosedProduct(t *testing.T) {
	t.Parallel()

	closed := "cos" + "mos"

	for _, name := range []string{"services.go", "services_mgmt.go", "services_ocf.go", "codes_services.go", "codes_ingress.go", "services_test.go"} {
		data, err := os.ReadFile(name) //nolint:gosec // the package's own files
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(strings.ToLower(string(data)), closed) {
			t.Errorf("%s names the closed product", name)
		}
	}
}

func TestServiceReposNameEveryServiceInOrder(t *testing.T) {
	want := []string{"shield", "prometheus", "doomsday", "concourse", "jumpbox", "blacksmith", "autoscaler", "scheduler"}

	if got := ServiceRepos(); !slices.Equal(got, want) {
		t.Errorf("ServiceRepos() = %v, want %v", got, want)
	}
}

// Each service names the forge service networks its kit features turn on,
// which its step needs a reserved range for, and only Blacksmith has any.
func TestRenderServicesNameTheirForgeNetworks(t *testing.T) {
	t.Parallel()

	mgmt, err := RenderServicesMgmt(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	ocf, err := RenderServicesOCF(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range append(mgmt.Services, ocf.Services...) {
		var want []string
		if s.Service == "blacksmith" {
			want = []string{"valkey-service", "postgresql-service"}
		}

		if !slices.Equal(s.ForgeNetworks, want) {
			t.Errorf("%s forge networks %q, want %q", s.Service, s.ForgeNetworks, want)
		}
	}
}
