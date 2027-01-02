package bootstrap

import "context"

// AttachBastionPublicIP exposes attachBastionPublicIP for testing.
func (m *Manager) AttachBastionPublicIP(ctx context.Context, instanceID, bastionName string) error {
	return m.attachBastionPublicIP(ctx, instanceID, bastionName)
}
