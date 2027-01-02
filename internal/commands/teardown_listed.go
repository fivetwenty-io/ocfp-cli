package commands

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/gcp"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// Teardown asks the floating IP, load balancer, and network interface listings
// for the bloc's own. A provider may ignore the filter, so each item that comes
// back has to show that it is the bloc's.

// claimListed reports whether a listed item is the bloc's. Its bloc tag decides
// when it has one. Without one, its name counts where byName says so, and
// otherwise it is left and named at the end.
func (m *TeardownManager) claimListed(candidate *ResourceToDelete, byName bool) bool {
	if bloc, tagged := candidate.Tags["bloc"]; tagged {
		if m.isBlocTag(bloc) {
			return true
		}

		logger.Get().Warnw("Teardown safety: skipping cloud-discovered resource of another bloc",
			"type", candidate.Type, "id", candidate.ID, "bloc", m.options.BlocName)

		return false
	}

	if byName && m.belongsToTargetBloc(candidate) {
		return true
	}

	m.unattributed = append(m.unattributed, candidate)

	return false
}

// claimNIC is claimListed for a network interface. One without a bloc tag on a
// network that is the bloc's own is the bloc's too.
func (m *TeardownManager) claimNIC(candidate *ResourceToDelete, onOwnNetwork bool) bool {
	if _, tagged := candidate.Tags["bloc"]; !tagged && onOwnNetwork {
		return true
	}

	return m.claimListed(candidate, true)
}

// isBlocTag reports whether value, read from a bloc tag, names the target bloc.
func (m *TeardownManager) isBlocTag(value string) bool {
	if m.options.BlocName == "" {
		return false
	}

	// A GCP label holds a cleaned form of the bloc's name.
	return value == m.options.BlocName ||
		m.config != nil && strings.EqualFold(m.config.Provider, "gcp") && value == gcp.SanitizeLabel(m.options.BlocName)
}

// ownNetworks returns the IDs of the networks in resources that the bloc didn't
// import, so that nobody else is on them.
func (m *TeardownManager) ownNetworks(resources []*ResourceToDelete) map[string]bool {
	own := map[string]bool{}

	for _, resource := range resources {
		if resource.Type == CategoryNetwork && !m.isImportedNetworkResource(resource) {
			own[resource.ID] = true
		}
	}

	return own
}

func nicCandidate(nic *cpi.NetworkInterface) *ResourceToDelete {
	return &ResourceToDelete{
		Type: ResourceNetworkInterface,
		ID:   nic.ID,
		Name: nic.Name,
		Properties: map[string]interface{}{
			"network_id":  nic.NetworkID,
			"instance_id": nic.InstanceID,
			"ipv4":        nic.IPv4,
		},
		Tags: nic.Labels,
	}
}

// pairedTags reads tags written as "key=value", as a load balancer lists them.
func pairedTags(pairs []string) map[string]string {
	tags := make(map[string]string, len(pairs))

	for _, pair := range pairs {
		if key, value, found := strings.Cut(pair, "="); found {
			tags[key] = value
		}
	}

	return tags
}

// withoutFloatingIP returns resources without the floating IP of that ID.
func withoutFloatingIP(resources []*ResourceToDelete, id string) []*ResourceToDelete {
	return slices.DeleteFunc(resources, func(resource *ResourceToDelete) bool {
		return resource.Type == ResourceFloatingIP && resource.ID == id
	})
}

// unplanned returns each of left once, without those that another listing or
// the state file put in the plan.
func unplanned(left, plan []*ResourceToDelete) []*ResourceToDelete {
	seen := make(map[string]bool, len(plan))
	for _, resource := range plan {
		seen[resource.ID] = true
	}

	kept := make([]*ResourceToDelete, 0, len(left))

	for _, resource := range left {
		if !seen[resource.ID] {
			kept = append(kept, resource)
			seen[resource.ID] = true
		}
	}

	return kept
}

// reportUnattributed names what teardown left because nothing shows it is the
// bloc's.
func (m *TeardownManager) reportUnattributed() {
	if len(m.unattributed) == 0 {
		return
	}

	kinds := map[string]string{
		ResourceFloatingIP:       "floating IP",
		ResourcePublicIP:         "public IP",
		ResourceLoadBalancer:     "load balancer",
		ResourceNetworkInterface: "network interface",
	}
	named := make([]string, 0, len(m.unattributed))

	for _, resource := range m.unattributed {
		words := []string{kinds[resource.Type], resource.Name, fmt.Sprintf("(ID %s)", resource.ID)}
		named = append(named, strings.Join(strings.Fields(strings.Join(words, " ")), " "))
	}

	_, _ = fmt.Fprintf(os.Stdout, "\nLeft, because nothing shows they are this bloc's: %s\n", strings.Join(named, ", "))
}
