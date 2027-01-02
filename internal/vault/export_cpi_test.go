package vault

// ConfigureCPI lets a test outside the package write the CPI record.
func (p *PVEVaultProvider) ConfigureCPI(envType string) error { return p.configureCPI(envType) }
