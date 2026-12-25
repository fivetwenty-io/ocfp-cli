package jobexec

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// editKind is how a field's value is written in the config file.
type editKind int

const (
	editText editKind = iota
	editFlag
	editNumber
	editList

	// editPairs is a mapping. A patch names only the entries that change,
	// as name=value, and name= removes the entry.
	editPairs

	// editModes is the modes of the deployments, as name=mode. A patch names
	// only those that change, and none is removed.
	editModes
)

// editField is a field that bloc-config.set edits: where it sits in the
// bloc's config, how it is written, and what it may hold. An empty value
// clears a text, a number, or a list, and check never sees one.
type editField struct {
	path  []string
	kind  editKind
	check func(v string) error
}

// editSections is every field that bloc-config.set edits, by the section and
// the key that the bloc definition shows it under. Nothing else is edited.
// Credentials and the vault paths that name them, the network's addresses,
// the endpoints of the provider, the deployments repository, the bastion's
// image, and the zones are all left out on purpose. The provider's placement
// fields are placementFields, which bloc-config.set-access edits.
//
//nolint:gochecknoglobals // a constant table
var editSections = map[string]map[string]editField{
	"bastion": {
		"flavor": {[]string{"bastion", "flavor"}, editText, checkFlavor},
	},
	sectionDeployments: {
		"entries": {[]string{sectionDeployments}, editModes, oneOf(config.DeploymentModeDev, config.DeploymentModeRelease)},
	},
	"network": {
		"dns": {[]string{"network", "dns"}, editList, checkAddr},
	},
	"ingress": {
		"provider":           {[]string{"ingress", "provider"}, editText, oneOf(config.IngressProviderCloudflared, config.IngressProviderTailscale)},
		"cloudflare_enabled": {[]string{"cloudflare", "enabled"}, editFlag, nil},
		"zone":               {[]string{"cloudflare", "zone"}, editText, checkDomain},
		"tunnel_name":        {[]string{"cloudflare", "tunnel_name"}, editText, checkName},
		"origin":             {[]string{"cloudflare", "origin"}, editText, checkOrigin},
		"apps_domain":        {[]string{"cloudflare", "apps_domain"}, editText, checkDomain},
		"system_domain":      {[]string{"cloudflare", "system_domain"}, editText, checkDomain},
		"tailscale_enabled":  {[]string{"tailscale", "enabled"}, editFlag, nil},
		"tailscale_hostname": {[]string{"tailscale", "hostname"}, editText, checkName},
	},
	"domains": {
		"base": {[]string{"fqdns", "base"}, editText, checkDomain},
		"mgmt": {[]string{"fqdns", "mgmt"}, editPairs, checkDomain},
		"ocf":  {[]string{"fqdns", "ocf"}, editPairs, checkDomain},
	},
	"artifacts": {
		"enabled":       {[]string{"artifacts", "enabled"}, editFlag, nil},
		"flavor":        {[]string{"artifacts", "flavor"}, editText, checkName},
		"template":      {[]string{"artifacts", "template"}, editText, checkName},
		"cpu":           {[]string{"artifacts", "cpu"}, editNumber, nil},
		"memory_mib":    {[]string{"artifacts", "memory_mib"}, editNumber, nil},
		"disk_size_gib": {[]string{"artifacts", "data", "disk_size_gib"}, editNumber, nil},
		"storage_pool":  {[]string{"artifacts", "data", "storage_pool"}, editText, checkName},
		"tls_mode":      {[]string{"artifacts", "tls", "mode"}, editText, oneOf(config.ArtifactsTLSModeInternalCA, config.ArtifactsTLSModeSelfSigned, config.ArtifactsTLSModeDisabled)},
	},
}

// accessField is a field that says which addresses may reach the bloc, or
// which it reaches the world from. Only bloc-config.set-access edits one.
type accessField struct {
	section string
	path    []string
	check   func(ranges []string) error
}

// accessFields is every field that bloc-config.set-access edits.
//
//nolint:gochecknoglobals // a constant table
var accessFields = map[string]accessField{
	"allowed_ingress_ips": {"ingress", []string{"allowed_ingress_ips"}, checkIngressRanges},
	"egress_ranges": {"network", []string{"egress_ranges"}, func(ranges []string) error {
		_, err := config.ParseEgressRanges(ranges)

		return err //nolint:wrapcheck // the caller names the field
	}},
}

// maxEditNumber bounds a number, which counts CPUs, MiB, or GiB.
const maxEditNumber = 10_000_000

// maxEditEntries bounds the entries of a list.
const maxEditEntries = 64

// editName is a flavor, an image, a pool, a tunnel, or a host's name.
var editName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`) //nolint:gochecknoglobals // a compiled constant

var (
	errNotAddr    = errors.New("is not an IP address")
	errNotDomain  = errors.New("is not a domain name in lowercase")
	errNotName    = errors.New("is not a name of letters, digits, dots, hyphens, and underscores")
	errNotOrigin  = errors.New("is not an http or https address without a user, a path, or a query")
	errNotFlag    = errors.New("is neither true nor false")
	errNotNumber  = errors.New("is not a whole number above zero")
	errNotPair    = errors.New("is not a name=domain entry")
	errNotOne     = errors.New("takes one value, not a list")
	errNotList    = errors.New("takes a list")
	errTooMany    = fmt.Errorf("holds more than %d entries", maxEditEntries)
	errRepeated   = errors.New("names an entry twice")
	errNotRange   = errors.New("is not an IPv4 address, or a range such as 203.0.113.0/24")
	errRangeBits  = errors.New("has address bits set past its prefix length")
	errIPv6Prefix = errors.New("is an IPv6 address without a prefix length such as /128")
)

func checkAddr(v string) error {
	if a, err := netip.ParseAddr(v); err != nil || a.Zone() != "" {
		return errNotAddr
	}

	return nil
}

func checkDomain(v string) error {
	if config.ValidateFQDNBase(v) != nil {
		return errNotDomain
	}

	return nil
}

func checkName(v string) error {
	if !editName.MatchString(v) {
		return errNotName
	}

	return nil
}

// checkOrigin refuses an origin that could hold a credential.
func checkOrigin(v string) error {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return errNotOrigin
	}

	return nil
}

func oneOf(want ...string) func(string) error {
	return func(v string) error {
		if !slices.Contains(want, v) {
			return fmt.Errorf("is not one of %s", strings.Join(want, ", ")) //nolint:err113 // the reason of a refusal
		}

		return nil
	}
}

// checkIngressRanges checks the ranges that may reach the bastion. The range
// of every address is allowed, because the requester is warned about it. A
// bare IPv6 address is refused, because bootstrap would read it as a /32.
func checkIngressRanges(ranges []string) error {
	for i, r := range ranges {
		if a, err := netip.ParseAddr(r); err == nil {
			if !a.Is4() {
				return fmt.Errorf("entry %d %w", i+1, errIPv6Prefix)
			}

			continue
		}

		p, err := netip.ParsePrefix(r)
		if err != nil {
			return fmt.Errorf("entry %d %w", i+1, errNotRange)
		}

		if p.Masked() != p {
			return fmt.Errorf("entry %d %w", i+1, errRangeBits)
		}
	}

	return nil
}

// checkEntries refuses a list that is too long or names an entry twice.
func checkEntries(list []string) error {
	if len(list) > maxEditEntries {
		return errTooMany
	}

	sorted := slices.Sorted(slices.Values(list))
	if len(slices.Compact(sorted)) != len(list) {
		return errRepeated
	}

	return nil
}

// edits is the config edits that set the field to v, which a patch gives as
// one value or a list.
func (f editField) edits(v patchValue) ([]config.BlocEdit, error) {
	wantList := f.kind == editList || f.kind == editPairs || f.kind == editModes
	if v.isList != wantList {
		if wantList {
			return nil, errNotList
		}

		return nil, errNotOne
	}

	one := func(value any) []config.BlocEdit {
		return []config.BlocEdit{{Path: f.path, Value: value, Remove: false}}
	}

	switch f.kind {
	case editFlag:
		if v.one != "true" && v.one != "false" {
			return nil, errNotFlag
		}

		return one(v.one == "true"), nil
	case editNumber:
		n, err := editNumberOf(v.one)

		return one(n), err
	case editList:
		return one(append([]string{}, v.list...)), f.checkList(v.list)
	case editPairs:
		return f.pairs(v.list)
	case editModes:
		out, err := f.pairs(v.list)
		if err == nil && slices.ContainsFunc(out, func(e config.BlocEdit) bool { return e.Remove }) {
			err = errNoMode
		}

		return out, err
	case editText:
	}

	if v.one != "" {
		err := f.check(v.one)
		if err != nil {
			return nil, err
		}
	}

	return one(v.one), nil
}

// editNumberOf reads a number of a patch. An empty one is zero, which the
// config reads as not set.
func editNumberOf(v string) (int, error) {
	if v == "" {
		return 0, nil
	}

	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxEditNumber || strconv.Itoa(n) != v {
		return 0, errNotNumber
	}

	return n, nil
}

// checkList checks a list and each of its entries.
func (f editField) checkList(list []string) error {
	for i, e := range list {
		err := f.check(e)
		if err != nil {
			return fmt.Errorf("entry %d %w", i+1, err)
		}
	}

	return checkEntries(list)
}

// pairs is the edits of a mapping's entries.
func (f editField) pairs(list []string) ([]config.BlocEdit, error) {
	names := make([]string, 0, len(list))
	out := make([]config.BlocEdit, 0, len(list))

	for i, e := range list {
		name, value, ok := strings.Cut(e, "=")
		if !ok || !pairName.MatchString(name) {
			return nil, fmt.Errorf("entry %d %w", i+1, errNotPair)
		}

		if value != "" {
			err := f.check(value)
			if err != nil {
				return nil, fmt.Errorf("entry %d %w", i+1, err)
			}
		}

		names = append(names, name)
		out = append(out, config.BlocEdit{Path: append(slices.Clone(f.path), name), Value: value, Remove: value == ""})
	}

	return out, checkEntries(names)
}

// pairName is the name of a mapping's entry, such as shield.
var pairName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,63}$`) //nolint:gochecknoglobals // a compiled constant

// shows reports whether field, as the definition shows it after the edit,
// holds what v asked for. A cleared value takes the loader's default, so it
// is never compared.
func (f editField) shows(field BlocField, v patchValue) bool {
	switch f.kind {
	case editPairs, editModes:
		for _, e := range v.list {
			name, value, _ := strings.Cut(e, "=")
			if value != "" && !slices.Contains(field.List, e) {
				return false
			}

			if value == "" && slices.ContainsFunc(field.List, func(h string) bool { return strings.HasPrefix(h, name+"=") }) {
				return false
			}
		}

		return true
	case editList:
		return len(v.list) == 0 || slices.Equal(field.List, v.list)
	case editText, editFlag, editNumber:
	}

	return v.one == "" || field.Value == v.one
}
