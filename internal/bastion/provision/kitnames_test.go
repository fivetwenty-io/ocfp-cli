package provision

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/deployments"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// builtInKits is the kit each built-in deployment runs, as the kit's own
// kit.yml and its genesis-community repository name it.
func builtInKits(secretsBackend string) map[string]string {
	return map[string]string{
		"bosh":         "bosh",
		secretsBackend: secretsBackend,
		"concourse":    "concourse",
		"cf":           "cf",
		"blacksmith":   "blacksmith",
		"shield":       "shield",
		"prometheus":   "prometheus",
		"doomsday":     "doomsday",
		"scheduler":    "scheduler",
		"autoscaler":   "cf-app-autoscaler",
		"jumpbox":      "jumpbox",
	}
}

// TestBuiltInDeploymentsAgreeOnTheirKit checks that every built-in
// deployment gets the same kit repository from the provisioning table, from
// the resolver, and in the script that clones the kits.
func TestBuiltInDeploymentsAgreeOnTheirKit(t *testing.T) {
	t.Parallel()

	for _, backend := range []string{"openbao", "vault"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{Name: "test-bloc", SecretsBackend: backend}
			resolver := deployments.NewResolver(cfg)
			script := NewOCFPManager("pve", cfg, nil).GenerateOCFPConfigureScript(context.Background())
			kits := builtInKits(backend)

			table := make(map[string]GenesisDeployment, len(kits))
			for _, d := range NewConfig("pve", cfg, nil).GetGenesisDeployments() {
				table[d.Name] = d
			}

			names := defaultDeploymentNamesFor(cfg.SecretsBackendName())
			if len(names) != len(kits) || len(table) != len(kits) {
				t.Fatalf("the script has %d deployments and the table %d, want %d in both", len(names), len(table), len(kits))
			}

			for _, name := range names {
				kit := kits[name]
				url := "https://github.com/genesis-community/" + kit + "-genesis-kit.git"

				if d := table[name]; d.Kit != kit || d.Repo != kit+"-genesis-kit" {
					t.Errorf("%s: the table has kit %q in repository %q, want kit %q", name, d.Kit, d.Repo, kit)
				}

				if got := resolver.KitRepo(name); got != url {
					t.Errorf("%s: the resolver gives %q, want %q", name, got, url)
				}

				if want := fmt.Sprintf("[%s]=%q", name, url); !strings.Contains(script, want) {
					t.Errorf("%s: the script does not clone %s", name, url)
				}
			}
		})
	}
}

// TestAConfiguredKitRepositoryWins checks that the bloc's own kit_repo
// replaces a built-in name that differs from the deployment's.
func TestAConfiguredKitRepositoryWins(t *testing.T) {
	t.Parallel()

	const own = "https://example.invalid/our-autoscaler.git"

	cfg := &config.Config{Name: "test-bloc"}
	cfg.Deployments = config.NewDeploymentSettings("", map[string]*config.DeploymentEntry{
		"autoscaler": {Raw: map[string]interface{}{"kit_repo": own}},
	})

	if got := deployments.NewResolver(cfg).KitRepo("autoscaler"); got != own {
		t.Errorf("the resolver gives %q, want the configured %q", got, own)
	}
}
