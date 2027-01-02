package gcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// errListingIncomplete means that a VM can exist and not be in the listing.
var errListingIncomplete = errors.New("the VM listing isn't complete")

// ListEveryInstanceAndOffline lists VMs like ListInstances, and fails when
// Google Cloud says that it left something out. A caller that acts on a VM
// being absent needs it, because ListInstances leaves out a zone that wasn't
// read and doesn't say so. Google Cloud has no nodes that can be offline, so
// it never returns one.
func (m *ComputeManager) ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error) {
	if err := m.client.ensureClientsLoaded(ctx); err != nil {
		return nil, nil, err
	}

	it := m.client.getInstancesClient().AggregatedList(ctx, &computepb.AggregatedListInstancesRequest{Project: m.client.getConfig().ProjectID})
	instances := []*cpi.Instance{}
	unread := map[string]string{}

	// The iterator's Next goes past a page that has no zones, and a warning on
	// that page is lost. InternalFetch gives each page, but it isn't part of the
	// client's stable interface. If an upgrade changes it, the case "a page
	// without zones between two others" fails in
	// TestListEveryInstanceFailsWhenAZoneWasNotRead.
	for token, more := "", true; more; more = token != "" {
		zones, next, err := it.InternalFetch(0, token)
		if err != nil {
			return nil, nil, WrapGCPError(err, "ListEveryInstance")
		}

		page, ok := it.Response.(*computepb.InstanceAggregatedList)
		if !ok {
			return nil, nil, fmt.Errorf("%w, because its answer can't be read", errListingIncomplete)
		}

		noteUnread(unread, page)

		for _, zone := range zones {
			for _, instance := range zone.Value.GetInstances() {
				if matchesLabelFilters(instance.GetLabels(), filters) {
					instances = append(instances, m.convertInstance(instance))
				}
			}
		}

		token = next
	}

	if len(unread) > 0 {
		parts := make([]string, 0, len(unread))
		for _, zone := range slices.Sorted(maps.Keys(unread)) {
			parts = append(parts, fmt.Sprintf("%s (%s)", zone, unread[zone]))
		}

		return nil, nil, fmt.Errorf("%w, because Google Cloud didn't read %s", errListingIncomplete, strings.Join(parts, ", "))
	}

	return instances, nil, nil
}

// noteUnread adds each zone that a page says it didn't read, with the reason.
func noteUnread(unread map[string]string, page *computepb.InstanceAggregatedList) {
	for _, scope := range page.GetUnreachables() {
		unread[ExtractNameFromURL(scope)] = "unreachable"
	}

	if why := unreadReason(page.GetWarning()); why != "" {
		unread[warnedZone(page.GetWarning())] = why
	}

	for scope, zone := range page.GetItems() {
		if why := unreadReason(zone.GetWarning()); why != "" {
			unread[ExtractNameFromURL(scope)] = why
		}
	}
}

// unreadReason is empty when a warning only says that there are no VMs. Any
// other warning counts, and so does one with a code that we don't know.
func unreadReason(warning *computepb.Warning) string {
	switch {
	case warning == nil, warning.GetCode() == computepb.Warning_NO_RESULTS_ON_PAGE.String():
		return ""
	case warning.GetCode() == "":
		return strings.TrimSpace("a warning without a code " + warning.GetMessage())
	}

	return strings.TrimSpace(warning.GetCode() + " " + warning.GetMessage())
}

// warnedZone names the zone that a warning for the whole answer is about.
func warnedZone(warning *computepb.Warning) string {
	for _, data := range warning.GetData() {
		if data.GetKey() == "scope" && data.GetValue() != "" {
			return ExtractNameFromURL(data.GetValue())
		}
	}

	return "a part that it doesn't name"
}
