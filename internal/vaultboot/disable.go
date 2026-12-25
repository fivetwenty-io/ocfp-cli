package vaultboot

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// ErrStateUnknown reports that systemctl did not say whether a bloc's
// instance is enabled, so it may still start at the next boot.
var ErrStateUnknown = errors.New("cannot tell whether the inception vault boot unit is enabled")

// noUnitFile is what an older systemctl writes to standard error, with
// nothing on standard output, for a unit that has no unit file.
const noUnitFile = "No such file or directory"

// Runner runs one command and returns its standard output. Its error wraps
// the one exec.Cmd.Output returned, so a missing command and a command's
// standard error can both be told from it.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Disable disables bloc's instance of the unit, so the inception vault no
// longer comes back when the host boots, and reports whether the instance
// was enabled.
//
// It never stops the instance, and it leaves the unit's files in place. An
// instance that is not enabled, or a host without systemctl, such as a
// workstation, is left alone. sudo runs with -n, so a sudo that wants a
// password fails at once instead of waiting for an answer nobody gives.
func Disable(ctx context.Context, bloc string, run Runner) (bool, error) {
	unit, err := UnitName(bloc)
	if err != nil {
		return false, err
	}

	out, err := run(ctx, "systemctl", "is-enabled", unit)

	switch state := strings.TrimSpace(string(out)); {
	case state == "enabled", state == "enabled-runtime":
	case state != "", errors.Is(err, exec.ErrNotFound), lacksUnitFile(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("%w: systemctl is-enabled %s: %w", ErrStateUnknown, unit, err)
	default:
		return false, fmt.Errorf("%w: systemctl is-enabled %s gave no answer", ErrStateUnknown, unit)
	}

	_, err = run(ctx, "sudo", "-n", "systemctl", "disable", unit)
	if err != nil {
		return false, fmt.Errorf("disabling %s: %w; disable it by hand with 'sudo systemctl disable %s'", unit, err, unit)
	}

	return true, nil
}

// lacksUnitFile reports whether err is a systemctl that found no unit file.
func lacksUnitFile(err error) bool {
	var exit *exec.ExitError

	return errors.As(err, &exit) && strings.Contains(string(exit.Stderr), noUnitFile)
}
