// Package guests reads the guests of one bloc from Proxmox VE, and what
// Proxmox VE did to them lately.
//
// One cluster can hold the guests of other blocs and of other
// organizations, and the bloc's token may see them all. The package answers
// a guest only when it can prove that the guest is the bloc's own. It counts
// the guests that bear the bloc's marks without proof, and it says nothing
// of any other. It only reads.
package guests

import (
	"slices"
	"strings"

	cpipve "github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
)

// Kind is what a guest is to its bloc.
type Kind string

// The kinds of a guest that the bloc owns.
const (
	// KindBosh is a VM that one of the bloc's directors made.
	KindBosh Kind = "bosh"
	// KindDirector is the VM of a director that create-env made.
	KindDirector Kind = "director"
	// KindParker holds the disks that a director keeps without a VM.
	KindParker Kind = "parker"
	// KindHolder keeps the disks that teardown left, while the VM that had
	// them is gone. ocfp made it, and it never runs.
	KindHolder Kind = "holder"
	// KindStemcell is a template that one of the bloc's directors uses. The
	// directors of other blocs may use it too.
	KindStemcell Kind = "stemcell"
	// KindBastion and KindArtifacts are the VMs that ocfp made.
	KindBastion   Kind = "bastion"
	KindArtifacts Kind = "artifacts"
)

// The types of a guest in the cluster's list.
const (
	typeQEMU = "qemu"
	typeLXC  = "lxc"
)

// The tags that say whose a guest is. The CPI writes them, apart from
// tagBloc, which ocfp writes. Each ends in a value, apart from tagParker.
const (
	tagOwner      = "bosh-owner--"
	tagDirector   = "director--"
	tagDeployment = "deployment--"
	tagParker     = "bosh-parker"
	tagBloc       = "bloc--"
)

// The roles that ocfp writes in a tag of the VMs it makes.
const roleArtifacts = "artifacts"

// Director is a director of the bloc and a UUID that marks its VMs.
type Director struct {
	Name string
	UUID string
}

// Identity is what marks a guest as the bloc's. A part that is empty proves
// nothing.
type Identity struct {
	// Bloc is the bloc's name.
	Bloc string

	// Directors are the bloc's directors with the UUID each gives itself,
	// which marks the VMs it makes.
	Directors []Director

	// CreateEnv are the bloc's directors that create-env made, with the ID
	// of the create-env state, which marks the director's own VM.
	CreateEnv []Director

	// MACs are the addresses of this host's network cards. They tell the
	// bastion of this bloc from that of another bloc with the same name.
	MACs []string

	// Unread names the directors whose mark is not known. Their guests are
	// not proved, so an answer names these directors.
	Unread []string
}

// resource is one guest in the cluster's list. A number that the list
// leaves out is nil.
type resource struct {
	Type     string   `json:"type"`
	VMID     int      `json:"vmid"`
	Name     string   `json:"name"`
	Node     string   `json:"node"`
	Status   string   `json:"status"`
	Tags     string   `json:"tags"`
	Lock     string   `json:"lock"`
	Template int      `json:"template"`
	CPU      *float64 `json:"cpu"`
	MaxCPU   *float64 `json:"maxcpu"`
	Mem      *int64   `json:"mem"`
	MaxMem   *int64   `json:"maxmem"`
	Uptime   *int64   `json:"uptime"`
}

// verdict is whose a guest is. The zero value is a guest of somebody else.
type verdict struct {
	kind     Kind
	director string
	unclear  bool
}

// judge tells the bloc's guests from others.
type judge struct {
	directors map[string]string // UUID to name
	createEnv map[string]string
	names     []string // the directors' names, as the CPI writes them
	deployed  []string // how a deployment tag of the bloc starts
	bloc      string   // the bloc's tag
	blocName  string
	managed   string
	artifacts string
	macs      []string
}

func newJudge(id Identity) judge {
	j := judge{
		directors: byUUID(id.Directors),
		createEnv: byUUID(id.CreateEnv),
		managed:   cpipve.FormatTag("managed-by", "ocfp"),
		artifacts: cpipve.FormatTag("ocfp:role", roleArtifacts),
	}

	for _, d := range slices.Concat(id.Directors, id.CreateEnv) {
		if d.Name != "" {
			j.names = append(j.names, tagDirector+cpiValue(d.Name))
		}
	}

	if id.Bloc != "" {
		j.blocName = id.Bloc
		j.bloc = cpipve.FormatTag("bloc", id.Bloc)

		for _, plane := range []string{"-mgmt-", "-ocf-"} {
			j.deployed = append(j.deployed, tagDeployment+cpiValue(id.Bloc)+plane)
		}
	}

	for _, m := range id.MACs {
		if m != "" {
			j.macs = append(j.macs, strings.ToLower(m))
		}
	}

	return j
}

// byUUID maps the UUID of each director, as a tag holds it, to its name.
func byUUID(ds []Director) map[string]string {
	out := map[string]string{}

	for _, d := range ds {
		if v := cpiValue(d.UUID); v != "" {
			out[v] = d.Name
		}
	}

	return out
}

// cpiValue is s as the CPI writes it in a tag and Proxmox VE stores it.
func cpiValue(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		default:
			return '-'
		}
	}, strings.ToLower(s))

	return strings.Trim(s, "-")
}

// splitTags is a guest's tags, in lower case.
func splitTags(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r == ';' || r == ',' || r == ' ' })
}

// values is what follows prefix in each of tags, each value once.
func values(tags []string, prefix string) []string {
	var out []string

	for _, t := range tags {
		if v, ok := strings.CutPrefix(t, prefix); ok && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}

	return out
}

// all judges every guest of a cluster, and leaves out those of somebody
// else. cards gives the addresses of a
// guest's network cards, and is asked only for a VM with the bloc's own tag.
func (j judge) all(rows []resource, cards func(resource) []string) map[int]verdict {
	out := map[int]verdict{}

	var hosts []resource

	for _, r := range rows {
		v, host := j.one(r)
		if host {
			hosts = append(hosts, r)
		}

		if v != (verdict{}) {
			out[r.VMID] = v
		}
	}

	j.hosts(hosts, cards, out)

	return out
}

// marks are the tags of a guest that say whose it is.
type marks struct {
	tags      []string
	owners    []string // the UUIDs in its owner tags
	directors []string // the UUIDs or names in its director tags
	blocs     []string
}

func marksOf(r resource) marks {
	tags := splitTags(r.Tags)

	return marks{
		tags:      tags,
		owners:    values(tags, tagOwner),
		directors: values(tags, tagDirector),
		blocs:     values(tags, tagBloc),
	}
}

// one judges a guest by its tags alone. The second result says that the
// guest has the tags of a VM that ocfp made for a bloc of this name, which
// hosts judges further.
func (j judge) one(r resource) (verdict, bool) {
	m := marksOf(r)

	// Neither a director nor ocfp makes a container.
	if r.Type == typeQEMU {
		if j.holds(r, m) {
			return verdict{kind: KindHolder}, false
		}

		if j.made(r, m) {
			return verdict{}, true
		}

		if v := j.proved(r, m); v.kind != "" {
			return v, false
		}
	}

	return verdict{unclear: j.claimed(m) || j.blocName != "" && cpipve.ClaimsToKeep(r.Name, m.tags, j.blocName)}, false
}

// holds reports whether the guest is the bloc's disk holder, by its name and
// both of its tags, with no other mark of an owner.
func (j judge) holds(r resource, m marks) bool {
	return r.Template == 0 && !slices.Contains(m.tags, tagParker) && len(m.owners) == 0 && len(m.blocs) == 0 &&
		len(m.directors) == 0 &&
		cpipve.HolderProved(r.Name, m.tags, j.blocName)
}

// made reports whether the guest has the tags of a VM that ocfp made for a
// bloc of this name, and no other mark of an owner.
func (j judge) made(r resource, m marks) bool {
	return r.Template == 0 && !slices.Contains(m.tags, tagParker) && len(m.owners) == 0 &&
		len(m.blocs) == 1 && j.ours(m) && slices.Contains(m.tags, j.managed)
}

// proved is the verdict on a guest whose tags prove that it belongs to one
// of the bloc's directors, and nothing else claims it. Any other guest gets
// the zero verdict.
func (j judge) proved(r resource, m marks) verdict {
	if len(m.blocs) > 0 {
		return verdict{}
	}

	template, parker := r.Template != 0, slices.Contains(m.tags, tagParker)

	if template || parker {
		if len(m.owners) > 0 || !j.knows(m.directors) {
			return verdict{}
		}

		switch {
		case template:
			return verdict{kind: KindStemcell, director: j.first(m.directors)}
		case len(m.directors) == 1:
			return verdict{kind: KindParker, director: j.first(m.directors)}
		default:
			return verdict{}
		}
	}

	if len(m.owners) != 1 || !j.knows(m.owners) {
		return verdict{}
	}

	if name := j.createEnv[m.owners[0]]; name != "" {
		return verdict{kind: KindDirector, director: name}
	}

	return verdict{kind: KindBosh, director: j.directors[m.owners[0]]}
}

// claimed reports whether any mark of the guest is the bloc's.
func (j judge) claimed(m marks) bool {
	return j.ours(m) || j.knows(m.owners) || j.knows(m.directors) || j.named(m.tags)
}

// ours reports whether the guest carries the tag of a bloc of this name.
func (j judge) ours(m marks) bool { return j.bloc != "" && slices.Contains(m.tags, j.bloc) }

// hosts judges the VMs that ocfp made for a bloc of this name. Two
// organizations can each have a bloc of one name, so the tags are no proof.
// The bastion is the one with a network card of this host. The artifacts VM
// has no such tie, so it counts only while nothing on the cluster shows a
// second bloc of the name.
func (j judge) hosts(rows []resource, cards func(resource) []string, out map[int]verdict) {
	var here, artifacts, others []int

	for _, r := range rows {
		switch {
		case slices.Contains(splitTags(r.Tags), j.artifacts):
			artifacts = append(artifacts, r.VMID)
		case slices.ContainsFunc(cards(r), func(mac string) bool { return slices.Contains(j.macs, strings.ToLower(mac)) }):
			here = append(here, r.VMID)
		default:
			others = append(others, r.VMID)
		}
	}

	for _, vmid := range slices.Concat(here, artifacts, others) {
		out[vmid] = verdict{unclear: true}
	}

	if len(here) != 1 {
		return
	}

	out[here[0]] = verdict{kind: KindBastion}

	if len(artifacts) == 1 && len(others) == 0 {
		out[artifacts[0]] = verdict{kind: KindArtifacts}
	}
}

// knows reports whether one of uuids marks the VMs of a director of the
// bloc.
func (j judge) knows(uuids []string) bool {
	return slices.ContainsFunc(uuids, func(u string) bool { return j.directors[u] != "" || j.createEnv[u] != "" })
}

// first is the name of the first of uuids that is a director of the bloc.
func (j judge) first(uuids []string) string {
	for _, u := range uuids {
		if name := j.directors[u]; name != "" {
			return name
		}

		if name := j.createEnv[u]; name != "" {
			return name
		}
	}

	return ""
}

// named reports whether tags name a deployment or a director of the bloc.
// Other blocs can write the same words, so they prove nothing.
func (j judge) named(tags []string) bool {
	return slices.ContainsFunc(tags, func(t string) bool {
		return slices.Contains(j.names, t) || slices.ContainsFunc(j.deployed, func(p string) bool { return strings.HasPrefix(t, p) })
	})
}
