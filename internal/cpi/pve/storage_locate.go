package pve

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

var errVolumeNotLocated = errors.New("pve: couldn't read which nodes have the volume")

var _ cpi.VolumeLocator = (*StorageManager)(nil)

// LocateVolume says which nodes list a volume, and whether the node a new VM
// is made on is one of them. A shared storage lists it on every node. The
// error never holds the provider's own text, which can carry its response.
func (m *StorageManager) LocateVolume(ctx context.Context, volumeID string) (*cpi.VolumeLocation, error) {
	storage, _, found := strings.Cut(volumeID, ":")
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrInvalidVolumeIDFormat, volumeID)
	}

	err := m.client.refreshNodes(ctx)
	if err != nil {
		return nil, err
	}

	m.client.nodesMutex.RLock()
	nodes := make([]NodeInfo, len(m.client.nodes))
	copy(nodes, m.client.nodes)
	m.client.nodesMutex.RUnlock()

	location := &cpi.VolumeLocation{NewVMNode: m.client.config.Node}

	if location.NewVMNode != "" {
		has, err := m.nodeListsVolume(ctx, location.NewVMNode, storage, volumeID)
		if err != nil {
			return nil, fmt.Errorf("%w: node %s", errVolumeNotLocated, location.NewVMNode)
		}

		if has {
			location.Nodes = []string{location.NewVMNode}
			location.Usable = true

			return location, nil
		}
	}

	var failed, offline []string

	lacking := 0

	for _, node := range nodes {
		if node.Name == location.NewVMNode {
			continue
		}

		if node.Status != nodeStatusOnline {
			offline = append(offline, node.Name)

			continue
		}

		has, err := m.nodeListsVolume(ctx, node.Name, storage, volumeID)

		switch {
		case err != nil:
			failed = append(failed, node.Name)
		case has:
			location.Nodes = append(location.Nodes, node.Name)
		default:
			lacking++
		}
	}

	unread := slices.Concat(failed, offline)

	switch {
	case len(location.Nodes) == 0 && len(unread) > 0:
		return nil, fmt.Errorf("%w: node %s", errVolumeNotLocated, strings.Join(unread, ", "))
	case len(location.Nodes) == 0 || location.NewVMNode != "":
		return location, nil
	case len(failed) > 0:
		return nil, fmt.Errorf("%w: node %s", errVolumeNotLocated, strings.Join(failed, ", "))
	}

	// With no node named, the VM may be made on any node that is up.
	location.Usable = lacking == 0

	return location, nil
}

func (m *StorageManager) nodeListsVolume(ctx context.Context, node, storage, volumeID string) (bool, error) {
	resp, err := m.client.pveClient.GetCtx(ctx, buildPVEPathf(node, "storage/%s/content", storage), nil)
	if err != nil {
		return false, err
	}

	list, ok := resp.([]interface{})
	if !ok {
		return false, errVolumeNotLocated
	}

	for _, entry := range list {
		if data, ok := entry.(map[string]interface{}); ok && getStringFromMap(data, "volid") == volumeID {
			return true, nil
		}
	}

	return false, nil
}
