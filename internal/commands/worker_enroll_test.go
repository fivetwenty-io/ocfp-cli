package commands

import (
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// The root steps refuse to run without root, before they read anything.
func TestWorkerEnroll_RootStepsNeedRoot(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("the test runs as root, so the refusal can't be seen")
	}

	for _, args := range [][]string{{"enroll", "prepare"}} {
		cmd := NewWorkerCmd()
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})

		require.ErrorIs(t, cmd.Execute(), errNotRoot, args)
	}
}
