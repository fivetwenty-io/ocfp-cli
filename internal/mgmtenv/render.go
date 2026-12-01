package mgmtenv

import (
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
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

	ip, err := r.vaultString(path.Join(subnetPath, "reserved-ips"), "bosh_ip")
	if err != nil {
		return Rendered{}, err
	}

	cpi, err := r.cpiOverrides(gateway)
	if err != nil {
		return Rendered{}, err
	}

	params, url, sum, err := r.params()
	if err != nil {
		return Rendered{}, err
	}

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

	return Rendered{Env: env, Body: body, StemcellURL: url, StemcellSHA1: sum, DirectorIP: ip}, nil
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

// cpiOverrides returns the bosh-configs.cpi map: both Proxmox VE hosts at
// the subnet's gateway, the node, bridge, and storages from vault or the
// overrides, and the port, TLS check, VMID base, and parker prefix as the
// native ints and bools that the CPI's config decoder needs.
func (r renderer) cpiOverrides(gateway string) (map[string]any, error) {
	cpiPath := path.Join(r.base, "cpi", "pve")

	data, err := r.read(cpiPath)
	if err != nil {
		return nil, err
	}

	out := map[string]any{"pve_host": gateway, "pve_host_operator": gateway}

	for _, k := range cpiStrings {
		v, err := r.overrideString(k)
		if err != nil {
			return nil, err
		}

		if v == "" {
			v, err = requiredString(data, cpiPath, k)
			if err != nil {
				return nil, err
			}
		}

		out[overrideKeys[k]] = v
	}

	port, err := vaultInt(data, cpiPath, "port", 8006)
	if err != nil {
		return nil, err
	}

	verify, err := vaultBool(data, cpiPath, "verify_ssl", false)
	if err != nil {
		return nil, err
	}

	vmid, err := vaultInt(data, cpiPath, "vmid_range_start", 0)
	if err != nil {
		return nil, err
	}

	if v, ok, err := r.overrideInt("vmid_range_start"); err != nil {
		return nil, err
	} else if ok {
		vmid = v
	}

	if vmid == 0 {
		return nil, Refuse(CodeConfigMissing, "neither %s:vmid_range_start in vault nor %s.vmid_range_start in the bloc config is set", cpiPath, OverridesKey)
	}

	prefix, err := r.overrideString("parker_prefix")
	if err != nil {
		return nil, err
	}

	if prefix == "" {
		prefix = defaultParkerPrefix
	}

	out["pve_port"] = port
	out["pve_verify_ssl"] = verify
	out["pve_vmid_range_start"] = vmid
	out["pve_parker_prefix"] = prefix

	return out, nil
}

// params returns the params block, with the stemcell it pins.
func (r renderer) params() (map[string]any, string, string, error) {
	url, err := r.overrideString("stemcell_url")
	if err != nil {
		return nil, "", "", err
	}

	sum, err := r.overrideString("stemcell_sha1")
	if err != nil {
		return nil, "", "", err
	}

	switch {
	case url == "" && sum == "":
		url, sum = r.in.Pins.StemcellURL, r.in.Pins.StemcellSHA1
	case url == "" || sum == "":
		return nil, "", "", Refuse(CodeConfigMissing, "%s.stemcell_url and %s.stemcell_sha1 in the bloc config must be set together", OverridesKey, OverridesKey)
	}

	if !strings.HasPrefix(url, "https://") || strings.ContainsAny(url, "@ \t\r\n") {
		return nil, "", "", Refuse(CodeConfigMissing, "the stemcell URL is not an https URL without credentials")
	}

	if !sha1Hex.MatchString(sum) {
		return nil, "", "", Refuse(CodeConfigMissing, "the stemcell SHA-1 is not 40 lowercase hex digits")
	}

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
