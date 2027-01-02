package jobexec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
)

// BlocDefinitionFormat is the format of a BlocDefinition.
const BlocDefinitionFormat = 1

// BlocDefinition is a bloc's definition as its config file and the loader's
// defaults give it, with no secret value in it. A secret field says only
// whether it is set.
type BlocDefinition struct {
	Format   int           `json:"format"`
	Bloc     string        `json:"bloc"`
	Valid    bool          `json:"valid"`
	Problems []BlocProblem `json:"problems"`
	Sections []BlocSection `json:"sections"`
}

// BlocSection is one section of the definition. Revision is a digest of the
// section's fields, which an edit of the section names so that it never
// writes over a change it did not see.
type BlocSection struct {
	ID       string      `json:"id"`
	Revision string      `json:"revision"`
	Fields   []BlocField `json:"fields"`
}

// BlocField is one value of a section: Value for a single value, List for
// several, and Present for a secret, whose value is never read out.
type BlocField struct {
	Key     string   `json:"key"`
	Value   string   `json:"value,omitempty"`
	List    []string `json:"list,omitempty"`
	Secret  bool     `json:"secret,omitempty"`
	Present bool     `json:"present,omitempty"`

	// Options is every value that the field takes, for a field that takes
	// one of a list.
	Options []string `json:"options,omitempty"`
}

// BlocProblem is one thing wrong with the definition. Section is empty when
// the whole file is at fault.
type BlocProblem struct {
	Section string `json:"section"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// The codes of a problem.
const (
	problemUnreadable   = "CONFIG_UNREADABLE"
	problemRefused      = "CONFIG_REFUSED"
	problemCIDR         = "CIDR_INVALID"
	problemRangeOutside = "RANGE_OUTSIDE_NETWORK"
	problemRangeOrder   = "RANGE_REVERSED"
	problemNoNodes      = "NODES_MISSING"
	problemNoEndpoint   = "API_ENDPOINT_MISSING"
	problemSubnet       = "SUBNET_OUTSIDE_NETWORK"
)

// maxProblemMessage bounds the loader's message that a problem repeats.
const maxProblemMessage = 300

// revisionLen is how many hex digits of the digest a revision holds.
const revisionLen = 16

// ReadBlocDefinition reads bloc's definition from configFile, or from the
// host's config file when configFile is empty, and checks it. A config the
// loader refuses gives a definition with Valid false and no sections. A
// bloc the file does not define, and a host with no config file, are errors.
func ReadBlocDefinition(configFile, bloc string) (BlocDefinition, error) {
	out := BlocDefinition{Format: BlocDefinitionFormat, Bloc: bloc, Problems: []BlocProblem{}, Sections: []BlocSection{}}

	load := func() (*config.Config, error) { return config.LoadWithParams("", bloc) }
	if configFile != "" {
		load = func() (*config.Config, error) { return config.LoadBlocFromFile(configFile, bloc) }
	}

	cfg, err := load()
	if err != nil {
		if errors.Is(err, config.ErrBlocNotDefined) || errors.Is(err, config.ErrNoConfigFile) || errors.Is(err, config.ErrNoBlocName) {
			return out, fmt.Errorf("read the bloc definition: %w", err)
		}

		out.Problems = append(out.Problems, loaderProblem(err))

		return out, nil
	}

	out.Sections = []BlocSection{
		providerSection(cfg), networkSection(cfg), zonesSection(cfg), bastionSection(cfg),
		ingressSection(cfg), domainsSection(cfg), artifactsSection(cfg), deploymentsSection(cfg),
	}
	out.Problems = append(out.Problems, checkBloc(cfg)...)
	out.Valid = len(out.Problems) == 0

	return out, nil
}

// loaderProblem is the problem of a config the loader refused. Only a
// validation refusal is repeated, because a parse error quotes the file's
// own lines, which may hold a secret.
func loaderProblem(err error) BlocProblem {
	const refused = "invalid configuration: "

	msg := err.Error()
	if i := strings.Index(msg, refused); i >= 0 {
		msg, _, _ = strings.Cut(msg[i+len(refused):], "\n")
		if len(msg) > maxProblemMessage {
			msg = msg[:maxProblemMessage]
		}

		return BlocProblem{Code: problemRefused, Message: msg}
	}

	return BlocProblem{
		Code:    problemUnreadable,
		Message: "ocfp cannot read this bloc from its config file. Check on the bastion that the file is valid YAML.",
	}
}

// checkBloc checks what the loader does not: that the network's addresses
// fit the network, and that a PVE bloc names its API and its nodes.
func checkBloc(cfg *config.Config) []BlocProblem {
	var out []BlocProblem

	add := func(section, code, format string, args ...any) {
		out = append(out, BlocProblem{Section: section, Code: code, Message: fmt.Sprintf(format, args...)})
	}

	if strings.EqualFold(cfg.Provider, "pve") {
		if cfg.APIEndpoint == "" {
			add("provider", problemNoEndpoint, "api_endpoint is not set, so ocfp cannot reach the provider")
		}

		if len(cfg.Nodes) == 0 {
			add("provider", problemNoNodes, "nodes lists no Proxmox node, so no availability zone can be made")
		}
	}

	if cfg.Network.CIDR == "" {
		return out
	}

	network, err := netip.ParsePrefix(cfg.Network.CIDR)
	if err != nil {
		add("network", problemCIDR, "network.cidr %q is not a network such as 10.0.0.0/16", cfg.Network.CIDR)

		return out
	}

	var ends []netip.Addr

	for _, end := range []struct{ name, value string }{
		{"availableIpStart", cfg.Network.AvailableIPStart},
		{"availableIpEnd", cfg.Network.AvailableIPEnd},
	} {
		if end.value == "" {
			continue
		}

		addr, err := netip.ParseAddr(end.value)

		switch {
		case err != nil:
			add("network", problemCIDR, "network.%s %q is not an address", end.name, end.value)
		case !network.Contains(addr):
			add("network", problemRangeOutside, "network.%s %s is outside %s", end.name, addr, network)
		default:
			ends = append(ends, addr)
		}
	}

	if len(ends) == 2 && ends[1].Less(ends[0]) {
		add("network", problemRangeOrder, "network.availableIpStart %s comes after availableIpEnd %s", ends[0], ends[1])
	}

	for _, s := range cfg.Network.Subnets {
		sub, err := netip.ParsePrefix(s.CIDR)
		if s.CIDR != "" && (err != nil || sub.Bits() < network.Bits() || !network.Contains(sub.Addr())) {
			add("network", problemSubnet, "subnet %q with %q does not fit inside %s", s.Name, s.CIDR, network)
		}
	}

	return out
}

// fields gathers a section's fields, leaving out what is not set.
type fields []BlocField

func (f *fields) value(key, v string) {
	if v != "" {
		*f = append(*f, BlocField{Key: key, Value: v})
	}
}

func (f *fields) number(key string, v int) {
	if v != 0 {
		f.value(key, strconv.Itoa(v))
	}
}

func (f *fields) flag(key string, v bool) { f.value(key, strconv.FormatBool(v)) }

func (f *fields) list(key string, v []string) {
	if len(v) > 0 {
		*f = append(*f, BlocField{Key: key, List: slices.Clone(v)})
	}
}

// secret records whether a secret is set. A secret that is not set is left
// out unless the section always asks for it.
func (f *fields) secret(key, v string, always bool) {
	if v != "" || always {
		*f = append(*f, BlocField{Key: key, Secret: true, Present: v != ""})
	}
}

func (f *fields) section(id string) BlocSection {
	held := []BlocField(*f)
	if held == nil {
		held = []BlocField{}
	}

	b, _ := json.Marshal(held) //nolint:errchkjson // strings and bools always encode
	sum := sha256.Sum256(b)

	return BlocSection{ID: id, Revision: hex.EncodeToString(sum[:])[:revisionLen], Fields: held}
}

// cleanURL drops the user, password, query, and fragment of a URL, any of
// which may hold a credential. An address with no scheme loses a
// user:password@ prefix.
func cleanURL(s string) string {
	if !strings.Contains(s, "://") {
		if user, rest, ok := strings.Cut(s, "@"); ok && strings.Contains(user, ":") {
			return rest
		}

		return s
	}

	u, err := url.Parse(s)
	if err != nil {
		return ""
	}

	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""

	return u.String()
}

func providerSection(cfg *config.Config) BlocSection {
	var f fields

	pve := strings.EqualFold(cfg.Provider, "pve")

	f.value("provider", cfg.Provider)
	f.value("region", cfg.Region)
	f.value("api_endpoint", cleanURL(cfg.APIEndpoint))
	f.value("cpi_host", cleanURL(cfg.CPIHost))
	f.value("project_id", cfg.ProjectID)
	f.value("username", cfg.Username)
	f.list("nodes", cfg.Nodes)

	if pve {
		f.flag("verify_ssl", cfg.VerifySSL)
		f.value("api_ca_file", cfg.APICAFile)
		f.flag("pin_az_nodes", cfg.PinAZNodesEnabled())
	}

	f.value("vm_storage", cfg.VMStorage)
	f.value("disk_storage", cfg.DiskStorage)
	f.value("disk_storage_type", cfg.DiskStorageType)
	f.value("stemcell_storage", cfg.StemcellStorage)
	f.value("iso_storage", cfg.IsoStorage)
	f.value("template_bridge", cfg.TemplateBridge)
	f.number("vmid_range_start", cfg.VmidRangeStart)
	f.number("vmid_range_end", cfg.VmidRangeEnd)
	f.value("secrets_backend", cfg.SecretsBackendName())
	f.secret("auth_token", cfg.AuthToken, pve)
	f.secret("token_secret", cfg.TokenSecret, pve)
	f.secret("password", cfg.Password, false)
	f.secret("client_secret", cfg.ClientSecret, false)
	f.secret("secret_access_key", cfg.SecretAccessKey, false)
	f.secret("service_account_json", cfg.ServiceAccountJSON, false)
	f.secret("service_account_token", cfg.ServiceAccountToken, false)
	f.secret("session_token", cfg.SessionToken, false)

	return f.section("provider")
}

func networkSection(cfg *config.Config) BlocSection {
	var f fields

	n := cfg.Network
	f.value("cidr", n.CIDR)
	f.value("available_ip_start", n.AvailableIPStart)
	f.value("available_ip_end", n.AvailableIPEnd)
	f.list("dns", n.DNS)

	if len(n.DNS) == 0 {
		f.list("dns", cfg.DNS)
	}

	f.value("strategy", n.Strategy)
	f.value("subnet_strategy", n.SubnetStrategy)
	f.value("cloud_egress", n.CloudEgress)

	subnets := make([]string, 0, len(n.Subnets))
	for _, s := range n.Subnets {
		subnets = append(subnets, strings.Join(nonEmpty(s.Name, s.CIDR, s.AvailabilityZone), " "))
	}

	f.list("subnets", subnets)
	f.list("egress_ranges", cfg.EgressRanges)
	f.value("cf_cloud_config_cidr", cfg.CFCloudConfigCIDR)

	return f.section("network")
}

func nonEmpty(v ...string) []string {
	return slices.DeleteFunc(v, func(s string) bool { return s == "" })
}

func zonesSection(cfg *config.Config) BlocSection {
	var f fields

	zones := make([]string, 0, len(cfg.AZs))
	for _, name := range slices.Sorted(maps.Keys(cfg.AZs)) {
		if zone := cfg.AZs[name].Zone; zone != "" {
			zones = append(zones, name+"="+zone)
		} else {
			zones = append(zones, name)
		}
	}

	f.list("azs", zones)

	return f.section("zones")
}

func bastionSection(cfg *config.Config) BlocSection {
	var f fields

	b := cfg.Bastion
	if strings.EqualFold(cfg.Provider, "pve") {
		// The field is there unset too, so that one can be chosen.
		f = append(f, BlocField{Key: "flavor", Value: b.Flavor, Options: pve.FlavorNames()})
	} else {
		f.value("flavor", b.Flavor)
	}

	f.value("instance_type", b.InstanceType)
	f.value("image", b.Image)
	f.value("os", b.OS)
	f.value("os_version", b.OSVersion)
	f.value("ssh_user", b.SSHUser)
	f.number("root_disk_size", b.RootDiskSize)
	f.value("bastion_ip", cfg.BastionIP)

	return f.section("bastion")
}

func ingressSection(cfg *config.Config) BlocSection {
	var f fields

	f.value("provider", config.ResolveIngressProvider(cfg))

	if cf := cfg.Cloudflare; cf != nil {
		f.flag("cloudflare_enabled", config.CloudflareEnabled(cf))
		f.value("zone", cf.Zone)
		f.value("tunnel_name", cf.TunnelName)
		f.value("origin", cleanURL(cf.Origin))
		f.value("apps_domain", cf.AppsDomain)
		f.value("system_domain", cf.SystemDomain)
		f.value("api_token_vault_path", cf.APITokenVaultPath)
		f.secret("api_token", cf.APIToken, false)
	}

	if ts := cfg.Tailscale; ts != nil {
		f.flag("tailscale_enabled", config.TailscaleEnabled(ts))
		f.value("tailscale_hostname", ts.Hostname)
		f.value("auth_key_vault_path", ts.AuthKeyVaultPath)
		f.secret("auth_key", ts.AuthKey, false)
	}

	f.list("allowed_ingress_ips", cfg.AllowedIngressIPs)

	return f.section("ingress")
}

func domainsSection(cfg *config.Config) BlocSection {
	var f fields

	pairs := func(m map[string]string) []string {
		out := make([]string, 0, len(m))
		for _, k := range slices.Sorted(maps.Keys(m)) {
			out = append(out, k+"="+m[k])
		}

		return out
	}

	if q := cfg.FQDNs; q != nil {
		f.value("base", q.Base)
		f.list("mgmt", pairs(q.Mgmt))
		f.list("ocf", pairs(q.OCF))
	}

	return f.section("domains")
}

func artifactsSection(cfg *config.Config) BlocSection {
	var f fields

	a := cfg.Artifacts
	f.flag("enabled", a.Enabled)

	if a.Enabled {
		f.value("flavor", a.Flavor)
		f.value("template", a.Template)
		f.number("cpu", a.CPU)
		f.number("memory_mib", a.MemoryMiB)
		f.number("disk_size_gib", a.Data.DiskSizeGiB)
		f.value("storage_pool", a.Data.StoragePool)
		f.value("tls_mode", a.TLS.Mode)
	}

	return f.section("artifacts")
}

func deploymentsSection(cfg *config.Config) BlocSection {
	var f fields

	if d := cfg.Deployments; d != nil {
		f.value("url", cleanURL(d.URL))

		entries := make([]string, 0, len(d.Entries))
		for _, name := range d.Configured() {
			entries = append(entries, name+"="+d.ModeFor(name))
		}

		slices.Sort(entries)
		f.list("entries", entries)
	}

	return f.section("deployments")
}
