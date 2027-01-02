package commands

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
)

// Proxmox answers a request for a missing guest with a plain server error, so
// only its list can show that a guest is gone. A node that didn't answer leaves
// the list short, and a guest on it would look gone.

var errGuestUnseen = errors.New("it isn't known whether the guest is gone")

// everyNodeLister lists the cluster's guests and names the nodes that are
// offline, whose guests the list can't show.
type everyNodeLister interface {
	ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error)
}

// A provider that stops being one would take an offline node's guests for gone,
// so the build fails instead.
var _ everyNodeLister = (*pve.ComputeManager)(nil)

// guestIsGone reports whether no guest has the resource's ID or name. It is
// true only when every node answered. When a node didn't, and no other node
// shows the guest, the error is errGuestUnseen.
func (m *TeardownManager) guestIsGone(ctx context.Context, compute cpi.ComputeManager, resource *ResourceToDelete) (bool, error) {
	if !m.onPVE() {
		return false, nil
	}

	var (
		instances []*cpi.Instance
		offline   []string
		err       error
	)

	if lister, ok := compute.(everyNodeLister); ok {
		instances, offline, err = lister.ListEveryInstanceAndOffline(ctx, nil)
	} else {
		instances, err = listInstances(ctx, compute, nil)
	}

	switch {
	case err != nil:
		return false, fmt.Errorf("%w: %w", errGuestUnseen, err)
	case slices.ContainsFunc(instances, func(instance *cpi.Instance) bool {
		return instance.ID == resource.ID || instance.Name == resource.Name
	}):
		return false, nil
	case len(offline) > 0:
		return false, fmt.Errorf("%w: node %s is offline, and guest %s may be on it",
			errGuestUnseen, strings.Join(offline, ", "), resource.ID)
	}

	return true, nil
}

// unseenError says which guests stayed because a node didn't answer.
func (m *TeardownManager) unseenError() error {
	ids := make([]string, 0, len(m.unseen))
	for id := range m.unseen {
		ids = append(ids, id)
	}

	slices.Sort(ids)

	errs := make([]error, 0, len(ids))
	for _, id := range ids {
		errs = append(errs, m.unseen[id])
	}

	return errors.Join(errs...)
}
