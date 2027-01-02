package commands

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocmark"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
)

// ErrTeardownLeftByName means that --force left guests that count as the
// bloc's only by their names.
var ErrTeardownLeftByName = errors.New("--force doesn't delete a guest that only its name says is the bloc's, " +
	"so remove each by hand, or tag it bloc--<bloc> to have it deleted")

// ErrTeardownStranded means that a run that would delete guests stopped because
// the bloc's director runs machines of another bloc.
var ErrTeardownStranded = errors.New("this bloc's director runs machines of another bloc, " +
	"and nobody could manage them without it, so nothing was deleted")

// ErrTeardownNoDeployment means that a run left, or a nuke stopped at, guests
// that name the bloc's director and no deployment.
var ErrTeardownNoDeployment = errors.New("a guest names this bloc's director and no deployment, so nothing shows " +
	"whose it is; remove it by hand, or tag it bloc--<bloc> to have it deleted")

// errGuestNotOurs means that a guest, read again before its deletion, was no
// longer one this run may delete.
var errGuestNotOurs = errors.New("the guest is no longer one this teardown may delete")

// guestRule returns the claim the bloc has on the cluster's guests, building it
// from cluster the first time. It returns nil when no rule can be built, and
// keeps why in m.ruleErr.
func (m *TeardownManager) guestRule(cluster []*cpi.Instance) *blocmark.Rule {
	if m.rule == nil && m.ruleErr == nil {
		m.rule, m.ruleErr = blocmark.New(m.options.BlocName, m.options.KnownBlocs, cluster)
		if m.rule != nil {
			m.noteOthers(m.rule, cluster)
		}
	}

	return m.rule
}

// noteOthers records the guests of cluster that a person has to hear about.
func (m *TeardownManager) noteOthers(rule *blocmark.Rule, cluster []*cpi.Instance) {
	for _, guest := range cluster {
		switch {
		case rule.Stranded(guest):
			m.stranded = append(m.stranded, guestEntry(guest))
		case rule.Unproven(guest):
			m.unproven = append(m.unproven, guestEntry(guest))
		case rule.Conflicted(guest):
			m.conflicted = append(m.conflicted, guestEntry(guest))
		}
	}

	for _, parker := range rule.Parkers(cluster) {
		m.parkers = append(m.parkers, guestEntry(parker))
	}

	for _, guest := range cluster {
		if blocmark.HolderOf(guest, m.options.BlocName) {
			m.diskHolders = append(m.diskHolders, guestEntry(guest))
		}
	}
}

// guestEntry describes a guest that this run only names.
func guestEntry(guest *cpi.Instance) *ResourceToDelete {
	return &ResourceToDelete{
		Type:       ResourceInstance,
		ID:         guest.ID,
		Name:       guest.Name,
		Properties: map[string]interface{}{"node": guest.AvailabilityZone},
		Tags:       guest.Tags,
	}
}

// deletionStop says why this run has to stop before its first deletion, or is
// nil. plan holds what it would delete.
func (m *TeardownManager) deletionStop(plan []*ResourceToDelete) error {
	var stranded error
	if len(m.stranded) > 0 && (m.options.Nuke || slices.ContainsFunc(plan, isGuest)) {
		stranded = fmt.Errorf("%w: %s", ErrTeardownStranded, namedGuests(m.stranded))
	}

	// Only a nuke stops for a guest that it has to leave.
	if !m.options.Nuke {
		return stranded
	}

	var left error
	if err := m.leftError(); err != nil {
		left = fmt.Errorf("nothing was deleted: %w", err)
	}

	return errors.Join(stranded, left)
}

// leftError names the guests this run leaves that a person has to see to, or is
// nil when there are none.
func (m *TeardownManager) leftError() error {
	var unproven error
	if len(m.unproven) > 0 {
		unproven = fmt.Errorf("%w: %s", ErrTeardownNoDeployment, namedGuests(m.unproven))
	}

	return errors.Join(m.leftByNameError(), unproven)
}

// deletesGuestsAtLarge reports whether the run's type flags take in guests,
// rather than none or the bastion alone.
func (m *TeardownManager) deletesGuestsAtLarge() bool {
	return !m.shouldSkipResourceType(ResourceInstance) && (!m.isSelectiveModeActive() || m.options.Servers)
}

// reportHolders names the bloc's disk holders, which stay.
func (m *TeardownManager) reportHolders() {
	if len(m.diskHolders) == 0 {
		return
	}

	_, _ = fmt.Fprintf(os.Stdout, "\nDisk holders with this bloc's name, which teardown doesn't delete: %s\n",
		namedGuests(m.diskHolders))
}

// reportParkers names the disk parkers of the bloc's directors, which stay.
func (m *TeardownManager) reportParkers() {
	if len(m.parkers) == 0 {
		return
	}

	_, _ = fmt.Fprintf(os.Stdout, "\nDisk parkers of this bloc's director, which teardown doesn't delete: %s\n",
		namedGuests(m.parkers))
}

// namedGuests writes each guest's name, VMID, and node.
func namedGuests(guests []*ResourceToDelete) string {
	named := make([]string, 0, len(guests))
	for _, guest := range guests {
		named = append(named, fmt.Sprintf("instance %s (ID %s on node %s)", guest.Name, guest.ID, nodeOf(guest)))
	}

	return strings.Join(named, ", ")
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
			return false, fmt.Errorf("%w: the cluster's guests couldn't be listed: %w: %w",
				errGuestNotOurs, errGuestUnseen, err)
		}

		if m.guestRule(cluster) == nil {
			return false, m.ruleErr
		}
	}

	guest, err := compute.GetInstance(ctx, resource.ID)
	if err != nil {
		gone, goneErr := m.guestIsGone(ctx, compute, resource)

		switch {
		case gone:
			return true, nil
		case goneErr != nil:
			return false, fmt.Errorf("guest %s couldn't be read: %w: %w", resource.ID, goneErr, err)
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

	return fmt.Errorf("%w: %s", ErrTeardownLeftByName, namedGuests(m.leftByName))
}

// nodeOf returns the cluster node a guest is on, when that is known.
func nodeOf(guest *ResourceToDelete) string {
	node, _ := guest.Properties["node"].(string)

	return node
}
