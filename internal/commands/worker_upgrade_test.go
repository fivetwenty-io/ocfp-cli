package commands

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// Upgrade refuses a missing directory, then a caller who isn't root, before
// it reads anything.
func TestWorkerUpgrade_Refusals(t *testing.T) {
	t.Parallel()

	run := func(args ...string) error {
		cmd := NewWorkerCmd()
		cmd.SetArgs(append([]string{"upgrade"}, args...))
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})

		return cmd.Execute()
	}

	require.ErrorIs(t, run(), errUpgradeNeedsFrom)
	require.Error(t, run("--force", "--from", t.TempDir()), "there is no way to force an upgrade over a running job")
	require.Error(t, run("a-directory"))

	if os.Geteuid() == 0 {
		t.Skip("the test runs as root, so the refusal can't be seen")
	}

	require.ErrorIs(t, run("--from", t.TempDir()), errNotRoot)
}

func TestWorkerUpgrade_SaysWhatHappened(t *testing.T) {
	t.Parallel()

	for want, u := range map[string]workerunit.Upgraded{
		"Upgraded the bloc worker from 1.4.0 to 1.5.0, and it is connected to its managing system.\n": {Version: "1.5.0", From: "1.4.0"},
		"The bloc worker 1.5.0 is installed already, so upgrade changed nothing.\n":                   {Version: "1.5.0", Already: true},
		"An earlier upgrade had stopped partway. The bloc worker is at 1.4.0 now.\n":                  {Version: "1.4.0", Settled: true},
	} {
		var out bytes.Buffer

		require.NoError(t, writeUpgraded(&out, u, false))
		assert.Equal(t, want, out.String())
	}

	var out bytes.Buffer

	require.NoError(t, writeUpgraded(&out, workerunit.Upgraded{Version: "1.5.0", From: "1.4.0"}, true))
	assert.JSONEq(t, `{"version":"1.5.0","from":"1.4.0"}`, out.String())
}

// The help says what the worker's managing system must have built, and
// names no product.
func TestWorkerUpgrade_Help(t *testing.T) {
	t.Parallel()

	long := strings.Join(strings.Fields(newWorkerUpgradeCmd().Long), " ")
	assert.Contains(t, long, "A worker built before this feature never reports its connection")
	assert.Contains(t, long, "refuses while the worker runs a job")
}
