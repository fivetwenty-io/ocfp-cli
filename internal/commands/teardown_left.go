package commands

import (
	"context"
	"fmt"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
)

// resourceKeyPair is the type of an SSH key pair in the state file.
const resourceKeyPair = "keypair"

// nukeDeletes are the types a nuke decides on itself. It leaves every other
// type in place.
var nukeDeletes = []string{ResourceInstance, ResourceArtifacts, ResourceVolume, CategoryNetwork, ResourceSubnet}

// leftResource is a resource of the bloc that a nuke leaves in place.
type leftResource struct {
	resource *ResourceToDelete

	// foundIn says where teardown saw it.
	foundIn string
}

// Where a resource was found.
const (
	foundInCloud = "cloud"
	foundInState = "state file"
	foundInBoth  = "cloud and state file"
)

// findNukeLeftovers returns the bloc's resources that a nuke doesn't delete, so
// that its plan can name them. It asks the cloud for security groups and key
// pairs, and takes the other types from the state file alone.
func (m *TeardownManager) findNukeLeftovers(ctx context.Context) []leftResource {
	log := logger.Get()

	tagFilter := buildTagFilter(m.options.BlocName)

	var inCloud []*ResourceToDelete

	if m.typeInScope(ResourceSecurityGroup) {
		m.discoverSecurityResources(ctx, tagFilter, &inCloud, log)
	}

	if compute := m.provider.ComputeManager(); compute != nil && m.typeInScope(resourceKeyPair) {
		m.discoverKeyPairs(ctx, compute, tagFilter, &inCloud, log)
	}

	left := make([]leftResource, 0, len(inCloud))
	for _, resource := range inCloud {
		left = append(left, leftResource{resource: resource, foundIn: foundInCloud})
	}

	recorded, err := m.getResourcesFromState()
	if err != nil {
		log.Warnw("Cannot read state, so the plan names only what the cloud lists", "error", err)

		return left
	}

	for _, resource := range recorded {
		if slices.Contains(nukeDeletes, resource.Type) || !m.typeInScope(resource.Type) {
			continue
		}

		seen := slices.IndexFunc(left, func(other leftResource) bool {
			return other.resource.Type == resource.Type &&
				(other.resource.ID == resource.ID || other.resource.Name == resource.Name)
		})
		if seen < 0 {
			left = append(left, leftResource{resource: resource, foundIn: foundInState})
		} else if left[seen].foundIn == foundInCloud {
			left[seen].foundIn = foundInBoth
		}
	}

	return left
}

// leftInPlaceSection is the part of a nuke's plan that names what the nuke
// leaves. A security group or key pair is worth a row even when there is none,
// because otherwise the plan reads as if nobody had looked.
func (m *TeardownManager) leftInPlaceSection() ui.Section {
	rows := make([][]string, 0, len(m.left))
	found := map[string]bool{}

	for _, left := range m.left {
		rows = append(rows, []string{left.resource.Type, left.resource.Name, left.resource.ID, left.foundIn})
		found[left.resource.Type] = true
	}

	for _, resourceType := range []string{ResourceSecurityGroup, resourceKeyPair} {
		if found[resourceType] || !m.typeInScope(resourceType) {
			continue
		}

		looked := "looked in the " + foundInBoth
		if resourceType == resourceKeyPair && m.onPVE() {
			looked = "looked in the state file (Proxmox keeps no key pairs)"
		}

		rows = append(rows, []string{resourceType, "none found", "", looked})
	}

	return ui.Section{
		Title:   fmt.Sprintf("Left in place by --nuke (%d)", len(m.left)),
		Headers: []string{"TYPE", "NAME", "ID", "FOUND IN"},
		Rows:    slices.Clip(rows),
	}
}
