package blocenv

import (
	"path"
	"regexp"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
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

	// The release of the bosh-dns-aliases job, which writes the aliases
	// where bosh-dns reads them. It is the release and version that
	// cf-deployment pins, since CF's own aliases addon uses it and a
	// director holds one version of a release to share between them.
	dnsAliasesRelease = "bosh-dns-aliases"
	dnsAliasesVersion = "0.0.5"
	dnsAliasesURL     = "https://bosh.io/d/github.com/cloudfoundry/bosh-dns-aliases-release?v=" + dnsAliasesVersion
	dnsAliasesSHA1    = "sha256:a140a3e0aef083c1b356970ddd27fe6a84d7d9272a4dded7c3cb4e55d0e4247e"

	// cfAliasesAddon names cf-deployment's addon and job of the
	// bosh-dns-aliases release, which the CF env appends to.
	cfAliasesAddon = "bosh-dns-aliases"
)

// ocfDNSAliasKeys are the keys of the ocf fqdns whose domains the OCF
// director aliases to CF's HAProxy, in the order the aliases list them.
var ocfDNSAliasKeys = []string{"system", "apps"} //nolint:gochecknoglobals // a fixed list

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
// aliases the bloc's system and apps domains to CF's HAProxy. A domain that
// vault lacks, or holds in a form no alias can name, is a refusal with code.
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
			return RenderedDNSAliases{}, mgmtenv.Refuse(r.code, "vault holds %s:%s in a form that no bosh-dns alias can name; it must be a lowercase domain of two or more labels", fqdnsPath, key)
		}

		for _, form := range dnsAliasForms {
			domains = append(domains, form+domain)
		}
	}

	env := r.in.Bloc + OCFSuffix

	return renderDNSAliases(domains, ocfHAProxy(env), []string{env + CFDeploymentSuffix})
}

// renderDNSAliases renders a runtime config that aliases each domain to
// target on every deployment of the director but the excluded ones, which
// carry the same aliases in their own manifests.
func renderDNSAliases(domains []string, target DNSAliasTarget, excluded []string) (RenderedDNSAliases, error) {
	addon := yaml.MapSlice{item("name", DNSAliasesConfig)}
	if len(excluded) > 0 {
		addon = append(addon, item("exclude", yaml.MapSlice{item("deployments", excluded)}))
	}

	addon = append(addon, item("jobs", []yaml.MapSlice{{
		item("name", cfAliasesAddon),
		item("release", dnsAliasesRelease),
		item("properties", yaml.MapSlice{item("aliases", dnsAliasList(domains, target))}),
	}}))

	body, err := marshal(yaml.MapSlice{
		item("releases", []yaml.MapSlice{{
			item("name", dnsAliasesRelease),
			item("version", dnsAliasesVersion),
			item("url", dnsAliasesURL),
			item("sha1", dnsAliasesSHA1),
		}}),
		item("addons", []yaml.MapSlice{addon}),
	})
	if err != nil {
		return RenderedDNSAliases{}, err
	}

	return RenderedDNSAliases{Name: DNSAliasesConfig, Body: body, Domains: domains}, nil
}

// dnsAliasList is the aliases property that sends each domain to every
// healthy instance of target.
func dnsAliasList(domains []string, target DNSAliasTarget) []any {
	list := make([]any, 0, len(domains))

	for _, d := range domains {
		list = append(list, yaml.MapSlice{
			item("domain", d),
			item("targets", []yaml.MapSlice{{
				item("deployment", target.Deployment),
				item("domain", "bosh"),
				item("instance_group", target.InstanceGroup),
				item("network", target.Network),
				item("query", "*"),
			}}),
		})
	}

	return list
}

// cfDNSAliasMeta is the CF env's vault lookup of each aliased domain, under
// meta.ocfp.dns_aliases, which its aliases name.
func cfDNSAliasMeta() yaml.MapSlice {
	lookups := make(yaml.MapSlice, 0, len(ocfDNSAliasKeys))
	for _, key := range ocfDNSAliasKeys {
		lookups = append(lookups, item(key, `(( vault meta.ocfp.vault.config "/fqdns:`+key+`" ))`))
	}

	return lookups
}

// cfDNSAliasesAddon appends the OCF director's aliases to cf-deployment's
// own aliases addon, since the runtime config leaves CF out: the director
// refuses a second bosh-dns-aliases job on an instance group that already
// has one. Each domain is the env's vault lookup, in the forms and order of
// the runtime config, so the two alias the same domains.
func cfDNSAliasesAddon(env string) yaml.MapSlice {
	exprs := make([]string, 0, len(ocfDNSAliasKeys)*len(dnsAliasForms))

	for _, key := range ocfDNSAliasKeys {
		ref := "meta.ocfp.dns_aliases." + key

		for _, form := range dnsAliasForms {
			if form == "" {
				exprs = append(exprs, "(( grab "+ref+" ))")
			} else {
				exprs = append(exprs, `(( concat "`+form+`" `+ref+" ))")
			}
		}
	}

	return yaml.MapSlice{
		item("name", cfAliasesAddon),
		item("jobs", []yaml.MapSlice{{
			item("name", cfAliasesAddon),
			item("properties", yaml.MapSlice{
				item("aliases", append([]any{"(( append ))"}, dnsAliasList(exprs, ocfHAProxy(env))...)),
			}),
		}}),
	}
}
