package commands

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// shouldPreserveVolume reports whether a recorded resource asked to be kept: a
// volume that outlives its guest, or a network that outlives the bloc.
//
// Only volumes that ask are spared. A teardown that silently left every volume
// behind would leak storage on every bloc it ran against, so the flag is
// opt-in and written by the code that creates the disk.
//
// Both encodings are accepted because the state file round-trips through JSON
// and a bool can come back either way depending on how it was written.
func shouldPreserveVolume(props map[string]interface{}) bool {
	raw, ok := props["preserve"]
	if !ok {
		return false
	}

	switch v := raw.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	default:
		return false
	}
}

// preservedVolumesForInstance returns the volume ids that must be detached
// from the given instance before it is destroyed.
//
// This is the difference between a persistent disk and a disk that merely
// exists. PVE's DeleteInstance purges with purge=true, which destroys every
// disk the VM config still references — including anything sitting in an
// unusedN slot — so a data disk that is not detached first dies with the
// machine it was meant to outlive.
//
// The result is sorted so teardown output and tests are stable rather than
// state-file ordering.
func preservedVolumesForInstance(resources []*state.Resource, instanceID string) []string {
	if instanceID == "" {
		return nil
	}

	var preserved []string

	for _, res := range resources {
		if res == nil || normalizeResourceType(res.Type) != ResourceVolume {
			continue
		}

		if !shouldPreserveVolume(res.Properties) {
			continue
		}

		owner, _ := res.Properties["vm_id"].(string)
		if owner != instanceID {
			continue
		}

		preserved = append(preserved, res.ID)
	}

	sort.Strings(preserved)

	return preserved
}

// detachPreservedVolumes detaches every kept volume this instance holds,
// before the instance is destroyed.
//
// A preservation failure stops deletion: warning and continuing would turn a
// transient API or state error into permanent loss of explicitly retained data.
func (m *TeardownManager) detachPreservedVolumes(ctx context.Context, compute cpi.ComputeManager, resource *ResourceToDelete) error {
	volumes, err := m.keptDisksOn(ctx, compute, resource.ID)
	if err != nil {
		return fmt.Errorf("refusing to delete %s: %w: %w", resource.ID, errKeptDiskStays, err)
	}

	if len(volumes) == 0 {
		return nil
	}

	storage := m.provider.StorageManager()

	if maker, ok := compute.(holderMaker); ok && m.onPVE() {
		if mover, ok := storage.(diskMover); ok {
			return m.holdKeptDisks(ctx, compute, maker, mover, resource, volumes)
		}
	}

	if storage == nil {
		return fmt.Errorf("refusing to delete %s: %w: storage manager unavailable", resource.ID, errKeptDiskStays)
	}

	for _, volID := range volumes {
		// A disk this run already took off stays off, and asking again fails.
		if m.detached[volID] == resource.ID {
			continue
		}

		guestCtx := m.expectGuest(ctx, resource)
		if err := storage.DetachVolume(guestCtx, volID, resource.ID); err != nil {
			return fmt.Errorf("refusing to delete %s: %w: preserved volume %s could not be detached: %w. %s",
				resource.ID, errKeptDiskStays, volID, err, m.keptAdvice(guestCtx, volID, resource.ID))
		}

		if m.detached == nil {
			m.detached = map[string]string{}
		}

		m.detached[volID] = resource.ID

		_, _ = fmt.Printf("    • Detached %s so it survives the teardown of %s\n", volID, resource.Name)
		logger.Infof("Detached preserved volume %s from instance %s", volID, resource.ID)
	}

	return nil
}
