package commands

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
)

// Proxmox locks a VM while it backs it up, moves it, or otherwise works on it.
// Teardown changes nothing while a guest it would delete is locked, and
// --force doesn't change that.

var (
	errGuestLocked = errors.New("the guest is locked in Proxmox")
	errLockUnread  = errors.New("the guest's lock couldn't be read")
)

type lockReader interface {
	InstanceLock(ctx context.Context, instanceID string) (string, error)
}

// A provider that stops being a lockReader would skip the check without a
// word, so the build fails instead.
var _ lockReader = (*pve.ComputeManager)(nil)

type lockedGuest struct {
	id, name, node, lock string
}

// guestLock returns the lock on a guest, or "" when it has none.
func (m *TeardownManager) guestLock(ctx context.Context, compute cpi.ComputeManager, resource *ResourceToDelete) (string, error) {
	reader, ok := compute.(lockReader)
	if !ok || !m.onPVE() {
		return "", nil
	}

	lock, err := reader.InstanceLock(m.expectGuest(ctx, resource), resource.ID)
	if err != nil {
		return "", m.unlessGone(ctx, compute, resource, err)
	}

	return lock, nil
}

// unlessGone drops the error of a failed read when the guest is gone.
func (m *TeardownManager) unlessGone(ctx context.Context, compute cpi.ComputeManager, resource *ResourceToDelete, readErr error) error {
	gone, err := m.guestIsGone(ctx, compute, resource)

	switch {
	case gone:
		return nil
	case err != nil:
		return fmt.Errorf("%w: %w", err, readErr)
	}

	return readErr
}

// lockedNode names the node of a locked guest, which a state record may lack.
func lockedNode(ctx context.Context, compute cpi.ComputeManager, resource *ResourceToDelete) string {
	if node := nodeOf(resource); node != "" {
		return node
	}

	guest, err := compute.GetInstance(ctx, resource.ID)
	if err != nil || guest == nil {
		return "unknown"
	}

	return guest.AvailabilityZone
}

// refuseLockedGuest is the read made right before a guest is changed.
func (m *TeardownManager) refuseLockedGuest(ctx context.Context, compute cpi.ComputeManager, resource *ResourceToDelete) error {
	lock, err := m.guestLock(ctx, compute, resource)

	switch {
	case err != nil:
		return fmt.Errorf("refusing to delete %s: %w: %w", resource.ID, errLockUnread, err)
	case lock != "":
		return fmt.Errorf("refusing to delete %s: %w: it is locked for %s on node %s. Wait for that work to end, "+
			"then run teardown again", resource.ID, errGuestLocked, lock, lockedNode(ctx, compute, resource))
	}

	return nil
}

// lockStop reads the lock of every guest in the plan, and says why the run
// changes nothing when one is locked or can't be read.
func (m *TeardownManager) lockStop(ctx context.Context, plan []*ResourceToDelete) error {
	compute := m.provider.ComputeManager()
	m.locked = nil

	var (
		unread []error
		named  []string
	)

	for _, resource := range plan {
		if !isGuest(resource) || compute == nil {
			continue
		}

		lock, err := m.guestLock(ctx, compute, resource)

		switch {
		case err != nil:
			unread = append(unread, fmt.Errorf("instance %s (ID %s): %w: %w", resource.Name, resource.ID, errLockUnread, err))
			m.locked = append(m.locked, lockedGuest{
				id: resource.ID, name: resource.Name, node: lockedNode(ctx, compute, resource), lock: "unreadable",
			})
		case lock != "":
			guest := lockedGuest{id: resource.ID, name: resource.Name, node: lockedNode(ctx, compute, resource), lock: lock}
			m.locked = append(m.locked, guest)
			named = append(named, fmt.Sprintf("instance %s (ID %s on node %s) is locked for %s",
				guest.name, guest.id, guest.node, guest.lock))
		}
	}

	if len(named) > 0 {
		unread = append(unread, fmt.Errorf("%w: %s. Wait for that work to end, then run teardown again",
			errGuestLocked, strings.Join(named, ", ")))
	}

	if len(unread) == 0 {
		return nil
	}

	return fmt.Errorf("nothing was deleted: %w", errors.Join(unread...))
}

func (m *TeardownManager) lockedSection() ui.Section {
	rows := make([][]string, 0, len(m.locked))
	for _, guest := range m.locked {
		rows = append(rows, []string{guest.id, guest.name, guest.node, guest.lock})
	}

	return ui.Section{
		Title:   fmt.Sprintf("Guests whose lock stops the run (%d)", len(rows)),
		Headers: []string{"VMID", "NAME", "NODE", "LOCK"},
		Rows:    rows,
	}
}
