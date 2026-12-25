package commands

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// unreadListing is a listing teardown needed and couldn't read.
type unreadListing struct {
	// what names the things that weren't listed, as in "buckets".
	what string

	// types are the resource types this run would have deleted from it.
	types []string

	err error
}

// unreadListingsError fails a teardown that couldn't list everything it has to
// delete. A failed listing looks the same as an empty one, so going on would
// report a bloc as gone while its resources are still there.
type unreadListingsError struct {
	unread []unreadListing
}

func (e *unreadListingsError) Error() string {
	reads := make([]string, 0, len(e.unread))

	var types []string

	for _, listing := range e.unread {
		reads = append(reads, fmt.Sprintf("%s (%v)", listing.what, listing.err))

		for _, resourceType := range listing.types {
			if !slices.Contains(types, resourceType) {
				types = append(types, resourceType)
			}
		}
	}

	return fmt.Sprintf("nothing was deleted, because teardown couldn't read the bloc's %s. "+
		"Run it again once that works, or leave out what it couldn't read with --skip %s",
		strings.Join(reads, ", "), strings.Join(types, ","))
}

func (e *unreadListingsError) Unwrap() []error {
	errs := make([]error, 0, len(e.unread))
	for _, listing := range e.unread {
		errs = append(errs, listing.err)
	}

	return errs
}

// listInstances lists instances for a decision about what is left of the bloc.
// A provider's plain listing may leave out the part of the cloud that didn't
// answer, so a provider that can say so is asked for a complete one.
func listInstances(ctx context.Context, compute cpi.ComputeManager, filters map[string]string) ([]*cpi.Instance, error) {
	type everyInstanceLister interface {
		ListEveryInstance(ctx context.Context, filters map[string]string) ([]*cpi.Instance, error)
	}

	if lister, ok := compute.(everyInstanceLister); ok {
		return lister.ListEveryInstance(ctx, filters)
	}

	return compute.ListInstances(ctx, filters)
}

// noteUnread records a listing that failed. The types are the resource types
// it would have found. When the flags leave all of them out of this run, the
// failure costs nothing and is only logged.
func (m *TeardownManager) noteUnread(what string, err error, types ...string) {
	needed := make([]string, 0, len(types))

	for _, resourceType := range types {
		if m.typeInScope(resourceType) {
			needed = append(needed, resourceType)
		}
	}

	if len(needed) == 0 {
		logger.Get().Infow("Couldn't list something this teardown leaves out", "what", what, "error", err)

		return
	}

	m.unread = append(m.unread, unreadListing{what: what, types: needed, err: err})
}

// unreadError returns an error that names every listing noteUnread recorded,
// or nil when there are none.
func (m *TeardownManager) unreadError() error {
	if len(m.unread) == 0 {
		return nil
	}

	return &unreadListingsError{unread: m.unread}
}

// typeInScope reports whether this run's flags let it delete any resource of
// the given type.
func (m *TeardownManager) typeInScope(resourceType string) bool {
	if m.shouldSkipResourceType(resourceType) {
		return false
	}

	if !m.isSelectiveModeActive() {
		return true
	}

	if resourceType == ResourceInstance && m.options.Bastion {
		return true
	}

	return m.shouldIncludeResourceInSelectiveMode(&ResourceToDelete{Type: resourceType})
}

// onPVE reports whether the bloc runs on Proxmox.
func (m *TeardownManager) onPVE() bool {
	return m.config != nil && strings.EqualFold(m.config.Provider, "pve")
}
