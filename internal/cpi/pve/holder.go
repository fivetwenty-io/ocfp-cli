package pve

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// holderMemory is the least Proxmox takes, in MiB. The holder never runs.
const holderMemory = 16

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
