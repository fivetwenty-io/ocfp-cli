package pve

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// A disk holder is a stopped VM of ocfp's own, with no OS disk and no
// network, that keeps a bloc's data disks while the VM that had them is gone.
const (
	holderTag     = "ocfp-disk-holder"
	holderKeepKey = "ocfp-keeps"
	holderPrefix  = "ocfpkeep-"
	// holderMemory is the least Proxmox takes, in MiB. The holder never runs.
	holderMemory = 16
)

// HolderName is what the holder of bloc's disks is called. It doesn't start
// with the bloc's name, so that nothing claims it by name.
func HolderName(bloc string) string {
	return holderPrefix + bloc
}

// HolderTags are the tags the holder of bloc's disks carries.
func HolderTags(bloc string) []string {
	return []string{holderTag, formatPVETag(holderKeepKey, bloc)}
}

// IsHolderTagged reports whether one of tags marks a VM that keeps disks.
func IsHolderTagged(tags []string) bool {
	return slices.ContainsFunc(tags, func(tag string) bool { return strings.EqualFold(tag, holderTag) })
}

// HolderProved reports whether a VM with this name and these tags is the
// holder of bloc's disks. It takes both tags and the name, and no other
// bloc's disks beside them.
func HolderProved(name string, tags []string, bloc string) bool {
	if bloc == "" || !IsHolderTagged(tags) || !strings.EqualFold(name, HolderName(bloc)) {
		return false
	}

	var keeps []string

	for _, tag := range tags {
		if lower := strings.ToLower(tag); strings.HasPrefix(lower, formatPVETag(holderKeepKey, "")) {
			keeps = append(keeps, lower)
		}
	}

	return slices.Equal(keeps, []string{formatPVETag(holderKeepKey, bloc)})
}

// ClaimsToKeep reports whether anything about a VM says that it holds bloc's
// disks: its name, or the tag that names the bloc.
func ClaimsToKeep(name string, tags []string, bloc string) bool {
	return strings.EqualFold(name, HolderName(bloc)) ||
		slices.ContainsFunc(tags, func(tag string) bool { return strings.EqualFold(tag, formatPVETag(holderKeepKey, bloc)) })
}

// CreateHolder makes the VM on node that keeps disks while the VM that had
// them is gone, and returns its VMID. It has no disk and no network of its
// own, doesn't start at boot, and is protected from the first moment.
func (m *ComputeManager) CreateHolder(ctx context.Context, node, name string, tags []string) (string, error) {
	vmid, err := m.getNextVMID(ctx)
	if err != nil {
		return "", err
	}

	resp, err := m.client.pveClient.PostCtx(ctx, buildPVEPathf(node, "qemu"), map[string]interface{}{
		"vmid":        vmid,
		pveKeyName:    name,
		pveKeyMemory:  holderMemory,
		"tags":        strings.Join(tags, ";"),
		"protection":  1,
		"onboot":      0,
		"description": "Keeps data disks for ocfp. Don't start or delete this VM.",
	})
	if err != nil {
		return "", fmt.Errorf("creating the disk holder %s on node %s: %w", name, node, err)
	}

	upid, err := upidFromResponse(resp)
	if err != nil {
		return "", fmt.Errorf("creating the disk holder %s on node %s: %w", name, node, err)
	}

	if upid != "" {
		if err := m.client.waitForTask(ctx, node, upid, taskTimeoutDefault); err != nil {
			return "", fmt.Errorf("creating the disk holder %s on node %s: %w", name, node, err)
		}
	}

	return strconv.Itoa(vmid), nil
}
