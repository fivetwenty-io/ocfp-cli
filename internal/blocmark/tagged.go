package blocmark

import (
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
)

// TaggedFor reports whether guest's tags name bloc and no other bloc.
func TaggedFor(guest *cpi.Instance, bloc string) bool {
	own, another := taggedBlocs(guest, bloc)

	return own && !another
}

// TaggedForAnother reports whether a tag on guest names a bloc other than bloc.
func TaggedForAnother(guest *cpi.Instance, bloc string) bool {
	_, another := taggedBlocs(guest, bloc)

	return another
}

// taggedBlocs reads the bloc tags of guest: Proxmox writes "bloc--<name>" as a
// key with no value, and the clouds write the key "bloc" with the name.
func taggedBlocs(guest *cpi.Instance, bloc string) (bool, bool) {
	var own, another bool

	if guest == nil {
		return own, another
	}

	prefix, mark := pve.FormatTag("bloc", ""), pve.FormatTag("bloc", bloc)

	for key, value := range guest.Tags {
		switch lower := strings.ToLower(key); {
		case lower == "bloc" && value != "":
			own = own || strings.EqualFold(value, bloc)
			another = another || !strings.EqualFold(value, bloc)
		case strings.HasPrefix(lower, prefix):
			own = own || lower == mark
			another = another || lower != mark
		}
	}

	return own, another
}
