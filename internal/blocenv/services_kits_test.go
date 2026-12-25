package blocenv

import (
	"fmt"
	"slices"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// pinnedKit is what one released kit takes from an env file, read from its
// kit.yml and hooks at the release tag the generator pins. The features
// are the ones the kit's features and blueprint hooks accept without an
// ops file of the env's own. The params are the ones the generator can
// emit that the kit's manifests or hooks read.
type pinnedKit struct {
	version  string
	features []string
	params   []string
}

// pinnedKits holds each service kit at the release the generator pins. A
// pin bump fails the test below until the allowlist is taken again from
// the new release.
//
//nolint:gochecknoglobals // the test's fixed table
var pinnedKits = map[string]pinnedKit{
	// hooks/blueprint.pm bails on any other feature without an ops file.
	// webdav-store runs a store on the SHIELD VM, but registers no
	// SHIELD store, since stores are runtime objects of the SHIELD core.
	"shield": {
		version: "2.3.0",
		features: []string{
			"ocfp", "oauth", "oauth-provider", "proxy", "postgres-addon", "secure", "okta",
			"webdav-store", "resolute",
		},
		// hooks/addon-runtime-config~rc.pm reads agent_excluded_deployments.
		params: []string{
			"ocfp_env_scale", "stemcell_os", "stemcell_version",
			"webdav_port", "webdav_ssl_port", "webdav_username", "agent_excluded_deployments",
		},
	},
	"prometheus": {
		version: "3.0.1",
		features: []string{
			"ocfp", "self-signed-cert", "monitor-cf", "monitor-cf-bbs", "monitor-credhub", "legacy-firehose",
		},
		params: []string{"ocfp_env_scale", "ocfp_vault_config_slug", "stemcell_os", "stemcell_version"},
	},
	// validate_ocfp_features in hooks/blueprint.pm. The kit sizes its VMs
	// by kit.scale, and reads no ocfp_env_scale.
	"doomsday": {
		version:  "1.1.0",
		features: []string{"ocfp", "tls", "lb", "userpass", "sharded-vault-paths", "resolute"},
		params:   []string{"stemcell_os", "stemcell_version"},
	},
	// hooks/features.pm turns internal-db into +internal-db under ocfp.
	"concourse": {
		version: "6.0.0",
		features: []string{
			"ocfp", "internal-db", "azure", "shield", "workers", "full", "small-footprint", "no-tls",
			"provided-cert", "self-signed-cert", "github-oauth", "github-enterprise-oauth", "cf-oauth",
			"vault", "vault-approle", "shout", "prometheus", "no-haproxy", "dynamic-web-ip",
			"external-db", "external-db-ca", "okta", "resolute", "aws", "stackit",
		},
		params: []string{"ocfp_env_scale", "stemcell_os", "stemcell_version"},
	},
	// hooks/features.pm, which drops proxy and azure before the blueprint
	// sees them. The kit sizes its VMs by kit.scale, reads no
	// ocfp_env_scale, and defaults its stemcell to ubuntu-jammy, so the
	// env file's stemcell_os keeps it on noble.
	"jumpbox": {
		version:  "3.1.0",
		features: []string{"ocfp", "openvpn", "wireguard", "bastion", "dev-tools", "resolute"},
		params:   []string{"ocfp_vault_config_slug", "stemcell_os", "stemcell_version", "users", "one_time_setup"},
	},
	// validate_blacksmith_features in hooks/blueprint.pm.
	"blacksmith": {
		version: "1.6.5",
		features: []string{
			"external-bosh", "ocfp", "aws", "azure", "google", "openstack", "vsphere", "stackit",
			"rabbitmq", "redis", "valkey", "postgresql", "mariadb", "kubernetes", "broker-tls",
			"shield-backups", "shield-agent", "redis-tls", "redis-dual-mode", "valkey-tls",
			"valkey-dual-mode", "rabbitmq-tls", "rabbitmq-dual-mode", "rabbitmq-dashboard-registration",
			"rabbitmq-autoscale", "cf-route-registrar", "cf-integration", "cf-haproxy-ca",
			"skip-credhub-cleanup", "resolute",
		},
		params: []string{"ocfp_env_scale", "stemcell_os", "stemcell_version", "cf_deployment_type"},
	},
	// validate_ocfp_features in hooks/blueprint.pm.
	"cf-app-autoscaler": {
		version:  "5.1.1",
		features: []string{"ocfp", "internal-db"},
		params:   []string{"stemcell_os", "stemcell_version", "cf_deployment_env", "cf_deployment_type"},
	},
	// hooks/features.pm makes internal-postgres virtual. The pinned release
	// ignores ca_certs, which kit 2.1.0 and later read.
	"scheduler": {
		version:  "1.1.1",
		features: []string{"ocfp", "cf-route-registrar", "internal-postgres", "external-postgres", "external-postgres-vault"},
		params:   []string{"stemcell_os", "stemcell_version", "cf_deployment_env", "cf_deployment_type", "ca_certs"},
	},
}

// genesisParams are the params Genesis itself reads for an OCFP env,
// whatever its kit.
//
//nolint:gochecknoglobals // the test's fixed table
var genesisParams = []string{"ocfp_vault_config_slug", "stemcell_os", "stemcell_version"}

func TestRenderedServicesUseOnlyWhatTheirPinnedKitsTake(t *testing.T) {
	t.Parallel()

	var services []RenderedService

	excluded := servicesInputs()
	excluded.AgentExcludedDeployments = []string{"lab-mgmt-hosted"}

	inputs := []ServicesInputs{servicesInputs(), localServicesInputs(), excluded}

	for _, in := range inputs {
		mgmt, err := RenderServicesMgmt(in)
		if err != nil {
			t.Fatal(err)
		}

		ocf, err := RenderServicesOCF(in)
		if err != nil {
			t.Fatal(err)
		}

		services = append(services, slices.Concat(mgmt.Services, ocf.Services)...)
	}

	if want := len(inputs) * (len(mgmtServices) + len(ocfServices)); len(services) != want {
		t.Fatalf("rendered %d services, want %d", len(services), want)
	}

	for _, s := range services {
		var doc struct {
			Kit struct {
				Name     string   `yaml:"name"`
				Version  string   `yaml:"version"`
				Features []string `yaml:"features"`
			} `yaml:"kit"`
			Params yaml.MapSlice `yaml:"params"`
		}

		err := yaml.Unmarshal(s.Body, &doc)
		if err != nil {
			t.Fatalf("%s: %v", s.Service, err)
		}

		kit, ok := pinnedKits[doc.Kit.Name]
		if !ok {
			t.Errorf("%s: the kit %s has no allowlist", s.Service, doc.Kit.Name)

			continue
		}

		if doc.Kit.Version != kit.version {
			t.Errorf("%s: pins %s %s, but the allowlist was taken from %s", s.Service, doc.Kit.Name, doc.Kit.Version, kit.version)
		}

		for _, f := range doc.Kit.Features {
			if !slices.Contains(kit.features, f) {
				t.Errorf("%s: %s %s takes no feature %s", s.Service, doc.Kit.Name, kit.version, f)
			}
		}

		for _, p := range doc.Params {
			name := fmt.Sprint(p.Key)
			if !slices.Contains(kit.params, name) && !slices.Contains(genesisParams, name) {
				t.Errorf("%s: %s %s reads no param %s", s.Service, doc.Kit.Name, kit.version, name)
			}
		}
	}
}

// TestServicesRunTheKitsInitClones checks that each service names the kit
// whose repository init clones for its deployment.
func TestServicesRunTheKitsInitClones(t *testing.T) {
	t.Parallel()

	for _, s := range slices.Concat(mgmtServices, ocfServices) {
		if want := config.KitName(s.name); s.kit != want {
			t.Errorf("%s runs kit %q, and init clones kit %q", s.name, s.kit, want)
		}
	}
}
