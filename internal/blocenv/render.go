package blocenv

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// MgmtSuffix and OCFSuffix follow the bloc's name in the names of its mgmt
// and OCF envs.
const (
	MgmtSuffix = "-mgmt"
	OCFSuffix  = "-ocf"
)

// minGenesis is the oldest Genesis that reads the env files.
const minGenesis = "3.2.0"

// envFileIndent is how far each level is indented. Genesis reads
// genesis.env from the text before it parses any YAML, and only at two.
const envFileIndent = 2

// VaultReader reads every key at one vault path. A path that holds nothing
// returns an error that matches vault.ErrSecretNotFound.
type VaultReader interface {
	GetAll(path string) (map[string]any, error)
}

// Inputs are what the renderers read.
type Inputs struct {
	// Bloc is the bloc this host serves.
	Bloc string

	// Kit is the kit name the env file names: DevKit for a kit checkout
	// linked into the repository, and the kit's own name otherwise.
	Kit string

	// Repo is the deployment repository that holds the env file. For the
	// mgmt vault it is the bloc's secrets backend, openbao or vault.
	Repo string

	// Vault reads the bloc's vault.
	Vault VaultReader

	// FromInception is whether Vault reads the bloc's inception vault. It
	// is false for the mgmt vault, and when nobody can tell which it is.
	FromInception bool

	// Overrides is the bloc config's map for the env, or nil.
	Overrides map[string]any

	// MgmtOverrides is the bloc config's map for the mgmt env, or nil. The
	// OCF env reads the mgmt env's stemcell from it.
	MgmtOverrides map[string]any

	// Pins are the stemcell pins that the mgmt env's overrides may replace.
	Pins mgmtenv.Pins

	// Pools lists the storage pools of the bloc's Proxmox VE node, which
	// the OCF director's render reads to give its CPI a stemcell pool
	// that can hold one. The vault's render does not read it.
	Pools pvepool.Lister

	// Written is the stemcell pool that the OCF env file on the host
	// names, as mgmtenv.WrittenPool reads it. The render keeps it unless
	// the overrides name one, as the mgmt env's render does.
	Written string
}

// Rendered is a rendered env file and what the verb's later steps need of
// it.
type Rendered struct {
	// Env is the env's name, and Repo the repository that holds it.
	Env, Repo string

	// KitVersion is the kit release that the env file pins. It is empty
	// for an env file that names latest, which takes the newest release
	// the repository holds, or a kit checkout linked into it.
	KitVersion string

	// Deployment is the BOSH deployment's name on the mgmt director.
	Deployment string

	// Body is the env file, without the generated marker.
	Body []byte

	// MgmtDirectorIP is the address of the mgmt director, which deploys
	// both envs.
	MgmtDirectorIP string

	// DirectorIP is the OCF director's address. It is empty for the vault.
	DirectorIP string

	// SecretsBase is where Genesis keeps the vault env's secrets in the
	// bloc's vault, with no slash at either end. It is empty for the OCF
	// director.
	SecretsBase string

	// The stemcell that the OCF director is given, empty for the vault.
	StemcellURL, StemcellSHA1, StemcellOS, StemcellVersion string

	// StemcellPool is the pool the OCF director's CPI uploads stemcells
	// to, and StemcellPoolPicked says the render picked it from the
	// node's pools because neither vault nor the overrides named one that
	// can hold a stemcell. Both are empty for the vault.
	StemcellPool       string
	StemcellPoolPicked bool

	// StemcellPoolNote says why a picked pool was picked, for the operator.
	StemcellPoolNote string

	// UnfitPool is the refusal of a kept pool that can no longer take a
	// stemcell. The env file must not be written while it is set.
	UnfitPool error
}

// DevKit is the kit name of a kit checkout linked into the repository,
// which has no release to pin.
const DevKit = "dev"

// renderer holds one render's inputs, the code it refuses with, and where
// the bloc config's overrides sit.
type renderer struct {
	in           Inputs
	code         string
	overridesKey string
}

// mgmtDirectorIP reads the mgmt director's address from the mgmt scope.
func (r renderer) mgmtDirectorIP() (string, error) {
	p := path.Join(r.scope(vault.MgmtEnvType), "net", "subnets", mgmtenv.Subnet, "reserved-ips")

	return r.vaultString(p, "bosh_ip")
}

// scope is the bloc's config path for the env type.
func (r renderer) scope(envType string) string {
	return path.Join(vault.SecretPrefix, vault.ConfigPrefix, r.in.Bloc, envType)
}

// checkBloc refuses a bloc name that is not one.
func (r renderer) checkBloc() error {
	if !enroll.ValidBloc(r.in.Bloc) {
		return mgmtenv.Refuse(r.code, "the bloc name this host serves is not a valid bloc name")
	}

	if r.in.Kit == "" || strings.ContainsAny(r.in.Kit, " \t\r\n/") {
		return fmt.Errorf("render the env file: the kit name %q is not one", r.in.Kit)
	}

	return nil
}

// checkOverrideKeys refuses an overrides map with a key that is not in
// known, which would otherwise be dropped without a word.
func (r renderer) checkOverrideKeys(known map[string]string) error {
	keys := make([]string, 0, len(r.in.Overrides))
	for k := range r.in.Overrides {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	for _, k := range keys {
		if _, ok := known[k]; !ok {
			return mgmtenv.Refuse(r.code, "%s.%s in the bloc config is not a key the env file reads", r.overridesKey, k)
		}
	}

	return nil
}

// read reads every key at p, with a path that holds nothing read as empty.
func (r renderer) read(p string) (map[string]any, error) {
	if r.in.Vault == nil {
		return nil, errors.New("render the env file: no vault to read")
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

	return r.requiredString(data, p, key)
}

// requiredString returns data's non-empty one-line string at key.
func (r renderer) requiredString(data map[string]any, p, key string) (string, error) {
	v, ok := data[key]
	if !ok {
		return "", mgmtenv.Refuse(r.code, "vault has no %s:%s", p, key)
	}

	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" || strings.ContainsAny(s, "\r\n") {
		return "", mgmtenv.Refuse(r.code, "vault's %s:%s is not a one-line string", p, key)
	}

	return strings.TrimSpace(s), nil
}

// vaultInt returns data's whole number at key, which vault keeps as a
// string, or def when the key is unset.
func (r renderer) vaultInt(data map[string]any, p, key string, def int) (int, error) {
	v, ok := data[key]
	if !ok {
		return def, nil
	}

	n, ok := wholeNumber(v)
	if !ok {
		return 0, mgmtenv.Refuse(r.code, "vault's %s:%s is not a positive whole number", p, key)
	}

	return n, nil
}

// vaultBool returns data's bool at key, which vault keeps as a string, or
// def when the key is unset.
func (r renderer) vaultBool(data map[string]any, p, key string, def bool) (bool, error) {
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

	return false, mgmtenv.Refuse(r.code, "vault's %s:%s is not true or false", p, key)
}

// overrideString returns the override's string, or "" when it is unset.
func (r renderer) overrideString(key string) (string, error) {
	v, ok := r.in.Overrides[key]
	if !ok || v == nil {
		return "", nil
	}

	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" || strings.ContainsAny(s, "\r\n") {
		return "", mgmtenv.Refuse(r.code, "%s.%s in the bloc config is not a one-line string", r.overridesKey, key)
	}

	return strings.TrimSpace(s), nil
}

// overrideBool returns the override's true or false, and false when it is
// unset.
func (r renderer) overrideBool(key string) (bool, error) {
	v, ok := r.in.Overrides[key]
	if !ok || v == nil {
		return false, nil
	}

	b, ok := v.(bool)
	if !ok {
		return false, mgmtenv.Refuse(r.code, "%s.%s in the bloc config is not true or false", r.overridesKey, key)
	}

	return b, nil
}

// overrideInt returns the override's whole number, and whether it is set.
func (r renderer) overrideInt(key string) (int, bool, error) {
	v, ok := r.in.Overrides[key]
	if !ok || v == nil {
		return 0, false, nil
	}

	n, ok := wholeNumber(v)
	if !ok {
		return 0, false, mgmtenv.Refuse(r.code, "%s.%s in the bloc config is not a positive whole number", r.overridesKey, key)
	}

	return n, true, nil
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

// item is one key of an ordered YAML map.
func item(k string, v any) yaml.MapItem { return yaml.MapItem{Key: k, Value: v} }

// marshal encodes doc the way Genesis reads an env file: a document start,
// two-space indents, and indented sequences.
func marshal(doc yaml.MapSlice) ([]byte, error) {
	out, err := yaml.MarshalWithOptions(doc, yaml.Indent(envFileIndent), yaml.IndentSequence(true))
	if err != nil {
		return nil, fmt.Errorf("render the env file: %w", err)
	}

	if !bytes.HasPrefix(out, []byte("---\n")) {
		out = append([]byte("---\n"), out...)
	}

	return out, nil
}

// stemcellFile is the name the bosh-core stemcells are published under,
// which gives the version and the OS.
var stemcellFile = regexp.MustCompile(`/bosh-stemcell-([0-9]+(?:\.[0-9]+)*)-[a-z0-9-]+-(ubuntu-[a-z]+)\.tgz$`)

// Owns reports whether env is an environment of bloc's own planes: the mgmt
// env, the ocf env, or any env named under either. It drops every other
// bloc's envs, even one whose name starts with the bloc's own.
func Owns(bloc, env string) bool {
	for _, plane := range []string{bloc + MgmtSuffix, bloc + OCFSuffix} {
		if env == plane || strings.HasPrefix(env, plane+"-") {
			return true
		}
	}

	return false
}
