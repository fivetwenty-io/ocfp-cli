package blocenv

import (
	"path"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// OCFOverridesKey is where the OCF director's overrides sit in the bloc
// config, under the bosh deployment's entry.
const OCFOverridesKey = "deployments.bosh.ocf"

// OCFSubnet is the bloc subnet that the OCF director sits in.
const OCFSubnet = "ocfp-0"

// ocfRepo is the deployment repository that holds the OCF director env.
const ocfRepo = "bosh"

// OCFEnvFile is where bloc's OCF director env file sits under the
// deployments directory.
func OCFEnvFile(bloc string) string {
	return path.Join(ocfRepo, bloc+OCFSuffix+".yml")
}

// ocfOverrideKeys are the keys the OCF overrides map may hold, each with
// the CPI override it sets. The stemcell is not among them, because the
// OCF director runs the one the mgmt env pins.
var ocfOverrideKeys = map[string]string{
	"node":             "pve_node",
	"network_bridge":   "pve_network_bridge",
	"vm_storage":       "pve_vm_storage",
	"disk_storage":     "pve_disk_storage",
	"stemcell_storage": "pve_stemcell_storage",
	"iso_storage":      "pve_iso_storage",
	"vmid_range_start": "pve_vmid_range_start",
	"parker_prefix":    "pve_parker_prefix",
}

// ocfCPIStrings are the string keys of the ocf scope's cpi/pve path that
// the env file carries, each required unless the overrides set it.
var ocfCPIStrings = []string{"node", "network_bridge", "vm_storage", "disk_storage", "stemcell_storage", "iso_storage"}

// noble is the only stemcell OS a Proxmox VE bloc runs.
const noble = "ubuntu-noble"

// ocfFeatures are the kit features of the OCF director: its database and
// blobstore stay on the director, and its releases are built against the
// pinned stemcell. The kit keeps the director's own blobstore on Proxmox VE
// either way, but it defines that blobstore's secrets and variables for an
// ocfp env only when the env names internal-blobstore.
func ocfFeatures() []string {
	return []string{"ocfp", "internal-db", "source-releases", "internal-blobstore"}
}

// ocfCFBlobstoreCALookup looks up, in the ocf scope that the kit reads,
// the CA of the external store that CF keeps its blobs in.
const ocfCFBlobstoreCALookup = `(( vault meta.ocfp.vault.config "/cf/blobstores/main:ca_cert" ))`

// ocfTrust is the env file's meta block, which adds the CA of the CF
// blobstore to the director's trusted certs when CF keeps its blobs in an
// external store whose certificate that CA signed, and is nil otherwise.
// The cf kit names no CA for the store, so its VMs verify the store's
// certificate only against the certs the OCF director hands them. A local
// blobstore, or an external one that vault gives no CA, needs none.
func (r renderer) ocfTrust() (yaml.MapSlice, error) {
	store, err := r.read(path.Join(r.scope(vault.OCFEnvType), "cf", "blobstores", "main"))
	if err != nil {
		return nil, err
	}

	mode, _ := store["mode"].(string)
	ca, _ := store["ca_cert"].(string)

	if mode != CFBlobstoreExternal || strings.TrimSpace(ca) == "" {
		return nil, nil
	}

	return yaml.MapSlice{
		item("ocfp", yaml.MapSlice{
			item("certs", yaml.MapSlice{
				item("trusted", []string{"(( append ))", ocfCFBlobstoreCALookup}),
			}),
		}),
	}, nil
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

	cpi, pick, err := r.ocfCPI(net["gateway"])
	if err != nil {
		return Rendered{}, err
	}

	stem, err := r.stemcell()
	if err != nil {
		return Rendered{}, err
	}

	trust, err := r.ocfTrust()
	if err != nil {
		return Rendered{}, err
	}

	env := in.Bloc + OCFSuffix
	mgmt := in.Bloc + MgmtSuffix

	doc := yaml.MapSlice{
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
	}
	if trust != nil {
		doc = append(doc, item("meta", trust))
	}

	body, err := marshal(doc)
	if err != nil {
		return Rendered{}, err
	}

	stem.Env, stem.Repo, stem.Deployment = env, ocfRepo, env+"-bosh"
	stem.Body, stem.MgmtDirectorIP, stem.DirectorIP = body, mgmtIP, ip
	stem.StemcellPool, stem.StemcellPoolPicked, stem.StemcellPoolNote = pick.Name, pick.Picked, pick.Note
	stem.UnfitPool = pick.Unfit

	return stem, nil
}

// ocfCPI returns the bosh-configs.cpi block, its stemcell pool, and
// whether the render picked that pool: both Proxmox VE hosts at the
// subnet's gateway, the node, bridge, and storages from vault or the
// overrides, with a stemcell pool that can hold a stemcell, and the port,
// TLS check, VMID base, and parker prefix as the native ints and bools
// that the CPI's config decoder needs.
func (r renderer) ocfCPI(gateway string) (yaml.MapSlice, mgmtenv.PoolPick, error) {
	var none mgmtenv.PoolPick

	cpiPath := path.Join(r.scope(vault.OCFEnvType), "cpi", "pve")

	data, err := r.read(cpiPath)
	if err != nil {
		return nil, none, err
	}

	vals := map[string]string{}
	overridden := false

	for _, k := range ocfCPIStrings {
		v, err := r.overrideString(k)
		if err != nil {
			return nil, none, err
		}

		if k == "stemcell_storage" {
			overridden = v != ""
		}

		if v == "" {
			v, err = r.requiredString(data, cpiPath, k)
			if err != nil {
				return nil, none, err
			}
		}

		vals[k] = v
	}

	port, err := r.vaultInt(data, cpiPath, "port", 8006)
	if err != nil {
		return nil, none, err
	}

	verify, err := r.vaultBool(data, cpiPath, "verify_ssl", false)
	if err != nil {
		return nil, none, err
	}

	pick, err := r.ocfStemcellPool(data, cpiPath, port, verify, vals, overridden)
	if err != nil {
		return nil, none, err
	}

	vals["stemcell_storage"] = pick.Name

	out := yaml.MapSlice{item("pve_host", gateway), item("pve_host_operator", gateway)}
	for _, k := range ocfCPIStrings {
		out = append(out, item(ocfOverrideKeys[k], vals[k]))
	}

	vmid, err := r.vaultInt(data, cpiPath, "vmid_range_start", 0)
	if err != nil {
		return nil, none, err
	}

	if v, ok, err := r.overrideInt("vmid_range_start"); err != nil {
		return nil, none, err
	} else if ok {
		vmid = v
	}

	if vmid == 0 {
		return nil, none, mgmtenv.Refuse(r.code, "neither %s:vmid_range_start in vault nor %s.vmid_range_start in the bloc config is set", cpiPath, OCFOverridesKey)
	}

	prefix, err := r.overrideString("parker_prefix")
	if err != nil {
		return nil, none, err
	}

	if prefix == "" {
		prefix = "bosh"
	}

	return append(out,
		item("pve_port", port),
		item("pve_verify_ssl", verify),
		item("pve_vmid_range_start", vmid),
		item("pve_parker_prefix", prefix)), pick, nil
}

// ocfStemcellPool picks the OCF director's stemcell pool on its node. The
// host reads the node's pools at the mgmt infra subnet's gateway, where
// it reaches the Proxmox VE API, with the credentials in the ocf scope's
// cpi/pve data.
func (r renderer) ocfStemcellPool(data map[string]any, cpiPath string, port int, verify bool, vals map[string]string, overridden bool) (mgmtenv.PoolPick, error) {
	var none mgmtenv.PoolPick

	infra := path.Join(r.scope(vault.MgmtEnvType), "net", "subnets", mgmtenv.Subnet)

	host, err := r.vaultString(infra, "gateway")
	if err != nil {
		return none, err
	}

	return mgmtenv.PickStemcellPool(mgmtenv.PoolQuery{
		Pools: r.in.Pools, CPI: data, CPIPath: cpiPath, Host: host, Port: port, VerifySSL: verify,
		Node: vals["node"], Named: vals["stemcell_storage"], Overridden: overridden,
		Code: r.code, OverridesKey: OCFOverridesKey, Written: r.in.Written,
	})
}

// stemcell returns the stemcell the director is given, which is the one
// the mgmt env pins, so both directors run the same stemcell. The version
// and OS come from the URL's file name, and a Proxmox VE bloc runs
// ubuntu-noble only.
func (r renderer) stemcell() (Rendered, error) {
	pinned, err := mgmtenv.PinnedStemcell(r.in.MgmtOverrides, r.in.Pins, r.code)
	if err != nil {
		return Rendered{}, err
	}

	m := stemcellFile.FindStringSubmatch(pinned.StemcellURL)
	if m == nil {
		return Rendered{}, mgmtenv.Refuse(r.code, "the stemcell URL in %s does not end in a bosh-stemcell-<version>-<infrastructure>-<os>.tgz file name", mgmtenv.OverridesKey)
	}

	if m[2] != noble {
		return Rendered{}, mgmtenv.Refuse(r.code, "the stemcell in %s is %s, and the bloc's directors and vault run %s only", mgmtenv.OverridesKey, m[2], noble)
	}

	return Rendered{StemcellURL: pinned.StemcellURL, StemcellSHA1: pinned.StemcellSHA1, StemcellVersion: m[1], StemcellOS: m[2]}, nil
}

// dnsList splits the subnet's dns, which vault holds as one string of
// servers apart by commas or spaces.
func dnsList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}
