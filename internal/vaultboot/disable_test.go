package vaultboot

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	isEnabledLine = "systemctl is-enabled ocfp-vault@ocfp-lab-drgao.service"
	disableLine   = "sudo -n systemctl disable ocfp-vault@ocfp-lab-drgao.service"
)

// disableRunner answers is-enabled with state and stateErr, answers the
// disable with disableErr, and records every command.
type disableRunner struct {
	state      string
	stateErr   error
	disableErr error
	lines      []string
}

func (r *disableRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	r.lines = append(r.lines, line)

	if line == isEnabledLine {
		return []byte(r.state), r.stateErr
	}

	return nil, r.disableErr
}

func TestDisable_DisablesAnEnabledUnitWithoutStoppingIt(t *testing.T) {
	t.Parallel()

	for _, state := range []string{"enabled", "enabled-runtime"} {
		r := &disableRunner{state: state + "\n"}

		disabled, err := Disable(context.Background(), "ocfp-lab-drgao", r.run)
		require.NoError(t, err)
		assert.True(t, disabled)
		assert.Equal(t, []string{isEnabledLine, disableLine}, r.lines)
	}
}

func TestDisable_LeavesAUnitThatIsNotEnabledAlone(t *testing.T) {
	t.Parallel()

	for name, r := range map[string]*disableRunner{
		"disabled":     {state: "disabled\n", stateErr: errors.New("exit status 1")},
		"not found":    {state: "not-found\n", stateErr: errors.New("exit status 4")},
		"masked":       {state: "masked\n", stateErr: errors.New("exit status 1")},
		"no systemctl": {stateErr: fmt.Errorf("systemctl failed: %w", exec.ErrNotFound)},
		// An older systemd names a missing unit only on standard error.
		"no unit file": {stateErr: fmt.Errorf("systemctl failed: %w", &exec.ExitError{
			Stderr: []byte("Failed to get unit file state for ocfp-vault@ocfp-lab-drgao.service: No such file or directory\n"),
		})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			disabled, err := Disable(context.Background(), "ocfp-lab-drgao", r.run)
			require.NoError(t, err)
			assert.False(t, disabled)
			assert.Equal(t, []string{isEnabledLine}, r.lines)
		})
	}
}

// An answer that does not say whether the unit is enabled is not taken for
// a unit that is off.
func TestDisable_ReportsAStateItCannotRead(t *testing.T) {
	t.Parallel()

	for name, r := range map[string]*disableRunner{
		"no answer": {},
		"the bus is down": {stateErr: fmt.Errorf("systemctl failed: %w", &exec.ExitError{
			Stderr: []byte("Failed to connect to bus: Connection refused\n"),
		})},
		"canceled": {stateErr: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Disable(context.Background(), "ocfp-lab-drgao", r.run)
			require.ErrorIs(t, err, ErrStateUnknown)
			assert.Equal(t, []string{isEnabledLine}, r.lines)

			if r.stateErr != nil {
				assert.ErrorIs(t, err, r.stateErr)
			}
		})
	}
}

func TestDisable_ReportsAFailedDisableAndTheFixByHand(t *testing.T) {
	t.Parallel()

	r := &disableRunner{state: "enabled\n", disableErr: errors.New("a password is required")}

	disabled, err := Disable(context.Background(), "ocfp-lab-drgao", r.run)
	require.ErrorIs(t, err, r.disableErr)
	assert.False(t, disabled)
	assert.Contains(t, err.Error(), "'sudo systemctl disable ocfp-vault@ocfp-lab-drgao.service'")
}

func TestDisable_RejectsABlocTheUnitCannotName(t *testing.T) {
	t.Parallel()

	r := &disableRunner{}

	_, err := Disable(context.Background(), "bad/bloc", r.run)
	require.ErrorIs(t, err, ErrInvalidBloc)
	assert.Empty(t, r.lines)
}
