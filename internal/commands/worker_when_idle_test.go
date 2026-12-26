package commands

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// idleStub answers WhenIdle with err, or runs the function when err is nil.
type idleStub struct {
	err error
	uid int
}

func (s *idleStub) WhenIdle(ctx context.Context, uid int, run func(context.Context) error) error {
	s.uid = uid
	if s.err != nil {
		return s.err
	}

	return run(ctx)
}

func TestWorkerWhenIdle_RunsTheCommand(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer

	stub := &idleStub{}

	err := runWhenIdle(context.Background(), stub, []string{"bash", "-c", "echo changed; echo why >&2"}, &out, &errOut)
	require.NoError(t, err)
	assert.Equal(t, "changed\n", out.String())
	assert.Equal(t, "why\n", errOut.String())
	assert.Equal(t, os.Getuid(), stub.uid, "the lock is the caller's own")

	out.Reset()

	err = runWhenIdle(context.Background(), stub, []string{"bash", "-c", "echo partly; exit 4"}, &out, &errOut)
	require.Error(t, err)
	assert.Equal(t, 4, ExitCode(err))
	assert.Equal(t, "partly\n", out.String(), "a failed command's output is printed too")
}

// A running job or upgrade is an answer and not a failure, because the
// caller goes on without the change.
func TestWorkerWhenIdle_SaysWhyItRanNothing(t *testing.T) {
	t.Parallel()

	ran := filepath.Join(t.TempDir(), "ran")

	for _, busy := range []error{workerunit.ErrWorkerBusy, workerunit.ErrUpgradeRunning} {
		var out bytes.Buffer

		err := runWhenIdle(context.Background(), &idleStub{err: busy}, []string{"touch", ran}, &out, &bytes.Buffer{})
		require.NoError(t, err)
		assert.Equal(t, workerunit.BusyLine(busy)+"\n", out.String())
		assert.NotEmpty(t, workerunit.ParseBusy(out.String()))
	}

	other := errors.New("the lock can't be read")

	var out bytes.Buffer

	err := runWhenIdle(context.Background(), &idleStub{err: other}, []string{"touch", ran}, &out, &bytes.Buffer{})
	require.ErrorIs(t, err, other)
	assert.Empty(t, out.String())
	assert.NoFileExists(t, ran)
}

// The probe looks for this command's name in its help, and an ocfp that
// predates it prints its parent's help, which must not name it.
func TestWorkerWhenIdle_IsFoundByItsHelp(t *testing.T) {
	t.Parallel()

	help := func(args ...string) string {
		var out bytes.Buffer

		cmd := NewWorkerCmd()
		cmd.SetArgs(append(args, "--help"))
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		require.NoError(t, cmd.Execute())

		return out.String()
	}

	assert.Contains(t, help("when-idle"), "when-idle --")
	assert.NotContains(t, help(), "when-idle")

	cmd := NewWorkerCmd()
	cmd.SetArgs([]string{"when-idle"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.Error(t, cmd.Execute(), "it needs a command to run")
}
