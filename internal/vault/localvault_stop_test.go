package vault

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStopLocalInceptionStopsOnlyTheBlocsSession(t *testing.T) {
	recorded := captureLocalCommands(t)
	t.Cleanup(SetSleepFn(func(time.Duration) {}))

	err := StopLocalInception(context.Background(), "ocfp-lab-drgao")
	require.NoError(t, err)

	assert.Equal(t, []string{
		"tmux send-keys -t ocfp-lab-drgao-inception-vault C-c",
		"tmux kill-session -t ocfp-lab-drgao-inception-vault",
	}, *recorded)
}

func TestStopLocalInceptionKeepsTheTargetsTheDataAndSiblingBlocs(t *testing.T) {
	recorded := captureLocalCommands(t)
	t.Cleanup(SetSleepFn(func(time.Duration) {}))

	err := StopLocalInception(context.Background(), "ocfp-lab-drgao")
	require.NoError(t, err)

	joined := strings.Join(*recorded, "\n")
	for _, never := range []string{"safe target delete", "rm ", "pkill", strconv.Itoa(config.InceptionVaultPort("ocfp-lab-drhu"))} {
		assert.NotContains(t, joined, never)
	}
}

func TestStopLocalInceptionGoesOnWhenTheSessionIsGone(t *testing.T) {
	isolateLocalHome(t)
	t.Cleanup(SetSleepFn(func(time.Duration) {}))

	var recorded []string

	original := runLocalCommand
	runLocalCommand = func(_ context.Context, name string, args ...string) error {
		recorded = append(recorded, name+" "+strings.Join(args, " "))

		return assert.AnError
	}

	t.Cleanup(func() { runLocalCommand = original })

	originalOutput := localCommandOutput
	localCommandOutput = func(context.Context, string, ...string) ([]byte, error) { return nil, errLsofFoundNothing }

	t.Cleanup(func() { localCommandOutput = originalOutput })

	require.NoError(t, StopLocalInception(context.Background(), "ocfp-lab-drgao"))
	assert.Len(t, recorded, 2)
}

func TestStopLocalInceptionRefusesABlankOrInvalidBloc(t *testing.T) {
	recorded := captureLocalCommands(t)

	for _, bloc := range []string{"", "bad bloc; rm -rf /"} {
		require.Error(t, StopLocalInception(context.Background(), bloc), bloc)
	}

	assert.Empty(t, *recorded)
}
