package jobexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// blocConfigState is the directory under ocfp's state home that holds the
// lock of the host's config file.
const blocConfigState = "bloc-config"

// lockConfigFile takes the lock of the host's config file, and returns what
// gives it back. Each verb that writes the file holds it from before it
// reads the file until it has replaced it, so no verb writes over another's
// change. It waits a moment for a holder, and then refuses with
// CodeBlocConfigBusy. A verb that holds a lock of its own takes this one
// second.
func lockConfigFile(ctx context.Context, stateHome string) (func(), error) {
	dir := filepath.Join(stateHome, blocConfigState)

	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return nil, stepFailed(fmt.Errorf("make the state directory of the config file's lock: %w", err))
	}

	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the lock under ocfp's own state home
	if err != nil {
		return nil, stepFailed(fmt.Errorf("open the config file's lock: %w", err))
	}

	err = lockServices(ctx, f)
	if err != nil {
		_ = f.Close()

		return nil, mgmtenv.Refuse(blocenv.CodeBlocConfigBusy, "another job is changing the config file; try again when it ends")
	}

	return func() { unlockClose(f) }, nil
}

// LockHostConfigFile takes the same lock for a command that a person runs
// and that writes the config file.
func LockHostConfigFile(ctx context.Context) (func(), error) {
	return lockConfigFile(ctx, config.StateHome())
}
