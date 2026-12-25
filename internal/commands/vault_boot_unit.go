package commands

import (
	"context"
	"errors"

	"go.uber.org/zap"

	"github.com/fivetwenty-io/ocfp-cli/internal/vaultboot"
)

// disableVaultBootUnit disables the bloc's ocfp-vault@<bloc>.service, which
// bastion init enables so a reboot brings the inception vault back. Once the
// vault is archived there is nothing for the unit to bring back.
//
// vaultboot.Disable does the work. A unit whose state cannot be read is left
// alone, because once the vault is archived the unit has nothing to start.
func disableVaultBootUnit(ctx context.Context, bloc string, log *zap.SugaredLogger) error {
	if bloc == "" {
		return nil
	}

	disabled, err := vaultboot.Disable(ctx, bloc, func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return vaultOps.run(ctx, cleanupCommand{name: name, args: args})
	})

	switch {
	case errors.Is(err, vaultboot.ErrStateUnknown):
		log.Debugw("Inception vault boot unit's state is unknown, so it is left alone", "bloc", bloc, "error", err)

		return nil
	case err != nil:
		return err
	case !disabled:
		log.Debugw("Inception vault boot unit is not enabled, so there is nothing to disable", "bloc", bloc)
	default:
		log.Infow("Inception vault boot unit disabled", "bloc", bloc)
	}

	return nil
}
