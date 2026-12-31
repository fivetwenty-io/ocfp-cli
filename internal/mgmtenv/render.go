package mgmtenv

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// EnvSuffix follows the bloc's name in the mgmt env's name.
const EnvSuffix = "-mgmt"

// Subnet is the bloc subnet that the mgmt director sits in. Its gateway is
// the address the director and the bastion both reach the Proxmox VE API
// at, and its reserved bosh_ip is the director's address.
const Subnet = "infra"

// OverridesKey is where the overrides sit in the bloc config, under the
// bosh deployment's entry.
const OverridesKey = "deployments.bosh.mgmt"

// defaultParkerPrefix names the CPI's parker VMs when the bloc config does
// not. It is the CPI's own fallback, which the kit's cpi-config hook also
// uses, so create-env and the director agree on it.
const defaultParkerPrefix = "bosh"

// VaultReader reads every key at one vault path. A path that holds nothing
// returns an error that matches vault.ErrSecretNotFound.
type VaultReader interface {
	GetAll(path string) (map[string]any, error)
}

// Inputs are what Render reads.
type Inputs struct {
	// Bloc is the bloc this host serves.
	Bloc string

	// Kit is the kit name the env file names: "dev" for a kit checkout
	// linked into the repository, and "bosh" for a released kit.
	Kit string

	// Vault reads the bloc's vault.
	Vault VaultReader

	// Overrides is the bloc config's deployments.bosh.mgmt map, or nil.
	Overrides map[string]any

	// Pins are the stemcell pins that the overrides may replace.
	Pins Pins

	// Pools lists the storage pools of the bloc's Proxmox VE node, which
	// the render reads to give the CPI a stemcell pool that can hold one.
	Pools pvepool.Lister

	// Written is the stemcell pool that the env file on the host names, as
	// WrittenPool reads it. The render keeps it unless the overrides name
	// one, so that a new render does not move an installation's pool.
	Written string
}

// Rendered is a rendered mgmt env file and what the later steps need of it.
type Rendered struct {
	// Env is the env's name, <bloc>-mgmt.
	Env string

	// Body is the env file, without the generated marker.
	Body []byte

	// StemcellURL and StemcellSHA1 are the stemcell the env file pins.
	StemcellURL  string
	StemcellSHA1 string

	// DirectorIP is the director's address.
	DirectorIP string

	// StemcellPool is the pool the CPI uploads stemcells to, and
	// StemcellPoolPicked says the render picked it from the node's pools
	// because neither vault nor the overrides named one that can hold a
	// stemcell.
	StemcellPool       string
	StemcellPoolPicked bool

	// StemcellPoolNote tells the operator which pool the render chose over
	// the one vault names, and why, and is empty when it chose none.
	StemcellPoolNote string

	// UnfitPool is the refusal of a kept pool that can no longer take a
	// stemcell. The env file must not be written while it is set.
	UnfitPool error

	// PVE is how the render reached the Proxmox VE API that the director is
	// built on. It holds credentials, so it is never printed.
	PVE pvepool.Conn
}

// overrideKeys are the keys the overrides map may hold, each with the CPI
// override or param it sets. Keys with no target are read on their own.
var overrideKeys = map[string]string{
	"node":             "pve_node",
	"network_bridge":   "pve_network_bridge",
	"vm_storage":       "pve_vm_storage",
	"disk_storage":     "pve_disk_storage",
	"stemcell_storage": "pve_stemcell_storage",
	"iso_storage":      "pve_iso_storage",
	"vmid_range_start": "pve_vmid_range_start",
	"parker_prefix":    "pve_parker_prefix",
	"director_cpu":     "pve_director_cpu",
	"director_memory":  "pve_director_memory",
	"director_disk":    "pve_director_disk",
	"stemcell_url":     "",
	"stemcell_sha1":    "",
}

// cpiStrings are the string keys of the vault's cpi/pve path that the env
// file carries as CPI overrides, each required unless the overrides set it.
var cpiStrings = []string{"node", "network_bridge", "vm_storage", "disk_storage", "stemcell_storage", "iso_storage"}

// sha1Hex is the form of a SHA-1 digest.
var sha1Hex = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Render renders the mgmt env file for in.Bloc. A key that the env file
// needs and that neither vault nor the overrides hold, or hold in a form it
// cannot use, is a refusal with CodeConfigMissing that names the key. An
// error that is not a refusal is a vault read that failed.
func Render(in Inputs) (Rendered, error) {
	if !enroll.ValidBloc(in.Bloc) {
		return Rendered{}, Refuse(CodeConfigMissing, "the bloc name this host serves is not a valid bloc name")
	}

	if in.Kit != "dev" && in.Kit != "bosh" {
		return Rendered{}, fmt.Errorf("render the mgmt env file: the kit %q is neither dev nor bosh", in.Kit)
	}

	r := renderer{in: in, base: path.Join(vault.SecretPrefix, vault.ConfigPrefix, in.Bloc, vault.MgmtEnvType)}

	return r.render()
}

// renderer holds one render's inputs and the vault paths it reads.
type renderer struct {
	in   Inputs
	base string
}

func (r renderer) render() (Rendered, error) {
	err := r.checkOverrideKeys()
	if err != nil {
		return Rendered{}, err
	}

	subnetPath := path.Join(r.base, "net", "subnets", Subnet)

	gateway, err := r.vaultString(subnetPath, "gateway")
	if err != nil {
		return Rendered{}, err
	}

	ip, err := r.directorIP(subnetPath)
	if err != nil {
		return Rendered{}, err
	}

	cpi, pick, err := r.cpiOverrides(gateway)
	if err != nil {
		return Rendered{}, err
	}

	pool, _ := cpi["pve_stemcell_storage"].(string)

	params, url, sum, err := r.params()
	if err != nil {
		return Rendered{}, err
	}

	// The kit's ocfp feature gives the director this same address from
	// vault, but its cpi-config hook reads params.static_ip from the env
	// file alone when it points the CPI's agent.mbus at the director's own
	// NATS, so the env names it too.
	params["static_ip"] = ip

	env := r.in.Bloc + EnvSuffix

	body, err := vault.RenderEnvFileV32(vault.WriteEnvFileV32Opts{
		Path:         env + ".yml",
		EnvName:      env,
		UseCreateEnv: true,
		Bloc:         r.in.Bloc,
		IAAS:         "pve",
		Kit:          r.in.Kit,
		Features:     Features(),
		Params:       params,
		CPIOverrides: cpi,
	})
	if err != nil {
		return Rendered{}, fmt.Errorf("render the mgmt env file: %w", err)
	}

	return Rendered{
		Env: env, Body: body, StemcellURL: url, StemcellSHA1: sum, DirectorIP: ip,
		StemcellPool: pool, StemcellPoolPicked: pick.Picked, StemcellPoolNote: pick.Note, UnfitPool: pick.Unfit, PVE: pick.Conn,
	}, nil
}

// directorIP returns the subnet's reserved bosh_ip, which has to be an IP
// address, since the kit builds the director's NATS URL from it.
func (r renderer) directorIP(subnetPath string) (string, error) {
	p := path.Join(subnetPath, "reserved-ips")

	ip, err := r.vaultString(p, "bosh_ip")
	if err != nil {
		return "", err
	}

	if _, err := netip.ParseAddr(ip); err != nil {
		return "", Refuse(CodeConfigMissing, "vault's %s:bosh_ip is not an IP address", p)
	}

	return ip, nil
}

// checkOverrideKeys refuses an overrides map with a key it does not know,
// which would otherwise be dropped without a word.
func (r renderer) checkOverrideKeys() error {
	keys := make([]string, 0, len(r.in.Overrides))
	for k := range r.in.Overrides {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	for _, k := range keys {
		if _, ok := overrideKeys[k]; !ok {
			return Refuse(CodeConfigMissing, "%s.%s in the bloc config is not a key the mgmt env file reads", OverridesKey, k)
		}
	}

	return nil
}

// cpiOverrides returns the bosh-configs.cpi map, and how its stemcell
// pool was chosen: both Proxmox VE hosts at the subnet's
// gateway, the node, bridge, and storages from vault or the overrides,
// with a stemcell pool that can hold a stemcell, and the port, TLS check,
// VMID base, and parker prefix as the native ints and bools that the
// CPI's config decoder needs.
func (r renderer) cpiOverrides(gateway string) (map[string]any, PoolPick, error) {
	var none PoolPick

	cpiPath := path.Join(r.base, "cpi", "pve")

	data, err := r.read(cpiPath)
	if err != nil {
		return nil, none, err
	}

	out := map[string]any{"pve_host": gateway, "pve_host_operator": gateway}
	overridden := map[string]bool{}

	for _, k := range cpiStrings {
		v, err := r.overrideString(k)
		if err != nil {
			return nil, none, err
		}

		overridden[k] = v != ""

		if v == "" {
			v, err = requiredString(data, cpiPath, k)
			if err != nil {
				return nil, none, err
			}
		}

		out[overrideKeys[k]] = v
	}

	port, err := vaultInt(data, cpiPath, "port", 8006)
	if err != nil {
		return nil, none, err
	}

	verify, err := vaultBool(data, cpiPath, "verify_ssl", false)
	if err != nil {
		return nil, none, err
	}

	pick, err := r.stemcellPool(out, data, cpiPath, port, verify, overridden["stemcell_storage"])
	if err != nil {
		return nil, none, err
	}

	vmid, err := vaultInt(data, cpiPath, "vmid_range_start", 0)
	if err != nil {
		return nil, none, err
	}

	if v, ok, err := r.overrideInt("vmid_range_start"); err != nil {
		return nil, none, err
	} else if ok {
		vmid = v
	}

	if vmid == 0 {
		return nil, none, Refuse(CodeConfigMissing, "neither %s:vmid_range_start in vault nor %s.vmid_range_start in the bloc config is set", cpiPath, OverridesKey)
	}

	prefix, err := r.overrideString("parker_prefix")
	if err != nil {
		return nil, none, err
	}

	if prefix == "" {
		prefix = defaultParkerPrefix
	}

	out["pve_port"] = port
	out["pve_verify_ssl"] = verify
	out["pve_vmid_range_start"] = vmid
	out["pve_parker_prefix"] = prefix

	return out, pick, nil
}

// stemcellPool sets out's pve_stemcell_storage to a pool on the node that
// can hold a stemcell, or to the one the env file names, and reports how
// it chose.
func (r renderer) stemcellPool(out, data map[string]any, cpiPath string, port int, verify, overridden bool) (PoolPick, error) {
	host, _ := out["pve_host"].(string)
	node, _ := out["pve_node"].(string)
	named, _ := out["pve_stemcell_storage"].(string)

	pick, err := PickStemcellPool(PoolQuery{
		Pools: r.in.Pools, CPI: data, CPIPath: cpiPath, Host: host, Port: port, VerifySSL: verify,
		Node: node, Named: named, Overridden: overridden, Written: r.in.Written,
		Code: CodeConfigMissing, OverridesKey: OverridesKey,
	})
	if err != nil {
		return PoolPick{}, err
	}

	out["pve_stemcell_storage"] = pick.Name

	return pick, nil
}

// PoolPick is the stemcell pool PickStemcellPool chose.
type PoolPick struct {
	// Name is the pool, and Picked says it was picked from the node's
	// pools because the one vault or the overrides named would not do.
	Name   string
	Picked bool

	// Note tells the operator why the pool is not the one vault names,
	// and is empty when it is.
	Note string

	// Unfit is the refusal of a written pool that was kept although it can
	// no longer take a stemcell.
	Unfit error

	// Conn is how the pools were read. It holds credentials.
	Conn pvepool.Conn
}

// PoolQuery is what PickStemcellPool reads.
type PoolQuery struct {
	// Pools lists the node's pools.
	Pools pvepool.Lister

	// CPI is the vault's cpi/pve data at CPIPath, which holds the
	// credentials the listing uses.
	CPI     map[string]any
	CPIPath string

	// Host, Port, and VerifySSL are where the host reaches the Proxmox VE
	// API: the infra subnet's gateway, as create-env reaches it.
	Host      string
	Port      int
	VerifySSL bool

	// Node is the node the director's VMs run on.
	Node string

	// Named is the stemcell pool that vault names, or that the overrides
	// name when Overridden is set.
	Named      string
	Overridden bool

	// Written is the pool the env file already names, which is kept unless
	// Overridden is set.
	Written string

	// Code is the code to refuse with, and OverridesKey the bloc config
	// map that a refusal names.
	Code, OverridesKey string
}

// PickStemcellPool returns the pool on q.Node that the CPI uploads
// stemcells to. A q.Written pool is kept, so that a render does not move
// it without being asked. The CPI uploads each stemcell as a qcow2 file with import content, which a
// block pool cannot hold, so a pool the overrides name must be an
// enabled, active file pool whose content allows import, and one vault
// names is kept only when it is. Otherwise the pick is the best such
// pool on the node. A node with none, a pool list that cannot be read,
// and a vault with no credentials to read it with are refusals under
// q.Code. Its reasons never carry a value read from vault or the API.
func PickStemcellPool(q PoolQuery) (PoolPick, error) {
	if q.Pools == nil {
		return PoolPick{}, errors.New("pick the stemcell pool: no lister of the node's storage pools")
	}

	conn, ok := pvepool.ConnFromCPI(q.CPI, q.Host, q.Port, q.VerifySSL)
	if !ok {
		return PoolPick{}, Refuse(q.Code, "vault's %s has no Proxmox VE credentials (api_token, token_id and token_secret, or username and password) to read the node's storage pools with", q.CPIPath)
	}

	if q.Written != "" && !q.Overridden {
		return keptPool(q, conn)
	}

	override, current := "", q.Named
	if q.Overridden {
		override, current = q.Named, ""
	}

	pool, err := pvepool.Pick(q.Pools, conn, q.Node, override, current)

	switch {
	case errors.Is(err, pvepool.ErrList):
		return PoolPick{}, unlisted(q.Code)
	case errors.Is(err, pvepool.ErrUnfitOverride):
		return PoolPick{}, Refuse(q.Code, "%s.stemcell_storage in the bloc config names a pool that the node lacks, or that is not an enabled, active file pool (dir, NFS, CIFS, or CephFS) whose content allows import", q.OverridesKey)
	case errors.Is(err, pvepool.ErrNoStemcellPool):
		return PoolPick{}, Refuse(q.Code, "the node has no writable, enabled, active file pool (dir, NFS, CIFS, or CephFS) whose content allows import, which the CPI uploads stemcells to; allow import content on one in Proxmox VE, or name one in %s.stemcell_storage in the bloc config", q.OverridesKey)
	case err != nil:
		return PoolPick{}, fmt.Errorf("pick the stemcell pool: %w", err)
	}

	pick := PoolPick{Name: pool.Name, Picked: pool.Name != q.Named, Conn: conn}
	if pick.Picked {
		pick.Note = fmt.Sprintf(", with stemcell pool %s from the node's pools, because the pool that vault names cannot take the stemcell files the CPI uploads; %s", pool.Name, whyPool(pool))
	}

	return pick, nil
}

// keptPool is the choice of the pool the env file already names.
func keptPool(q PoolQuery, conn pvepool.Conn) (PoolPick, error) {
	fit, err := pvepool.CanUpload(q.Pools, conn, q.Node, q.Written)
	if err != nil {
		return PoolPick{}, unlisted(q.Code)
	}

	pick := PoolPick{Name: q.Written, Conn: conn}
	if q.Written != q.Named {
		pick.Note = fmt.Sprintf(", keeping stemcell pool %s that the env file names rather than the one vault names; to move it, name a pool in %s.stemcell_storage in the bloc config", q.Written, q.OverridesKey)
	}

	if !fit {
		pick.Unfit = Refuse(q.Code, "the stemcell pool that the env file names is no longer an enabled, active, writable file pool whose content allows import, and a render does not move it by itself; name the pool to use in %s.stemcell_storage in the bloc config", q.OverridesKey)
	}

	return pick, nil
}

// unlisted is the refusal of a node whose pools cannot be listed.
func unlisted(code string) *Refusal {
	return Refuse(code, "the Proxmox VE API at the %s subnet's gateway did not list the node's storage pools, which the render reads to pick the stemcell pool", Subnet)
}

// whyPool says why a pick is p and not some other pool of the node.
func whyPool(p pvepool.Pool) string {
	switch {
	case p.Clustered && p.Shared:
		return "it is shared, and every node can read a shared pool"
	case p.Clustered:
		return "it is local because no writable shared pool can take them, and on a cluster the CPI accepts that only when vm_storage is shared or stemcell_replicate_local is on"
	case p.Shared:
		return "it is shared because no local pool of the node can take them"
	default:
		return "a local pool comes before a share, which may refuse writes without saying so"
	}
}

// WrittenPool returns the stemcell pool that the env file at path names,
// and "" when there is no file there or it names none. A file that Write
// would refuse to replace for its form also gives "".
func WrittenPool(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("read the env file %s: %w", filepath.Base(path), err)
	}

	if !info.Mode().IsRegular() || info.Size() > maxEnvFile {
		return "", nil
	}

	data, err := os.ReadFile(path) //nolint:gosec // the env file this package writes
	if err != nil {
		return "", fmt.Errorf("read the env file %s: %w", filepath.Base(path), err)
	}

	var doc struct {
		Configs struct {
			CPI struct {
				Pool string `yaml:"pve_stemcell_storage"`
			} `yaml:"cpi"`
		} `yaml:"bosh-configs"`
	}

	// A file that does not parse names no pool, and Write refuses it.
	if yaml.Unmarshal(data, &doc) != nil {
		return "", nil //nolint:nilerr // Write refuses the file
	}

	return doc.Configs.CPI.Pool, nil
}

// params returns the params block, with the stemcell it pins.
func (r renderer) params() (map[string]any, string, string, error) {
	pinned, err := PinnedStemcell(r.in.Overrides, r.in.Pins, CodeConfigMissing)
	if err != nil {
		return nil, "", "", err
	}

	url, sum := pinned.StemcellURL, pinned.StemcellSHA1

	params := map[string]any{
		"ocfp_bloc":     r.in.Bloc,
		"ocfp_subnet":   Subnet,
		"stemcell_url":  url,
		"stemcell_sha1": sum,
	}

	for _, k := range []string{"director_cpu", "director_memory", "director_disk"} {
		v, ok, err := r.overrideInt(k)
		if err != nil {
			return nil, "", "", err
		}

		if ok {
			params[overrideKeys[k]] = v
		}
	}

	return params, url, sum, nil
}

// read reads every key at p, with a path that holds nothing read as empty.
func (r renderer) read(p string) (map[string]any, error) {
	if r.in.Vault == nil {
		return nil, errors.New("render the mgmt env file: no vault to read")
	}

	data, err := r.in.Vault.GetAll(p)
	if errors.Is(err, vault.ErrSecretNotFound) {
		return map[string]any{}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read %s from vault: %w", p, err)
	}

	return data, nil
}

// vaultString reads the required string key at p.
func (r renderer) vaultString(p, key string) (string, error) {
	data, err := r.read(p)
	if err != nil {
		return "", err
	}

	return requiredString(data, p, key)
}

// overrideString returns the override's string, or "" when it is unset.
func (r renderer) overrideString(key string) (string, error) {
	v, ok := r.in.Overrides[key]
	if !ok || v == nil {
		return "", nil
	}

	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" || strings.ContainsAny(s, "\r\n") {
		return "", Refuse(CodeConfigMissing, "%s.%s in the bloc config is not a one-line string", OverridesKey, key)
	}

	return strings.TrimSpace(s), nil
}

// overrideInt returns the override's whole number, and whether it is set.
func (r renderer) overrideInt(key string) (int, bool, error) {
	v, ok := r.in.Overrides[key]
	if !ok || v == nil {
		return 0, false, nil
	}

	n, ok := wholeNumber(v)
	if !ok {
		return 0, false, Refuse(CodeConfigMissing, "%s.%s in the bloc config is not a positive whole number", OverridesKey, key)
	}

	return n, true, nil
}

// requiredString returns data's non-empty one-line string at key.
func requiredString(data map[string]any, p, key string) (string, error) {
	v, ok := data[key]
	if !ok {
		return "", Refuse(CodeConfigMissing, "vault has no %s:%s", p, key)
	}

	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" || strings.ContainsAny(s, "\r\n") {
		return "", Refuse(CodeConfigMissing, "vault's %s:%s is not a one-line string", p, key)
	}

	return strings.TrimSpace(s), nil
}

// vaultInt returns data's whole number at key, which vault keeps as a
// string, or def when the key is unset.
func vaultInt(data map[string]any, p, key string, def int) (int, error) {
	v, ok := data[key]
	if !ok {
		return def, nil
	}

	n, ok := wholeNumber(v)
	if !ok {
		return 0, Refuse(CodeConfigMissing, "vault's %s:%s is not a positive whole number", p, key)
	}

	return n, nil
}

// vaultBool returns data's bool at key, which vault keeps as a string, or
// def when the key is unset.
func vaultBool(data map[string]any, p, key string, def bool) (bool, error) {
	v, ok := data[key]
	if !ok {
		return def, nil
	}

	switch b := v.(type) {
	case bool:
		return b, nil
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(b))
		if err == nil {
			return parsed, nil
		}
	}

	return false, Refuse(CodeConfigMissing, "vault's %s:%s is not true or false", p, key)
}

// wholeNumber reads v as a positive whole number, from the forms YAML and
// vault give one.
func wholeNumber(v any) (int, bool) {
	var n int64

	switch x := v.(type) {
	case int:
		n = int64(x)
	case int64:
		n = x
	case uint64:
		if x > math.MaxInt32 {
			return 0, false
		}

		n = int64(x) //nolint:gosec // bounded above
	case float64:
		if x != math.Trunc(x) || x > math.MaxInt32 {
			return 0, false
		}

		n = int64(x)
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(x), 10, 32)
		if err != nil {
			return 0, false
		}

		n = parsed
	default:
		return 0, false
	}

	if n <= 0 || n > math.MaxInt32 {
		return 0, false
	}

	return int(n), true
}
