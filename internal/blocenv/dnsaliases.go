package blocenv

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// The bloc's DNS on a director. The bloc's resolver does not name the bloc's
// own domains, or names them as a public wildcard that leads off the bloc,
// so a VM that calls CF or a service UI by its name needs the director's
// bosh-dns to answer for it. A runtime config of the director holds bosh-dns
// aliases that send each domain to the instances that serve it, which bosh
// applies to every deployment of the director when it next deploys.
const (
	// DNSAliasesConfig names the runtime config that holds the aliases.
	DNSAliasesConfig = "ocfp-dns-aliases"

	// dnsAliasDomain is the domain of a director's bosh-dns names.
	dnsAliasDomain = "bosh"
)

// ocfDNSAliasKeys are the keys of the ocf fqdns whose domains the OCF
// director aliases to CF's HAProxy, in the order the aliases list them.
var ocfDNSAliasKeys = []string{"system", "apps"} //nolint:gochecknoglobals // a fixed list

// ocfDNSAliasBroker is the key of the ocf fqdns whose host CF's API reaches
// the Blacksmith broker by, through the route CF's HAProxy serves. Without an
// ingress provider it lies straight under the bloc's base domain, which no
// key of ocfDNSAliasKeys covers.
const ocfDNSAliasBroker = "blacksmith"

// dnsAliasForms are the forms each domain is aliased in. bosh-dns reads a
// `_.` in front of an alias as any one label, so `_.<domain>` answers for
// `api.<domain>` and the empty form for the domain itself. bosh-dns has no
// alias that answers for two labels or more, so a name such as
// `a.b.<domain>` is not aliased and the bloc's resolver answers for it.
var dnsAliasForms = []string{"_.", ""} //nolint:gochecknoglobals // a fixed list

// dnsName matches a domain that an alias may name: lowercase labels of
// letters, digits, and inner hyphens, two or more of them.
var dnsName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// DNSAliasTarget is the instance group whose instances answer an alias, on
// a network of its deployment.
type DNSAliasTarget struct {
	Deployment, InstanceGroup, Network string
}

// RenderedDNSAliases is a director's runtime config of bosh-dns aliases.
type RenderedDNSAliases struct {
	// Name is the runtime config's name, and Body its content, which the
	// apply compares with the director's copy.
	Name string
	Body []byte

	// Release is the release of the config's job, which the director must
	// hold before it deploys anything.
	Release DNSAliasesRelease

	// Domains are the aliased domains, in the order the aliases list them.
	Domains []string
}

// ocfHAProxy is CF's HAProxy on the OCF director of the env, on the network
// that the cf kit's ocfp feature names params.cf_edge_network, which the
// kit's cloud config hook names <env>.cf.net-ocf.
func ocfHAProxy(env string) DNSAliasTarget {
	return DNSAliasTarget{Deployment: env + CFDeploymentSuffix, InstanceGroup: "haproxy", Network: env + ".cf.net-ocf"}
}

// RenderOCFDNSAliases renders the OCF director's runtime config, which
// aliases the bloc's system and apps domains to CF's HAProxy, and the
// Blacksmith broker's host when it lies under neither. A domain that vault
// lacks, or holds in a form no alias can name, is a refusal with code. A
// vault that names no broker host is none, since CF deploys without one.
func RenderOCFDNSAliases(in Inputs, code string) (RenderedDNSAliases, error) {
	r := renderer{in: in, code: code}

	// The config belongs to no kit, so only the bloc's name is checked.
	if !enroll.ValidBloc(in.Bloc) {
		return RenderedDNSAliases{}, mgmtenv.Refuse(code, "the bloc name this host serves is not a valid bloc name")
	}

	fqdnsPath := path.Join(r.scope(vault.OCFEnvType), "fqdns")

	fqdns, err := r.read(fqdnsPath)
	if err != nil {
		return RenderedDNSAliases{}, err
	}

	return r.ocfDNSAliases(fqdns, fqdnsPath)
}

// ocfDNSAliases renders the OCF director's runtime config from the ocf
// fqdns that vault holds at fqdnsPath.
func (r renderer) ocfDNSAliases(fqdns map[string]any, fqdnsPath string) (RenderedDNSAliases, error) {
	domains := make([]string, 0, len(ocfDNSAliasKeys)*len(dnsAliasForms))

	for _, key := range ocfDNSAliasKeys {
		domain, err := r.requiredString(fqdns, fqdnsPath, key)
		if err != nil {
			return RenderedDNSAliases{}, err
		}

		if !dnsName.MatchString(domain) {
			return RenderedDNSAliases{}, r.badDNSName(fqdnsPath, key)
		}

		for _, form := range dnsAliasForms {
			domains = append(domains, form+domain)
		}
	}

	if _, ok := fqdns[ocfDNSAliasBroker]; ok {
		host, err := r.requiredString(fqdns, fqdnsPath, ocfDNSAliasBroker)
		if err != nil {
			return RenderedDNSAliases{}, err
		}

		if !dnsName.MatchString(host) {
			return RenderedDNSAliases{}, r.badDNSName(fqdnsPath, ocfDNSAliasBroker)
		}

		if _, parent, _ := strings.Cut(host, "."); !slices.Contains(domains, host) && !slices.Contains(domains, "_."+parent) {
			domains = append(domains, host)
		}
	}

	return renderDNSAliases(domains, ocfHAProxy(r.in.Bloc+OCFSuffix))
}

// badDNSName refuses a domain of the ocf fqdns that no alias can name.
func (r renderer) badDNSName(fqdnsPath, key string) error {
	return mgmtenv.Refuse(r.code, "vault holds %s:%s in a form that no bosh-dns alias can name; it must be a lowercase domain of two or more labels", fqdnsPath, key)
}

// renderDNSAliases renders a runtime config that aliases each domain to
// target on every deployment of the director.
func renderDNSAliases(domains []string, target DNSAliasTarget) (RenderedDNSAliases, error) {
	rel, err := dnsAliasesRelease()
	if err != nil {
		return RenderedDNSAliases{}, err
	}

	aliases := make(yaml.MapSlice, 0, len(domains))
	for _, d := range domains {
		aliases = append(aliases, item(d, []string{target.name()}))
	}

	body, err := marshal(yaml.MapSlice{
		item("releases", []yaml.MapSlice{{
			item("name", rel.Name),
			item("version", rel.Version),
		}}),
		item("addons", []yaml.MapSlice{{
			item("name", DNSAliasesConfig),
			item("jobs", []yaml.MapSlice{{
				item("name", dnsAliasesJob),
				item("release", rel.Name),
				item("properties", yaml.MapSlice{item("aliases", aliases)}),
			}}),
		}}),
	})
	if err != nil {
		return RenderedDNSAliases{}, err
	}

	return RenderedDNSAliases{Name: DNSAliasesConfig, Body: body, Release: rel, Domains: domains}, nil
}

// name is the bosh-dns name of every healthy instance of target, which
// bosh-dns reads as the query q-s0.
func (t DNSAliasTarget) name() string {
	return strings.Join([]string{"*", dnsAliasLabel(t.InstanceGroup), dnsAliasLabel(t.Network), dnsAliasLabel(t.Deployment), dnsAliasDomain}, ".")
}

// dnsAliasLabel is name in the form bosh-dns answers for, as the director
// writes it: lowercase, an underscore as a hyphen, and every character but a
// letter, a digit, or a hyphen dropped.
func dnsAliasLabel(name string) string {
	return dnsLabelDrop.ReplaceAllString(strings.ReplaceAll(strings.ToLower(name), "_", "-"), "")
}

// dnsLabelDrop matches what dnsAliasLabel drops.
var dnsLabelDrop = regexp.MustCompile(`[^a-z0-9-]`)
