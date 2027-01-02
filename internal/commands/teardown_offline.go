package commands

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
)

// A node that is offline shows neither its guests nor its storage, and the bloc
// can have both there. A teardown that went on would delete around them, so it
// changes nothing until the node is back or has left the cluster. --force
// doesn't change that. The node the bloc is configured on never gets here,
// because the plan can't be made without it.

var errNodeOffline = errors.New("a cluster node is offline")

// offlineStop reads which nodes are offline, and says why the run changes
// nothing when one is.
func (m *TeardownManager) offlineStop(ctx context.Context) error {
	m.offline = nil

	lister, ok := m.provider.ComputeManager().(everyNodeLister)
	if !ok || !m.onPVE() {
		return nil
	}

	_, offline, err := lister.ListEveryInstanceAndOffline(ctx, nil)
	if err != nil {
		return fmt.Errorf("nothing was deleted, because the cluster's nodes couldn't be read: %w", err)
	}

	if len(offline) == 0 {
		return nil
	}

	slices.Sort(offline)
	m.offline = offline

	return fmt.Errorf("nothing was deleted, because %w: %s. Bring the node back, or remove it from the cluster "+
		"if it's gone for good, then run teardown again", errNodeOffline, strings.Join(offline, ", "))
}

func (m *TeardownManager) offlineSection() ui.Section {
	rows := make([][]string, 0, len(m.offline))
	for _, node := range m.offline {
		rows = append(rows, []string{node})
	}

	return ui.Section{
		Title:   fmt.Sprintf("Offline nodes that stop the run (%d)", len(rows)),
		Headers: []string{"NODE"},
		Rows:    rows,
	}
}
