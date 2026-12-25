package blocenv

// The refusals of the Proxmox VE foundation check. Each one is stable, so a
// failed job's code says what is left to prepare, and none of them ever
// changes once it ships.
const (
	// CodePVEConfigMissing is a bloc that this host's enrollment does not
	// name, or whose config cannot be loaded or does not say how to reach
	// Proxmox VE.
	CodePVEConfigMissing = "PVE_CONFIG_MISSING"

	// CodePVETokenRefused is a token that Proxmox VE does not accept.
	CodePVETokenRefused = "PVE_TOKEN_REFUSED" //nolint:gosec // a refusal's code, not a credential

	// CodePVEPrivilegesMissing is a token that lacks a privilege the CPI
	// needs. The message names each one.
	CodePVEPrivilegesMissing = "PVE_PRIVILEGES_MISSING"

	// CodePVEFirewallOff is a datacenter firewall that is not enabled.
	CodePVEFirewallOff = "PVE_FIREWALL_OFF"

	// CodePVECheckFailed is a read of Proxmox VE that failed, which says
	// nothing about what is prepared.
	CodePVECheckFailed = "PVE_CHECK_FAILED"
)
