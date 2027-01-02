package bootstrap

import (
	"context"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// SetSleepFn replaces the package-level sleepFn. Call once from TestMain
// before parallel tests start to avoid data races on the shared variable.
func SetSleepFn(fn func(time.Duration)) {
	sleepFn = fn
}

// SetKnownHostsFile points the package at a known_hosts file for tests. Call
// once from TestMain before parallel tests start.
func SetKnownHostsFile(path string) {
	knownHostsFile = func() (string, error) { return path, nil }
}

// KnownHostsFile returns the known_hosts path the package uses.
func KnownHostsFile() (string, error) {
	return knownHostsFile()
}

// ForgetBastionHostKeys exposes forgetBastionHostKeys for testing.
func (m *Manager) ForgetBastionHostKeys(instance *cpi.Instance) {
	m.forgetBastionHostKeys(instance, m.options.BlocName+"-bastion")
}

// ReconcileArtifactsState exposes reconcileArtifactsState for testing.
func (m *Manager) ReconcileArtifactsState(ctx context.Context, existing *state.Resource, vmName string) error {
	return m.reconcileArtifactsState(ctx, existing, vmName)
}

// GetAvailabilityZone exposes getAvailabilityZone for testing.
func (m *Manager) GetAvailabilityZone(index int) string {
	return m.getAvailabilityZone(index)
}

// SlotForNamedIP exposes slotForNamedIP for testing.
func (m *Manager) SlotForNamedIP(subnetName, subnetCIDR, ipKey string, fallback int) int {
	return m.slotForNamedIP(subnetName, subnetCIDR, ipKey, fallback)
}

// UseVirtualSubnets exposes useVirtualSubnets for testing.
func (m *Manager) UseVirtualSubnets() bool {
	return m.useVirtualSubnets()
}

// UseVirtualSubnetsForPVE exposes useVirtualSubnetsForPVE for testing.
func (m *Manager) UseVirtualSubnetsForPVE() bool {
	return m.useVirtualSubnetsForPVE()
}

// SelectVirtualSubnetStrategyName exposes the selected subnet strategy's name
// for testing the factory mapping (provider/config -> strategy).
func (m *Manager) SelectVirtualSubnetStrategyName() string {
	return m.selectVirtualSubnetStrategy().name()
}

// ProviderUsesLocalKeypairs exposes providerUsesLocalKeypairs for testing.
func (m *Manager) ProviderUsesLocalKeypairs() bool {
	return m.providerUsesLocalKeypairs()
}

// ProviderDisplayName exposes providerDisplayName for testing.
func (m *Manager) ProviderDisplayName() string {
	return m.providerDisplayName()
}

// AdjustSubnetForProvider exposes adjustSubnetForProvider for testing.
func (m *Manager) AdjustSubnetForProvider(subnetID string) string {
	return m.adjustSubnetForProvider(subnetID)
}

// BastionStaticIPPrefix exposes bastionStaticIPPrefix for testing.
func (m *Manager) BastionStaticIPPrefix() int {
	return m.bastionStaticIPPrefix()
}

// HasSafe returns true when a vault Safe client is wired into the manager.
func (m *Manager) HasSafe() bool {
	return m.safe != nil
}

// StepDescriptor is a test-visible view of one bootstrap step.
type StepDescriptor struct {
	Name     string
	Category string
	Required bool
}

// StepNamesAndCategories exposes the ordered step list for testing.
func (m *Manager) StepNamesAndCategories() []StepDescriptor {
	steps := m.buildSteps()
	out := make([]StepDescriptor, 0, len(steps))

	for _, s := range steps {
		out = append(out, StepDescriptor{Name: s.name, Category: s.category, Required: s.required})
	}

	return out
}

// BastionFilteredStepNames exposes the steps `--bastion` keeps, for testing.
func (m *Manager) BastionFilteredStepNames() []string {
	steps := m.filterBastionSteps(m.buildSteps())
	out := make([]string, 0, len(steps))

	for _, s := range steps {
		out = append(out, s.name)
	}

	return out
}

// VolumeDescriptor is a test-visible view of one planned volume.
type VolumeDescriptor struct {
	Name   string
	SizeGB int
	Type   string
}

// PlannedVolumes exposes the dry-run volume preview for testing.
func (m *Manager) PlannedVolumes() []VolumeDescriptor {
	plan := &bootstrapPlan{}
	m.setupVolumesPlan(plan)

	out := make([]VolumeDescriptor, 0, len(plan.Volumes))
	for _, v := range plan.Volumes {
		out = append(out, VolumeDescriptor{Name: v.Name, SizeGB: v.SizeGB, Type: v.Type})
	}

	return out
}

// BastionDataDiskSpec exposes bastionDataDiskSpec for testing.
func (m *Manager) BastionDataDiskSpec() *cpi.DataDiskSpec {
	return m.bastionDataDiskSpec()
}

// ShowsVolumesInPlan exposes shouldShowVolumes for testing.
func (m *Manager) ShowsVolumesInPlan() bool {
	return m.shouldShowVolumes()
}

// AttachArtifactsDataVolume exposes attachArtifactsDataVolume for testing.
func (m *Manager) AttachArtifactsDataVolume(ctx context.Context, instanceID, vmName string) (*cpi.Volume, error) {
	return m.attachArtifactsDataVolume(ctx, instanceID, vmName)
}
