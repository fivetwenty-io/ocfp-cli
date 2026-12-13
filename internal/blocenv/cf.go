package blocenv

import (
	"fmt"
	"path"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// The codes that the Cloud Foundry verbs refuse with. Each one belongs to
// one step of the verbs, so a failed job's code says which step stopped
// it, and none of them ever changes once it ships.
const (
	// CodeCFConfigMissing is a key the CF env file needs that the bloc
	// config or vault lacks, or holds in a form it cannot use.
	CodeCFConfigMissing = "CF_CONFIG_MISSING"

	// CodeCFEnvHandEdited is a CF env file that was not generated, or was
	// changed after it was.
	CodeCFEnvHandEdited = "CF_ENV_HAND_EDITED"

	// CodeCFEnvBusy is a CF env that another run or another genesis
	// process is acting on.
	CodeCFEnvBusy = "CF_ENV_BUSY"

	// CodeCFDirectorDown is an OCF director that does not answer, so CF
	// cannot be deployed or checked through it.
	CodeCFDirectorDown = "CF_OCF_DIRECTOR_DOWN"

	// CodeCFPreflightFailed is a check of the preflight that failed: the
	// director's configs or stemcell, the blobstore and its buckets, or
	// the secrets provider of the cf repository.
	CodeCFPreflightFailed = "CF_PREFLIGHT_FAILED"

	// CodeCFExists is a CF deployment that this verb already built and
	// checked, and that the OCF director still holds.
	CodeCFExists = "CF_EXISTS"

	// CodeCFMissing is a CF update asked of a bloc whose CF this host did
	// not build and check, or that the OCF director no longer lists.
	CodeCFMissing = "CF_MISSING"

	// CodeCFNotDeployed is a smoke test asked of a bloc whose OCF director
	// holds no CF deployment.
	CodeCFNotDeployed = "CF_NOT_DEPLOYED"

	// CodeCFVaultNotMigrated is a CF deploy asked of a bloc whose
	// vault-migrated marker is missing, so the CF secrets would land in the
	// inception vault.
	CodeCFVaultNotMigrated = "CF_VAULT_NOT_MIGRATED"

	// CodeCFSecretsFailed is a genesis add-secrets of the CF env that
	// failed.
	CodeCFSecretsFailed = "CF_SECRETS_FAILED" //nolint:gosec // a refusal code, which holds no credential

	// CodeCFDNSAliasesFailed is a read or an upload of the OCF director's
	// runtime config of bosh-dns aliases that failed.
	CodeCFDNSAliasesFailed = "CF_DNS_ALIASES_FAILED"

	// CodeCFDeployFailed is a genesis deploy of CF that exited nonzero.
	// The deploy's own output in the job's log says why.
	CodeCFDeployFailed = "CF_DEPLOY_FAILED"

	// CodeCFLoginFailed is a login to the CF API that failed.
	CodeCFLoginFailed = "CF_LOGIN_FAILED"

	// CodeCFSmokeFailed is a smoke test that failed, or whose cleanup did.
	CodeCFSmokeFailed = "CF_SMOKE_FAILED"

	// CodeCFGateFailed is a CF deployment that did not pass the final
	// checks.
	CodeCFGateFailed = "CF_GATE_FAILED"
)

// CFOverridesKey is where the CF env's overrides sit in the bloc config.
// A key there that cfOverrideKeys does not hold is refused.
const CFOverridesKey = "deployments.cf.ocf"

// cfNFSKey is the bloc config's choice of NFS volume services, which the
// env turns on with the kit feature it names. They are off unless the
// operator turns them on.
const cfNFSKey = "nfs_volume_services"

// cfOverrideKeys are the keys the CF overrides map may hold, each with the
// kit feature it turns on.
var cfOverrideKeys = map[string]string{
	cfNFSKey: "nfs-volume-services",
}

// CFDeploymentSuffix follows the env's name in the name of the CF
// deployment on the OCF director.
const CFDeploymentSuffix = "-cf"

// CFKitVersion is the cf kit release that the CF env pins. It is the
// first release that builds on Proxmox VE and knows every feature the env
// names, among them pve-blobstore, source-releases, and
// stratos-integration. A kit checkout linked into the repository takes
// its place in dev mode.
const CFKitVersion = "3.2.1"

// cfRepo is the deployment repository that holds the CF env.
const cfRepo = "cf"

// The modes of a bloc's CF blobstore, which `ocfp vault populate` writes
// at the ocf scope's cf/blobstores/main. A bloc in external mode keeps
// CF's blobs in its artifacts store, and one in local mode has no
// artifacts store, so CF keeps them on its own internal blobstore.
const (
	CFBlobstoreLocal    = "local"
	CFBlobstoreExternal = "external"
)

// cfFeatures are the kit features of CF on a Proxmox VE bloc: the bloc's
// vault topology, HAProxy in front at its reserved static with TLS the
// deployment mints itself, the bloc's artifacts store as the blobstore in
// external mode, releases compiled from source on the OCF director, and
// the UAA client that the Stratos console signs in with. In local mode
// the env names no blobstore feature, and the kit falls back to CF's
// internal blobstore. NFS volume services follow, when the operator turns
// them on.
func cfFeatures(blobstoreMode string, nfs bool) []string {
	features := []string{"ocfp", "haproxy", "self-signed", "pve-blobstore", "source-releases", "stratos-integration"}
	if blobstoreMode == CFBlobstoreLocal {
		features = []string{"ocfp", "haproxy", "self-signed", "source-releases", "stratos-integration"}
	}

	if nfs {
		features = append(features, cfOverrideKeys[cfNFSKey])
	}

	return features
}

// cfInstanceGroups are the instance groups the env file runs one of each.
var cfInstanceGroups = []string{
	"haproxy", "diego_cell", "api", "cc_worker", "diego_api", "nats", "router", "uaa",
	"scheduler", "credhub", "doppler", "log_api", "log_cache", "tcp_router",
}

// The CF env's sizing: the RAM of a diego cell in MB, and the per-subnet
// count of addresses its network takes, which leaves room for the
// deployments that follow it on the same subnet.
const (
	cfDiegoCellRAM    = 16384
	cfAllocationSize  = 18
	cfHAProxyIPLookup = `(( vault meta.ocfp.vault.config "/net/subnets/` + OCFSubnet + `/reserved-ips:haproxy_ip" ))`
)

// RenderedCF is the rendered CF env file, what the verbs' later steps need
// to reach the deployment without DNS, which are the HAProxy static and the
// system and apps domains, and the mode of the bloc's CF blobstore, which
// says whether the preflight checks the CF buckets.
type RenderedCF struct {
	Rendered

	HAProxyIP, SystemDomain, AppsDomain string

	BlobstoreMode string

	// Features are the kit features the env file names, which the kit
	// must know.
	Features []string

	// DNSAliases is the OCF director's runtime config of bosh-dns aliases,
	// which the env file's own aliases match.
	DNSAliases RenderedDNSAliases
}

// RenderCF renders the CF env file for in.Bloc, the <bloc>-ocf env of the
// cf repository, which the OCF director deploys. The kit reads the fqdns,
// the blobstore, and the HAProxy static from the ocf scope of the bloc's
// vault itself, so the file names the scope and holds none of them, and
// the render only checks that vault holds what the kit and the later steps
// need. The service routes are the exception, because the kit reads them
// as literals, so the render writes their hosts and backends from vault. A key that is missing, or held in a form it cannot use, is a
// refusal with CodeCFConfigMissing. An error that is not a refusal is a
// vault read that failed.
func RenderCF(in Inputs) (RenderedCF, error) {
	r := renderer{in: in, code: CodeCFConfigMissing, overridesKey: CFOverridesKey}

	err := r.checkBloc()
	if err != nil {
		return RenderedCF{}, err
	}

	err = r.checkOverrideKeys(cfOverrideKeys)
	if err != nil {
		return RenderedCF{}, err
	}

	nfs, err := r.overrideBool(cfNFSKey)
	if err != nil {
		return RenderedCF{}, err
	}

	ocf := r.scope(vault.OCFEnvType)
	reserved := path.Join(ocf, "net", "subnets", OCFSubnet, "reserved-ips")

	ips, err := r.read(reserved)
	if err != nil {
		return RenderedCF{}, err
	}

	directorIP, err := r.requiredString(ips, reserved, "bosh_ip")
	if err != nil {
		return RenderedCF{}, err
	}

	haproxyIP, err := r.requiredString(ips, reserved, "haproxy_ip")
	if err != nil {
		return RenderedCF{}, err
	}

	fqdnsPath := path.Join(ocf, "fqdns")

	fqdns, err := r.read(fqdnsPath)
	if err != nil {
		return RenderedCF{}, err
	}

	domains := map[string]string{}

	for _, k := range []string{"base", "system", "apps"} {
		domains[k], err = r.requiredString(fqdns, fqdnsPath, k)
		if err != nil {
			return RenderedCF{}, err
		}
	}

	routes, err := r.cfServiceRoutes(fqdns, fqdnsPath, domains["system"])
	if err != nil {
		return RenderedCF{}, err
	}

	aliases, err := r.ocfDNSAliases(fqdns, fqdnsPath)
	if err != nil {
		return RenderedCF{}, err
	}

	blobstoreMode, err := r.cfBlobstoreMode(path.Join(ocf, "cf", "blobstores", "main"))
	if err != nil {
		return RenderedCF{}, err
	}

	stem, err := r.stemcell()
	if err != nil {
		return RenderedCF{}, err
	}

	env := in.Bloc + OCFSuffix
	features := cfFeatures(blobstoreMode, nfs)

	kitVersion, pinned := cfKitVersion(in.Kit)

	body, err := marshal(yaml.MapSlice{
		item("genesis", yaml.MapSlice{
			item("env", env),
			item("min_version", minGenesis),
			item("bosh_env", env+"@/secret/exodus/"),
			item("entomb", true),
		}),
		item("kit", yaml.MapSlice{
			item("name", in.Kit),
			item("version", kitVersion),
			item("iaas", "pve"),
			item("scale", "dev"),
			item("features", features),
		}),
		item("bosh-configs", yaml.MapSlice{
			item("cpi", yaml.MapSlice{item("pve_diego_cell_ram", cfDiegoCellRAM)}),
			item("cloud", yaml.MapSlice{
				item("networks", yaml.MapSlice{
					item("ocf", yaml.MapSlice{
						item("allocation", yaml.MapSlice{item("size", cfAllocationSize)}),
					}),
				}),
			}),
		}),
		// The kit's trusted list reads the org's CAs from vault, which a
		// bloc without its own PKI lacks, so the list is replaced. The
		// aliased domains are read from vault here, for the aliases below.
		item("meta", yaml.MapSlice{
			item("ocfp", yaml.MapSlice{
				item("certs", yaml.MapSlice{item("trusted", []string{"(( replace ))"})}),
				item("dns_aliases", cfDNSAliasMeta()),
			}),
		}),
		item("params", cfParams(in.Bloc, stem, routes)),
		// CF's VMs, the Cloud Controller among them, resolve the bloc's
		// domains through the same aliases as the rest of the director.
		item("addons", []yaml.MapSlice{cfDNSAliasesAddon(env)}),
	})
	if err != nil {
		return RenderedCF{}, err
	}

	stem.Env, stem.Repo, stem.Deployment = env, cfRepo, env+CFDeploymentSuffix
	stem.Body, stem.DirectorIP, stem.KitVersion = body, directorIP, pinned

	return RenderedCF{
		Rendered: stem, HAProxyIP: haproxyIP, SystemDomain: domains["system"], AppsDomain: domains["apps"],
		BlobstoreMode: blobstoreMode, Features: features, DNSAliases: aliases,
	}, nil
}

// cfKitVersion is the kit version the env file names, and the release it
// pins. A kit checkout linked into the repository has no release, so the
// env names the latest and pins none.
func cfKitVersion(kit string) (version, pinned string) {
	if kit == DevKit {
		return "latest", ""
	}

	return CFKitVersion, CFKitVersion
}

// cfParams are the env file's params, which name the bloc's ocf scope, the
// stemcell, the HAProxy, and the service routes, and run one instance of
// each instance group.
func cfParams(bloc string, stem Rendered, routes []yaml.MapSlice) yaml.MapSlice {
	params := make(yaml.MapSlice, 0, 8+len(cfInstanceGroups))
	params = append(params,
		item("ocfp_vault_config_slug", bloc+"/"+vault.OCFEnvType),
		item("ocfp_env_scale", "dev"),
		item("stemcell_os", stem.StemcellOS),
		item("stemcell_version", stem.StemcellVersion),
		item("skip_ssl_validation", true),
		item("dns_cache", true),
		item("haproxy_ips", []string{cfHAProxyIPLookup}),
		item("ocfp_haproxy_service_routes", routes),
	)

	for _, g := range cfInstanceGroups {
		params = append(params, item(g+"_instances", 1))
	}

	return params
}

// cfRoute is a service UI that the CF HAProxy routes by host name, so the
// UI shares CF's address and TLS. ui is the UI's name, which is its host's
// key in the ocf scope's fqdns, and service and envType name the service
// spec whose reserved static is the backend. underSystem puts the host
// under CF's system domain, for a UI the ocf scope names no host for.
// port is the backend's port when it is not the kit's 443, and plain
// speaks HTTP to a backend that serves no TLS.
type cfRoute struct {
	ui, service, envType string
	underSystem, plain   bool
	port                 int
}

// grafanaPort is where the prometheus VM serves grafana, in plain HTTP.
const grafanaPort = 3000

// cfRoutes are the service UIs the CF HAProxy routes, in the order the
// kit numbers their backends. Doomsday's kit takes no host name, so the
// ocf scope's fqdns hold none for it.
var cfRoutes = []cfRoute{
	{ui: "shield", service: "shield", envType: vault.MgmtEnvType},
	{ui: "grafana", service: "prometheus", envType: vault.MgmtEnvType, plain: true, port: grafanaPort},
	{ui: "blacksmith", service: "blacksmith", envType: vault.OCFEnvType},
	{ui: "doomsday", service: "doomsday", envType: vault.MgmtEnvType, underSystem: true},
	{ui: "concourse", service: "concourse", envType: vault.MgmtEnvType},
}

// cfServiceRoutes renders params.ocfp_haproxy_service_routes from vault:
// each UI's host from the ocf scope's fqdns at fqdnsPath, or under the
// system domain, and its backend from the reserved static of its service
// in that service's tier. The kit validates each value as a literal host
// name or address, so the render writes values, never vault operators.
func (r renderer) cfServiceRoutes(fqdns map[string]any, fqdnsPath, system string) ([]yaml.MapSlice, error) {
	routes := make([]yaml.MapSlice, 0, len(cfRoutes))

	for _, rt := range cfRoutes {
		host := rt.ui + "." + system

		if !rt.underSystem {
			var err error

			host, err = r.requiredString(fqdns, fqdnsPath, rt.ui)
			if err != nil {
				return nil, err
			}
		}

		spec, err := tierService(rt.envType, rt.service)
		if err != nil {
			return nil, err
		}

		backend, err := r.vaultString(path.Join(r.scope(rt.envType), "net", "subnets", spec.subnet, "reserved-ips"), spec.staticKey)
		if err != nil {
			return nil, err
		}

		route := yaml.MapSlice{item("hostname", host), item("backend", backend)}
		if rt.port != 0 {
			route = append(route, item("port", rt.port))
		}

		ssl := "noverify"
		if rt.plain {
			ssl = "none"
		}

		routes = append(routes, append(route, item("ssl", ssl)))
	}

	return routes, nil
}

// tierService returns the spec of the service named name in the envType
// tier, which holds the subnet and key of its reserved static.
func tierService(envType, name string) (serviceSpec, error) {
	specs := mgmtServices
	if envType == vault.OCFEnvType {
		specs = ocfServices
	}

	for _, s := range specs {
		if s.name == name && s.staticKey != "" {
			return s, nil
		}
	}

	return serviceSpec{}, fmt.Errorf("render the env file: the %s tier has no service %s with a static", envType, name)
}

// cfBlobstoreMode reads the mode of the bloc's CF blobstore at p, and
// refuses one that is missing or that is neither local nor external, so
// the render never guesses where CF keeps its blobs.
func (r renderer) cfBlobstoreMode(p string) (string, error) {
	data, err := r.read(p)
	if err != nil {
		return "", err
	}

	mode, _ := data["mode"].(string)

	switch mode {
	case CFBlobstoreLocal, CFBlobstoreExternal:
		return mode, nil
	case "":
		return "", mgmtenv.Refuse(r.code, "vault's %s names no blobstore mode, and the bloc's envs need local or external; ocfp vault populate writes it", p)
	default:
		return "", mgmtenv.Refuse(r.code, "vault's %s names the blobstore mode %q, and the bloc's envs know only local and external", p, mode)
	}
}
