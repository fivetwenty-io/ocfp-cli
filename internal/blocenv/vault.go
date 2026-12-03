package blocenv

import (
	"fmt"
	"path"
	"strings"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// vaultRepos are the secrets backends a bloc can run as its mgmt vault,
// each the name of its deployment repository and its kit.
var vaultRepos = map[string]bool{"openbao": true, "vault": true}

// secretsBase is where Genesis keeps the secrets of env, whose kit is of
// type kit, by default: the secret mount, then the env's name with each
// dash a slash, then the kit's type. The env file sets no secrets path of
// its own, so the default holds.
func secretsBase(env, kit string) string {
	return "secret/" + strings.ReplaceAll(env, "-", "/") + "/" + kit
}

// vaultWatch is how long BOSH watches each restarted vault node. A node
// that comes back sealed counts as running, so the update goes one node at
// a time and waits.
const vaultWatch = "300000-600000"

// RenderVault renders the mgmt vault env file for in.Bloc. It is the
// <bloc>-mgmt env of the in.Repo repository, which the mgmt director
// deploys. A key that the env file needs and that vault lacks, or holds in
// a form it cannot use, is a refusal with CodeVaultConfigMissing. An error
// that is not a refusal is a vault read that failed.
func RenderVault(in Inputs) (Rendered, error) {
	r := renderer{in: in, code: CodeVaultConfigMissing}

	err := r.checkBloc()
	if err != nil {
		return Rendered{}, err
	}

	if !vaultRepos[in.Repo] {
		return Rendered{}, fmt.Errorf("render the mgmt vault env file: the secrets backend %q is neither openbao nor vault", in.Repo)
	}

	mgmtIP, err := r.mgmtDirectorIP()
	if err != nil {
		return Rendered{}, err
	}

	cpiPath := path.Join(r.scope(vault.MgmtEnvType), "cpi", "pve")

	cpi, err := r.read(cpiPath)
	if err != nil {
		return Rendered{}, err
	}

	bridge, err := r.requiredString(cpi, cpiPath, "network_bridge")
	if err != nil {
		return Rendered{}, err
	}

	disk, err := r.requiredString(cpi, cpiPath, "disk_storage")
	if err != nil {
		return Rendered{}, err
	}

	// The vault runs the stemcell the mgmt env pins. Left to "latest",
	// Genesis can pick a stemcell the director holds with no CPI.
	stem, err := r.stemcell()
	if err != nil {
		return Rendered{}, err
	}

	env := in.Bloc + MgmtSuffix

	body, err := marshal(yaml.MapSlice{
		item("genesis", yaml.MapSlice{
			item("env", env),
			item("min_version", minGenesis),
			item("bosh_env", env+"@/secret/exodus/"),
		}),
		item("kit", yaml.MapSlice{
			item("name", in.Kit),
			item("version", "latest"),
			item("iaas", "pve"),
			item("features", []string{"ocfp"}),
		}),
		item("ocfp", yaml.MapSlice{item("bloc", in.Bloc)}),
		item("params", yaml.MapSlice{
			item("ocfp_vault_config_slug", in.Bloc+"/"+vault.MgmtEnvType),
			item("ocfp_env_scale", "dev"),
			item("dns_cache", true),
			item("stemcell_os", stem.StemcellOS),
			item("stemcell_version", stem.StemcellVersion),
		}),
		item("bosh-configs", yaml.MapSlice{
			item("cpi", yaml.MapSlice{
				item("pve_network_bridge", bridge),
				item("pve_disk_storage", disk),
			}),
		}),
		item("update", yaml.MapSlice{
			item("canaries", 1),
			item("max_in_flight", 1),
			item("serial", true),
			item("canary_watch_time", vaultWatch),
			item("update_watch_time", vaultWatch),
		}),
	})
	if err != nil {
		return Rendered{}, err
	}

	return Rendered{
		Env: env, Repo: in.Repo, Deployment: env + "-" + in.Repo, Body: body, MgmtDirectorIP: mgmtIP,
		SecretsBase: secretsBase(env, in.Repo),
		StemcellURL: stem.StemcellURL, StemcellSHA1: stem.StemcellSHA1, StemcellOS: stem.StemcellOS, StemcellVersion: stem.StemcellVersion,
	}, nil
}
