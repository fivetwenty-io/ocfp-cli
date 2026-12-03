package blocenv

import (
	"path"
	"strings"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// OCFOverridesKey is where the OCF director's overrides sit in the bloc
// config, under the bosh deployment's entry.
const OCFOverridesKey = "deployments.bosh.ocf"

// OCFSubnet is the bloc subnet that the OCF director sits in.
const OCFSubnet = "ocfp-0"

// ocfRepo is the deployment repository that holds the OCF director env.
const ocfRepo = "bosh"

// ocfOverrideKeys are the keys the OCF overrides map may hold, each with
// the CPI override it sets. Keys with no target are read on their own.
var ocfOverrideKeys = map[string]string{
	"node":             "pve_node",
	"network_bridge":   "pve_network_bridge",
	"vm_storage":       "pve_vm_storage",
	"disk_storage":     "pve_disk_storage",
	"stemcell_storage": "pve_stemcell_storage",
	"iso_storage":      "pve_iso_storage",
	"vmid_range_start": "pve_vmid_range_start",
	"parker_prefix":    "pve_parker_prefix",
	"stemcell_url":     "",
	"stemcell_sha1":    "",
}

// ocfCPIStrings are the string keys of the ocf scope's cpi/pve path that
// the env file carries, each required unless the overrides set it.
var ocfCPIStrings = []string{"node", "network_bridge", "vm_storage", "disk_storage", "stemcell_storage", "iso_storage"}

// ocfDirectorRAM is the director VM's memory in MiB. The kit gives a dev
// scale director 4096, which is too little for a director that compiles
// releases.
const ocfDirectorRAM = 8192

// ocfFeatures are the kit features of the OCF director: its database and
// blobstore stay on the director, and its releases are built against the
// pinned stemcell. The kit keeps the director's own blobstore on Proxmox VE
// either way, but it defines that blobstore's secrets and variables for an
// ocfp env only when the env names internal-blobstore.
func ocfFeatures() []string {
	return []string{"ocfp", "internal-db", "source-releases", "internal-blobstore"}
}

// RenderOCF renders the OCF director env file for in.Bloc, the <bloc>-ocf
// env of the bosh repository, which the mgmt director deploys. Its
// network and CPI settings come from the ocf scope of the bloc's vault,
// with the bloc config's deployments.bosh.ocf map over them. A key that
// the env file needs and that neither holds, or holds in a form it cannot
// use, is a refusal with CodeOCFConfigMissing. An error that is not a
// refusal is a vault read that failed.
func RenderOCF(in Inputs) (Rendered, error) {
	r := renderer{in: in, code: CodeOCFConfigMissing, overridesKey: OCFOverridesKey}

	err := r.checkBloc()
	if err != nil {
		return Rendered{}, err
	}

	err = r.checkOverrideKeys(ocfOverrideKeys)
	if err != nil {
		return Rendered{}, err
	}

	mgmtIP, err := r.mgmtDirectorIP()
	if err != nil {
		return Rendered{}, err
	}

	subnetPath := path.Join(r.scope(vault.OCFEnvType), "net", "subnets", OCFSubnet)

	subnet, err := r.read(subnetPath)
	if err != nil {
		return Rendered{}, err
	}

	net := map[string]string{}

	for _, k := range []string{"cidr_block", "gateway", "dns"} {
		net[k], err = r.requiredString(subnet, subnetPath, k)
		if err != nil {
			return Rendered{}, err
		}
	}

	ip, err := r.vaultString(path.Join(subnetPath, "reserved-ips"), "bosh_ip")
	if err != nil {
		return Rendered{}, err
	}

	cpi, pool, picked, err := r.ocfCPI(net["gateway"])
	if err != nil {
		return Rendered{}, err
	}

	stem, err := r.stemcell()
	if err != nil {
		return Rendered{}, err
	}

	env := in.Bloc + OCFSuffix
	mgmt := in.Bloc + MgmtSuffix

	body, err := marshal(yaml.MapSlice{
		item("genesis", yaml.MapSlice{
			item("env", env),
			item("min_version", minGenesis),
			item("bosh_env", mgmt+"@/secret/exodus/"),
			item("bosh_exodus_base", "/secret/exodus/"+mgmt+"/bosh"),
			item("entomb", true),
		}),
		item("kit", yaml.MapSlice{
			item("name", in.Kit),
			item("version", "latest"),
			item("iaas", "pve"),
			item("scale", "dev"),
			item("features", ocfFeatures()),
		}),
		item("params", yaml.MapSlice{
			item("ocfp_bloc", in.Bloc),
			item("ocfp_subnet", OCFSubnet),
			item("static_ip", ip),
			item("subnet_addr", net["cidr_block"]),
			item("default_gateway", net["gateway"]),
			item("availability_zones", []string{env + "-z1"}),
			item("dns_cache", true),
			item("stemcell_os", stem.StemcellOS),
			item("stemcell_version", stem.StemcellVersion),
			// The kit's bosh-variables grab these with no fallback, so the
			// manifest does not merge without them, though only a
			// create-env director reads them.
			item("stemcell_url", stem.StemcellURL),
			item("stemcell_sha1", stem.StemcellSHA1),
		}),
		item("bosh-configs", yaml.MapSlice{
			item("cloud", yaml.MapSlice{
				item("network_defaults", yaml.MapSlice{
					item("subnets", yaml.MapSlice{item("dns", dnsList(net["dns"]))}),
				}),
			}),
			item("cpi", cpi),
		}),
	})
	if err != nil {
		return Rendered{}, err
	}

	stem.Env, stem.Repo, stem.Deployment = env, ocfRepo, env+"-bosh"
	stem.Body, stem.MgmtDirectorIP, stem.DirectorIP = body, mgmtIP, ip
	stem.StemcellPool, stem.StemcellPoolPicked = pool, picked

	return stem, nil
}

// ocfCPI returns the bosh-configs.cpi block, its stemcell pool, and
// whether the render picked that pool: both Proxmox VE hosts at the
// subnet's gateway, the node, bridge, and storages from vault or the
// overrides, with a stemcell pool that can hold a stemcell, and the port,
// TLS check, VMID base, and parker prefix as the native ints and bools
// that the CPI's config decoder needs. It also sizes the director VM's
// memory.
func (r renderer) ocfCPI(gateway string) (yaml.MapSlice, string, bool, error) {
	cpiPath := path.Join(r.scope(vault.OCFEnvType), "cpi", "pve")

	data, err := r.read(cpiPath)
	if err != nil {
		return nil, "", false, err
	}

	vals := map[string]string{}
	overridden := false

	for _, k := range ocfCPIStrings {
		v, err := r.overrideString(k)
		if err != nil {
			return nil, "", false, err
		}

		if k == "stemcell_storage" {
			overridden = v != ""
		}

		if v == "" {
			v, err = r.requiredString(data, cpiPath, k)
			if err != nil {
				return nil, "", false, err
			}
		}

		vals[k] = v
	}

	port, err := r.vaultInt(data, cpiPath, "port", 8006)
	if err != nil {
		return nil, "", false, err
	}

	verify, err := r.vaultBool(data, cpiPath, "verify_ssl", false)
	if err != nil {
		return nil, "", false, err
	}

	pool, picked, err := r.ocfStemcellPool(data, cpiPath, port, verify, vals, overridden)
	if err != nil {
		return nil, "", false, err
	}

	vals["stemcell_storage"] = pool

	out := yaml.MapSlice{item("pve_host", gateway), item("pve_host_operator", gateway)}
	for _, k := range ocfCPIStrings {
		out = append(out, item(ocfOverrideKeys[k], vals[k]))
	}

	vmid, err := r.vaultInt(data, cpiPath, "vmid_range_start", 0)
	if err != nil {
		return nil, "", false, err
	}

	if v, ok, err := r.overrideInt("vmid_range_start"); err != nil {
		return nil, "", false, err
	} else if ok {
		vmid = v
	}

	if vmid == 0 {
		return nil, "", false, mgmtenv.Refuse(r.code, "neither %s:vmid_range_start in vault nor %s.vmid_range_start in the bloc config is set", cpiPath, OCFOverridesKey)
	}

	prefix, err := r.overrideString("parker_prefix")
	if err != nil {
		return nil, "", false, err
	}

	if prefix == "" {
		prefix = "bosh"
	}

	return append(out,
		item("pve_port", port),
		item("pve_verify_ssl", verify),
		item("pve_vmid_range_start", vmid),
		item("pve_parker_prefix", prefix),
		item("pve_bosh_ram", ocfDirectorRAM)), pool, picked, nil
}

// ocfStemcellPool picks the OCF director's stemcell pool on its node. The
// host reads the node's pools at the mgmt infra subnet's gateway, where
// it reaches the Proxmox VE API, with the credentials in the ocf scope's
// cpi/pve data.
func (r renderer) ocfStemcellPool(data map[string]any, cpiPath string, port int, verify bool, vals map[string]string, overridden bool) (string, bool, error) {
	infra := path.Join(r.scope(vault.MgmtEnvType), "net", "subnets", mgmtenv.Subnet)

	host, err := r.vaultString(infra, "gateway")
	if err != nil {
		return "", false, err
	}

	return mgmtenv.PickStemcellPool(mgmtenv.PoolQuery{
		Pools: r.in.Pools, CPI: data, CPIPath: cpiPath, Host: host, Port: port, VerifySSL: verify,
		Node: vals["node"], Named: vals["stemcell_storage"], Overridden: overridden,
		Code: r.code, OverridesKey: OCFOverridesKey,
	})
}

// stemcell returns the stemcell the director is given: the pins, or the
// overrides' URL and SHA-1 when both are set, with the version and OS that
// the URL's file name gives.
func (r renderer) stemcell() (Rendered, error) {
	url, err := r.overrideString("stemcell_url")
	if err != nil {
		return Rendered{}, err
	}

	sum, err := r.overrideString("stemcell_sha1")
	if err != nil {
		return Rendered{}, err
	}

	switch {
	case url == "" && sum == "":
		url, sum = r.in.Pins.StemcellURL, r.in.Pins.StemcellSHA1
	case url == "" || sum == "":
		return Rendered{}, mgmtenv.Refuse(r.code, "%s.stemcell_url and %s.stemcell_sha1 in the bloc config must be set together", OCFOverridesKey, OCFOverridesKey)
	}

	if !strings.HasPrefix(url, "https://") || strings.ContainsAny(url, "@ \t\r\n") {
		return Rendered{}, mgmtenv.Refuse(r.code, "the stemcell URL is not an https URL without credentials")
	}

	if !sha1Hex.MatchString(sum) {
		return Rendered{}, mgmtenv.Refuse(r.code, "the stemcell SHA-1 is not 40 lowercase hex digits")
	}

	m := stemcellFile.FindStringSubmatch(url)
	if m == nil {
		return Rendered{}, mgmtenv.Refuse(r.code, "the stemcell URL does not end in a bosh-stemcell-<version>-<infrastructure>-<os>.tgz file name")
	}

	return Rendered{StemcellURL: url, StemcellSHA1: sum, StemcellVersion: m[1], StemcellOS: m[2]}, nil
}

// dnsList splits the subnet's dns, which vault holds as one string of
// servers apart by commas or spaces.
func dnsList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}
