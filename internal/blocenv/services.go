package blocenv

import (
	"path"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// ServicesInputs are what the services renderers read: the bloc, its vault,
// and the mgmt env's stemcell pins, as for every other env file, and which
// of the service repositories hold a kit checkout rather than a released
// kit. Inputs.Kit and Inputs.Repo are not read, since each service names
// its own.
type ServicesInputs struct {
	Inputs

	// DevKits holds the service repositories, by name, whose kit is a
	// checkout linked into the repository, which the env file names dev.
	DevKits map[string]bool

	// JumpboxUsers are the logins the jumpbox's env file gives, as
	// DecodeJumpboxUsers returns them. None renders the jumpbox with no
	// logins.
	JumpboxUsers []JumpboxUser

	// AgentExcludedDeployments are the deployments, by full name, that the
	// SHIELD agent runtime config keeps the agent off, from the bloc
	// config's shield section. SHIELD's env file hands them to the kit,
	// which excludes SHIELD's own deployment too. None leaves the kit's
	// default exclude.
	AgentExcludedDeployments []string
}

// RenderedService is one service's env file and what its step needs to
// deploy and check it.
type RenderedService struct {
	Rendered

	// Service is the service's name, which is also its step's name and
	// its repository's.
	Service string

	// Kit is the kit name the env file names: dev, or the released kit's.
	Kit string

	// StaticIP is the address the topology reserves for the service's
	// instance in its scope, which the step checks the director's VM
	// against. It is empty for a service whose instances take dynamic
	// addresses.
	StaticIP string

	// Code is the code the service's step fails with.
	Code string

	// ForgeNetworks are the forge service networks the kit's features turn
	// on, in feature order, which the step makes sure the ocf tier's
	// ocfp-1 reserved-ips record holds a range for before it deploys.
	ForgeNetworks []string
}

// RenderedServices is a tier's services, in the order they deploy, and the
// director that deploys them.
type RenderedServices struct {
	// Env is the env every service of the tier is rendered for.
	Env string

	// DirectorIP is the address of the director that deploys the tier,
	// and MgmtDirectorIP the mgmt director's.
	DirectorIP, MgmtDirectorIP string

	// HAProxyIP and SystemDomain are how the ocf tier's addons reach CF
	// without DNS. Both are empty for the mgmt tier.
	HAProxyIP, SystemDomain string

	Services []RenderedService
}

// serviceSpec is what one service's env file is rendered from.
type serviceSpec struct {
	// name is the service's name and its repository's, kit the released
	// kit's name, and version the release the env file pins.
	name, kit, version string

	// code is the code its step fails with.
	code string

	// subnet and staticKey name the reserved-IP key that the kit reads its
	// static from, in the tier's scope. Both are empty for a service with
	// dynamic addresses.
	subnet, staticKey string

	// fqdns are the keys of the scope's fqdns that the kit reads.
	fqdns []string

	// features are the kit's features on a Proxmox VE bloc, each one the
	// pinned release accepts without an ops file of the env's own.
	features []string

	// localFeatures are the features it adds on a bloc whose CF keeps its
	// blobs locally, which has no artifacts store.
	localFeatures []string

	// envScale sets params.ocfp_env_scale, for a kit that sizes its VMs
	// by it.
	envScale bool

	// addressLinks sets use_dns_addresses to false, for a kit whose links
	// would otherwise name the bloc's dotted networks, which BOSH DNS does
	// not resolve.
	addressLinks bool

	// latestStemcell leaves the stemcell version to the kit.
	latestStemcell bool

	// cfParams names the CF deployment the kit integrates with.
	cfParams bool

	// cfCACerts sets the kit's params.ca_certs to the CA of CF's HAProxy,
	// for a service that verifies the certificate of CF's API.
	cfCACerts bool

	// users sets the kit's params.users to the inputs' jumpbox users.
	users bool

	// agentExclude sets the kit's params.agent_excluded_deployments to the
	// inputs' agent-excluded deployments, when there are any.
	agentExclude bool
}

// servicesOverridesKey is where a tier's overrides would sit in the bloc
// config. The env files read none, so any key there is refused.
const servicesOverridesKey = "deployments.services."

// kitName returns the kit name and version the env file names for the
// spec.
func (s serviceSpec) kitName(dev map[string]bool) (string, string) {
	if dev[s.name] {
		return DevKit, "latest"
	}

	return s.kit, s.version
}

// renderServices renders the env file of each spec, in order, for the
// bloc's env of envType, which the director at directorIP deploys.
func renderServices(in ServicesInputs, envType, envSuffix string, directorIP func(renderer) (string, error), specs []serviceSpec) (RenderedServices, error) {
	r := renderer{in: in.Inputs, code: CodeServicesConfigMissing, overridesKey: servicesOverridesKey + envType}
	r.in.Kit, _ = specs[0].kitName(in.DevKits)

	err := r.checkBloc()
	if err != nil {
		return RenderedServices{}, err
	}

	err = r.checkOverrideKeys(map[string]string{})
	if err != nil {
		return RenderedServices{}, err
	}

	mgmtIP, err := r.mgmtDirectorIP()
	if err != nil {
		return RenderedServices{}, err
	}

	dirIP, err := directorIP(r)
	if err != nil {
		return RenderedServices{}, err
	}

	scope := r.scope(envType)
	cpiPath := path.Join(scope, "cpi", "pve")

	cpi, err := r.read(cpiPath)
	if err != nil {
		return RenderedServices{}, err
	}

	bridge, err := r.requiredString(cpi, cpiPath, "network_bridge")
	if err != nil {
		return RenderedServices{}, err
	}

	disk, err := r.requiredString(cpi, cpiPath, "disk_storage")
	if err != nil {
		return RenderedServices{}, err
	}

	fqdnsPath := path.Join(scope, "fqdns")

	fqdns, err := r.read(fqdnsPath)
	if err != nil {
		return RenderedServices{}, err
	}

	stem, err := r.stemcell()
	if err != nil {
		return RenderedServices{}, err
	}

	specs, err = r.blobstoreFeatures(specs)
	if err != nil {
		return RenderedServices{}, err
	}

	env := in.Bloc + envSuffix
	out := RenderedServices{Env: env, DirectorIP: dirIP, MgmtDirectorIP: mgmtIP}

	for _, s := range specs {
		static := ""

		if s.staticKey != "" {
			static, err = r.vaultString(path.Join(scope, "net", "subnets", s.subnet, "reserved-ips"), s.staticKey)
			if err != nil {
				return RenderedServices{}, err
			}
		}

		for _, k := range s.fqdns {
			_, err = r.requiredString(fqdns, fqdnsPath, k)
			if err != nil {
				return RenderedServices{}, err
			}
		}

		kit, version := s.kitName(in.DevKits)

		body, err := marshal(serviceDoc(s, in, env, envType, kit, version, bridge, disk, stem))
		if err != nil {
			return RenderedServices{}, err
		}

		rendered := stem
		rendered.Env, rendered.Repo, rendered.Deployment = env, s.name, env+"-"+s.name
		rendered.SecretsBase = secretsBase(env, s.kit)
		rendered.Body, rendered.DirectorIP, rendered.MgmtDirectorIP = body, dirIP, mgmtIP

		// A kit checkout linked into the repository pins no release.
		rendered.KitVersion = version
		if kit == DevKit {
			rendered.KitVersion = ""
		}

		out.Services = append(out.Services, RenderedService{
			Rendered: rendered, Service: s.name, Kit: kit, StaticIP: static, Code: s.code,
			ForgeNetworks: forgeNetworks(s.features),
		})
	}

	return out, nil
}

// forgeNetworks returns the forge service networks that features turn on,
// in feature order, or nil when they turn on none.
func forgeNetworks(features []string) []string {
	var out []string

	for _, f := range features {
		if network, ok := vault.ForgeServiceNetwork(f); ok {
			out = append(out, network)
		}
	}

	return out
}

// blobstoreFeatures returns the specs with each one's localFeatures added
// when the bloc's CF keeps its blobs locally. It reads the mode only when
// a spec has such features, so a tier with none renders without it, and
// it refuses a mode that is missing or unknown rather than guess.
func (r renderer) blobstoreFeatures(specs []serviceSpec) ([]serviceSpec, error) {
	if !slices.ContainsFunc(specs, func(s serviceSpec) bool { return len(s.localFeatures) > 0 }) {
		return specs, nil
	}

	mode, err := r.cfBlobstoreMode(path.Join(r.scope(vault.OCFEnvType), "cf", "blobstores", "main"))
	if err != nil {
		return nil, err
	}

	if mode != CFBlobstoreLocal {
		return specs, nil
	}

	out := slices.Clone(specs)
	for i := range out {
		out[i].features = slices.Concat(out[i].features, out[i].localFeatures)
	}

	return out, nil
}

// serviceDoc is a service's env file. The kit reads its static and fqdns
// from the scope of the bloc's vault that the slug names, so the file holds
// none of them. The jumpbox's file holds its logins, which no vault holds.
func serviceDoc(s serviceSpec, in ServicesInputs, env, envType, kit, version, bridge, disk string, stem Rendered) yaml.MapSlice {
	bloc := in.Bloc
	params := yaml.MapSlice{
		item("ocfp_vault_config_slug", bloc+"/"+envType),
	}

	if s.envScale {
		params = append(params, item("ocfp_env_scale", "dev"))
	}

	params = append(params, item("stemcell_os", stem.StemcellOS))

	if !s.latestStemcell {
		params = append(params, item("stemcell_version", stem.StemcellVersion))
	}

	if s.cfParams {
		params = append(params, item("cf_deployment_env", bloc+OCFSuffix), item("cf_deployment_type", cfRepo))
	}

	if s.cfCACerts {
		params = append(params, item("ca_certs", `(( vault "`+secretsBase(bloc+OCFSuffix, cfRepo)+`/haproxy_ca:certificate" ))`))
	}

	if s.users {
		params = append(params, item("users", jumpboxUsersParam(in.JumpboxUsers)))
	}

	if s.agentExclude && len(in.AgentExcludedDeployments) > 0 {
		params = append(params, item("agent_excluded_deployments", slices.Clone(in.AgentExcludedDeployments)))
	}

	// The director is named bare, because the prometheus kit builds the
	// director's exodus path in spruce from bosh_env plus "/bosh". The
	// exodus mount Genesis falls back to is the one these envs use.
	doc := yaml.MapSlice{
		item("genesis", yaml.MapSlice{
			item("env", env),
			item("min_version", minGenesis),
			item("bosh_env", env),
		}),
		item("kit", yaml.MapSlice{
			item("name", kit),
			item("version", version),
			item("iaas", "pve"),
			item("scale", "dev"),
			item("features", s.features),
		}),
		item("ocfp", yaml.MapSlice{item("bloc", bloc)}),
		item("params", params),
		item("bosh-configs", yaml.MapSlice{
			item("cpi", yaml.MapSlice{
				item("pve_network_bridge", bridge),
				item("pve_disk_storage", disk),
			}),
		}),
	}

	if s.addressLinks {
		doc = append(doc, item("features", yaml.MapSlice{item("use_dns_addresses", false)}))
	}

	return doc
}

// ServiceRepos names the repository of every service of both tiers, in
// the order they deploy, which is also the name of each service.
func ServiceRepos() []string {
	names := make([]string, 0, len(mgmtServices)+len(ocfServices))

	for _, specs := range [][]serviceSpec{mgmtServices, ocfServices} {
		for _, s := range specs {
			names = append(names, s.name)
		}
	}

	return names
}
