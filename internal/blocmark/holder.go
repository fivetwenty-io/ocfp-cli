package blocmark

import (
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
)

// A disk holder is a stopped VM of ocfp's own, with no OS disk and no
// network, that keeps a bloc's data disks while the VM that had them is gone.
const (
	holderTag  = "ocfp-disk-holder"
	keepsKey   = "ocfp-keeps"
	holderName = "ocfpkeep-"
)

// HolderName is what the holder of bloc's disks is called. It doesn't start
// with the bloc's name, so that nothing claims it by name.
func HolderName(bloc string) string {
	return holderName + bloc
}

// HolderTags are the tags the holder of bloc's disks carries.
func HolderTags(bloc string) []string {
	return []string{holderTag, pve.FormatTag(keepsKey, bloc)}
}

// HolderOf reports whether guest is the holder of bloc's disks. It takes both
// tags and the name, and no other bloc's disks beside them.
func HolderOf(guest *cpi.Instance, bloc string) bool {
	if guest == nil || bloc == "" || !isHolder(guest) || !strings.EqualFold(guest.Name, HolderName(bloc)) {
		return false
	}

	kept := tagValues(guest, pve.FormatTag(keepsKey, ""))

	return slices.Equal(kept, []string{strings.TrimPrefix(pve.FormatTag(keepsKey, bloc), pve.FormatTag(keepsKey, ""))})
}

func isHolder(guest *cpi.Instance) bool {
	for tag := range guest.Tags {
		if strings.EqualFold(tag, holderTag) {
			return true
		}
	}

	return false
}
