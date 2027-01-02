// Package blocmark says whose a Proxmox guest is. Proxmox has one cluster for
// every bloc on it, so anything that deletes a guest asks here first.
package blocmark

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
)

// Claim says how firmly a guest belongs to a bloc.
type Claim int

const (
	// NotOurs means the guest isn't the bloc's.
	NotOurs Claim = iota
	// ByName means the guest carries no bloc tag, and its name is the only
	// thing that makes it the bloc's.
	ByName
	// ByTag means the guest's tags name the bloc or one of its directors, and
	// none of them names another.
	ByTag
)

// ErrSameMark means that two bloc names would be written as the same tag, so a
// tag can't say which of the two a guest belongs to.
var ErrSameMark = errors.New("two blocs would carry the same Proxmox tag")

// markKey is the key of the tag that names a guest's bloc.
const markKey = "bloc"

// Rule is the claim one bloc has on the guests of one cluster.
type Rule struct {
	mark string
	// names holds what the bloc's guests are called by, and others what the
	// guests of the other known blocs are, all in lower case.
	names  []string
	others []string
	// directors holds the names of the bloc's mgmt and ocf directors, in that
	// order, as the CPI writes them.
	directors []string
}

// New returns the rule for bloc. configured names the blocs in the loaded
// configuration, and guests is every guest of the cluster, whose tags name the
// other blocs on it.
func New(bloc string, configured []string, guests []*cpi.Instance) (*Rule, error) {
	if bloc == "" {
		return &Rule{mark: "", names: nil, others: nil, directors: nil}, nil
	}

	rule := &Rule{mark: pve.FormatTag(markKey, bloc), names: nil, others: nil, directors: directorNames(bloc)}

	// marked holds the bloc names under each tag. Other blocs can share one,
	// but no other may share the bloc's.
	marked := map[string][]string{rule.mark: {bloc}}

	for _, name := range configured {
		mark := pve.FormatTag(markKey, name)
		if mark == rule.mark && name != bloc {
			return nil, fmt.Errorf("%w: %q and %q", ErrSameMark, bloc, name)
		}

		if !slices.Contains(marked[mark], name) {
			marked[mark] = append(marked[mark], name)
		}
	}

	for _, guest := range guests {
		for _, mark := range marksOf(guest) {
			if _, ok := marked[mark]; !ok {
				marked[mark] = []string{strings.TrimPrefix(mark, pve.FormatTag(markKey, ""))}
			}
		}
	}

	known := make([]string, 0, len(marked))
	for _, names := range marked {
		known = append(known, names...)
	}

	slices.Sort(known)

	if err := checkCPINames(bloc, known); err != nil {
		return nil, err
	}

	for mark, names := range marked {
		// A guest's name can spell a bloc the way it is configured or the way
		// its tag is written.
		forms := []string{strings.TrimPrefix(mark, pve.FormatTag(markKey, ""))}
		for _, name := range names {
			forms = append(forms, strings.ToLower(name))
		}

		if mark == rule.mark {
			rule.names = forms
		} else {
			rule.others = append(rule.others, forms...)
		}
	}

	rule.directorsBlocs(guests)

	return rule, nil
}

// Claim says whether guest is the bloc's, and what says so.
func (r *Rule) Claim(guest *cpi.Instance) Claim {
	if guest == nil || protected(guest) {
		return NotOurs
	}

	switch ours, another := r.read(guest); {
	case another:
		return NotOurs
	case ours:
		return ByTag
	case r.Unproven(guest):
		return NotOurs
	case r.NamedFor(guest.Name):
		return ByName
	}

	return NotOurs
}

// NamedFor reports whether name by itself makes something the bloc's: it is or
// starts with the bloc's name, and no longer bloc name fits it.
func (r *Rule) NamedFor(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	fit := longestFit(name, r.names)

	return fit > 0 && longestFit(name, r.others) <= fit
}

// NamedFor is Rule.NamedFor where there are no Proxmox tags to go by, so the
// other blocs are only those that known names.
func NamedFor(name, bloc string, known []string) bool {
	rule := &Rule{mark: "", names: []string{strings.ToLower(bloc)}, others: nil, directors: nil}

	for _, other := range known {
		if !strings.EqualFold(other, bloc) {
			rule.others = append(rule.others, strings.ToLower(other))
		}
	}

	return rule.NamedFor(name)
}

// marksOf returns the bloc tags guest carries.
func marksOf(guest *cpi.Instance) []string {
	if guest == nil {
		return nil
	}

	var marks []string

	prefix := pve.FormatTag(markKey, "")

	for tag := range guest.Tags {
		if lower := strings.ToLower(tag); strings.HasPrefix(lower, prefix) {
			marks = append(marks, lower)
		}
	}

	return marks
}

// longestFit returns the length of the longest of names that name is, or
// starts with before a hyphen.
func longestFit(name string, names []string) int {
	longest := 0

	for _, candidate := range names {
		if candidate == "" || len(candidate) <= longest {
			continue
		}

		if name == candidate || strings.HasPrefix(name, candidate+"-") {
			longest = len(candidate)
		}
	}

	return longest
}
