package vault

// BlocVaultAddress returns the address of the vault that holds bloc's
// secrets, resolved in the same order as NewClientForBloc resolves it: an
// explicit VAULT_ADDR first, then the bloc's own safe targets. It reads no
// token and makes no call to the vault, so a caller can compare the
// address with what another tool will use before anything is written.
func BlocVaultAddress(bloc string) (string, error) {
	cfg, err := resolveBlocVaultConfig(bloc)
	if err != nil {
		return "", err
	}

	return cfg.Address, nil
}

// CurrentSafeTargetAddress returns the address of safe's current target,
// which is the vault that Genesis uses for a deployment repository that
// names no secrets provider of its own.
func CurrentSafeTargetAddress() (string, error) {
	addr, _, _, err := readSafeConfig()

	return addr, err
}
