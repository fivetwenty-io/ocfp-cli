package vault

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
)

// ErrNoSealStatus is returned for a server that answers without the fields
// of a seal status, so it is not a vault.
var ErrNoSealStatus = errors.New("the server did not answer with a seal status")

// SealStatus is what a bloc's vault says of its own seal. Inception is true
// for the bloc's inception vault, and false for its management vault.
type SealStatus struct {
	Inception   bool
	Initialized bool
	Sealed      bool

	// Shamir says that people's key shares open the vault. A vault with any
	// other seal opens itself, with a key it gets from elsewhere.
	Shamir bool

	// Shares is how many unseal shares the vault's key was split into,
	// Threshold how many of them open it, and Progress how many the vault
	// has taken since it was last sealed.
	Shares, Threshold, Progress int
}

// BlocSealStatus reads the seal status of the vault that NewClientForBloc
// would use for the bloc. The endpoint needs no token, so the request
// carries none.
func BlocSealStatus(ctx context.Context, blocName string) (SealStatus, error) {
	cfg, err := resolveBlocVaultConfig(blocName)
	if err != nil {
		return SealStatus{}, err
	}

	if cfg.Token == "" {
		return SealStatus{}, ErrNoBlocForVaultTarget
	}

	cfg.Token = ""

	client, err := createAndConfigureVaultClient(createVaultAPIConfig(cfg), cfg)
	if err != nil {
		return SealStatus{}, err
	}

	// The API client takes VAULT_TOKEN from the environment on its own.
	client.ClearToken()

	got, err := client.Sys().SealStatusWithContext(ctx)
	if err != nil {
		return SealStatus{}, fmt.Errorf("read the seal status: %w", err)
	}

	if got == nil || got.Type == "" {
		return SealStatus{}, ErrNoSealStatus
	}

	inception, err := inceptionAddress(blocName, cfg.Address)
	if err != nil {
		return SealStatus{}, err
	}

	return SealStatus{
		Inception:   inception,
		Initialized: got.Initialized,
		Sealed:      got.Sealed,
		Shamir:      got.Type == "shamir",
		Shares:      got.N,
		Threshold:   got.T,
		Progress:    got.Progress,
	}, nil
}

// inceptionAddress reports whether address is the bloc's inception vault.
// The bloc's own safe targets say which vault an address is, and an address
// that neither one names is the inception vault when it is on this host.
func inceptionAddress(blocName, address string) (bool, error) {
	names, err := BlocSafeTargetNames(blocName)
	if err != nil {
		return false, err
	}

	for _, name := range names {
		if addr, _, _, err := readSafeConfigTarget(name); err == nil && addr == address {
			return name == blocName+InceptionTargetSuffix, nil
		}
	}

	u, err := url.Parse(address)
	if err != nil {
		return false, nil //nolint:nilerr // an address that is no URL is not the inception vault's
	}

	ip := net.ParseIP(u.Hostname())

	return u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()), nil
}
