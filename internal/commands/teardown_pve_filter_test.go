package commands

import (
	"context"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/stretchr/testify/assert"
)

// strictPVECompute lists one VM and refuses the filters Proxmox refuses.
type strictPVECompute struct {
	cpi.ComputeManager

	asked []map[string]string
}

func (c *strictPVECompute) ListInstances(_ context.Context, filters map[string]string) ([]*cpi.Instance, error) {
	c.asked = append(c.asked, filters)

	err := pve.CheckListFilters(filters)
	if err != nil {
		return nil, err
	}

	return []*cpi.Instance{pveVM(101, "lab-bastion", "bloc", "lab")}, nil
}

func (c *strictPVECompute) ListKeyPairs(context.Context) ([]*cpi.KeyPair, error) { return nil, nil }

func TestTeardownListsAllOfProxmoxAndPicksTheBlocsOwn(t *testing.T) {
	compute := &strictPVECompute{} //nolint:exhaustruct // nothing asked yet
	manager := NewTeardownManager(
		&config.Config{Provider: "pve"},  //nolint:exhaustruct // only the provider is read
		&scaleProvider{compute: compute}, //nolint:exhaustruct // compute only
		nil,
		&TeardownOptions{BlocName: "lab"}, //nolint:exhaustruct // only the name is read
	)

	resources := []*ResourceToDelete{}
	manager.discoverComputeResources(context.Background(), buildTagFilter("lab"), &resources, logger.Get())

	assert.NoError(t, manager.unreadError())
	assert.Len(t, resources, 1)
}
