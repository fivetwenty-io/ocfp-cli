package commands

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocmark"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
)

// ErrTeardownLeftByName means that --force left guests that count as the
// bloc's only by their names.
var ErrTeardownLeftByName = errors.New("--force doesn't delete a guest that only its name says is the bloc's, and these are still there")

// errGuestNotOurs means that a guest, read again before its deletion, was no
// longer one this run may delete.
var errGuestNotOurs = errors.New("the guest is no longer one this teardown may delete")

// guestRule returns the claim the bloc has on the cluster's guests, building it
// from cluster the first time. It returns nil when no rule can be built, and
// keeps why in m.ruleErr.
func (m *TeardownManager) guestRule(cluster []*cpi.Instance) *blocmark.Rule {
	if m.rule == nil && m.ruleErr == nil {
		m.rule, m.ruleErr = blocmark.New(m.options.BlocName, m.options.KnownBlocs, cluster)
	}

	return m.rule
}

// claimGuest reports whether this run deletes the guest that resource stands
// for, and records on resource when only the guest's name says so.
func (m *TeardownManager) claimGuest(resource *ResourceToDelete, guest *cpi.Instance, rule *blocmark.Rule) bool {
	if rule == nil {
		return false
	}

	switch rule.Claim(guest) {
	case blocmark.ByTag:
		return true
	case blocmark.ByName:
		resource.NameOnly = true
		// A recorded guest's properties are the state file's own map.
		properties := map[string]interface{}{}
		maps.Copy(properties, resource.Properties)
		properties["node"] = guest.AvailabilityZone
		resource.Properties = properties

		if !m.options.Force {
			return true
		}

		if !slices.ContainsFunc(m.leftByName, func(left *ResourceToDelete) bool { return left.ID == resource.ID }) {
			m.leftByName = append(m.leftByName, resource)
		}

		return false
	case blocmark.NotOurs:
	}

	logger.Get().Warnw("Teardown safety: leaving a guest that isn't the bloc's",
		"name", guest.Name, "id", resource.ID, "bloc", m.options.BlocName)

	return false
}

// claimRecordedGuests drops the guests the state file records that this run
// doesn't delete. A state file can hold guests of other blocs. One that the
// cluster no longer lists stays, and is read again before anything happens to
// it.
func (m *TeardownManager) claimRecordedGuests(ctx context.Context, resources []*ResourceToDelete) []*ResourceToDelete {
	recorded := func(resource *ResourceToDelete) bool { return resource.FromState && isGuest(resource) }

	compute := m.provider.ComputeManager()
	if !m.onPVE() || compute == nil || !slices.ContainsFunc(resources, recorded) {
		return resources
	}

	cluster, err := listInstances(ctx, compute, nil)
	if err != nil {
		m.noteUnread("instances", err, ResourceInstance, ResourceArtifacts)

		return resources
	}

	rule := m.guestRule(cluster)

	return slices.DeleteFunc(resources, func(resource *ResourceToDelete) bool {
		if !recorded(resource) {
			return false
		}

		for _, guest := range cluster {
			if guest.ID == resource.ID {
				return !m.claimGuest(resource, guest, rule)
			}
		}

		return false
	})
}

// recheckGuest reads the guest again and applies the same rule to it. gone
// reports that there is no such guest left.
func (m *TeardownManager) recheckGuest(ctx context.Context, compute cpi.ComputeManager, resource *ResourceToDelete) (bool, error) {
	if !m.onPVE() {
		return false, nil
	}

	if m.rule == nil {
		cluster, err := listInstances(ctx, compute, nil)
		if err != nil {
			return false, fmt.Errorf("%w: the cluster's guests couldn't be listed: %w", errGuestNotOurs, err)
		}

		if m.guestRule(cluster) == nil {
			return false, m.ruleErr
		}
	}

	guest, err := compute.GetInstance(ctx, resource.ID)
	if err != nil {
		if cpi.IsNotFound(err) || m.guestIsGone(ctx, compute, resource) {
			return true, nil
		}

		return false, fmt.Errorf("%w: guest %s couldn't be read: %w", errGuestNotOurs, resource.ID, err)
	}

	claim := m.rule.Claim(guest)
	if claim == blocmark.ByTag || (claim == blocmark.ByName && resource.NameOnly && !m.options.Force) {
		return false, nil
	}

	return false, fmt.Errorf("%w: guest %s is now %q", errGuestNotOurs, resource.ID, guest.Name)
}

// isGuest reports whether resource is deleted as a virtual machine.
func isGuest(resource *ResourceToDelete) bool {
	return resource.Type == ResourceInstance || resource.Type == ResourceArtifacts
}

// byNameSection lists guests that count as the bloc's only by their names.
func byNameSection(title string, guests []*ResourceToDelete) ui.Section {
	rows := make([][]string, 0, len(guests))

	for _, guest := range guests {
		rows = append(rows, []string{guest.ID, guest.Name, nodeOf(guest)})
	}

	return ui.Section{Title: title, Headers: []string{"VMID", "NAME", "NODE"}, Rows: rows}
}

// leftByNameError names the guests --force left, or is nil when it left none.
func (m *TeardownManager) leftByNameError() error {
	if len(m.leftByName) == 0 {
		return nil
	}

	left := make([]string, 0, len(m.leftByName))
	for _, guest := range m.leftByName {
		left = append(left, fmt.Sprintf("instance %s (ID %s on node %s)", guest.Name, guest.ID, nodeOf(guest)))
	}

	return fmt.Errorf("%w: %s", ErrTeardownLeftByName, strings.Join(left, ", "))
}

// nodeOf returns the cluster node a guest is on, when that is known.
func nodeOf(guest *ResourceToDelete) string {
	node, _ := guest.Properties["node"].(string)

	return node
}
