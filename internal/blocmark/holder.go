package blocmark

import (
	"maps"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
)

// HolderOf reports whether guest is the disk holder of bloc, proved by both of
// its tags and its name.
func HolderOf(guest *cpi.Instance, bloc string) bool {
	return guest != nil && pve.HolderProved(guest.Name, tagsOf(guest), bloc)
}

// ClaimsToKeep reports whether guest says it holds bloc's disks, whether or
// not it can be proved to.
func ClaimsToKeep(guest *cpi.Instance, bloc string) bool {
	return guest != nil && pve.ClaimsToKeep(guest.Name, tagsOf(guest), bloc)
}

func isHolder(guest *cpi.Instance) bool {
	return pve.IsHolderTagged(tagsOf(guest))
}

func tagsOf(guest *cpi.Instance) []string {
	return slices.Sorted(maps.Keys(guest.Tags))
}
