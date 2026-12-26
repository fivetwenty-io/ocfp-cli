//go:build unix

package workerunit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
)

// ownerDir makes the owner record's directory as bastion init does and
// returns a store over it, whose shared lock is the one every job holds.
func (h *harness) ownerDir() *ownerrecord.DirStore {
	h.t.Helper()

	require.NoError(h.t, os.MkdirAll(h.path(ownerrecord.DefaultDir), 0o750))

	return ownerrecord.NewDirStore(h.path(ownerrecord.DefaultDir))
}

// No job starts while WhenIdle runs its function, and jobs start again
// once it is done, whether the function failed or not.
func TestWhenIdle_KeepsJobsOutWhileItRuns(t *testing.T) {
	t.Parallel()

	for _, want := range []error{nil, errors.New("the change failed")} {
		h := newHarness(t)
		store := h.ownerDir()
		ran := 0

		err := h.host.WhenIdle(context.Background(), os.Getuid(), func(context.Context) error {
			ran++

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()

			_, lerr := store.RLock(ctx)
			require.ErrorIs(t, lerr, context.DeadlineExceeded, "a job got in")

			return want
		})
		require.ErrorIs(t, err, want)
		assert.Equal(t, 1, ran)

		free, err := store.RLock(context.Background())
		require.NoError(t, err)
		require.NoError(t, free())
	}
}

func TestWhenIdle_RunsNothingBesideAJob(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.upgrade.lockWait = 50 * time.Millisecond

	free, err := h.ownerDir().RLock(context.Background())
	require.NoError(t, err)

	err = h.host.WhenIdle(context.Background(), os.Getuid(), mustNotRun(t))
	require.ErrorIs(t, err, ErrWorkerBusy)

	require.NoError(t, free())

	ran := false

	require.NoError(t, h.host.WhenIdle(context.Background(), os.Getuid(), func(context.Context) error {
		ran = true

		return nil
	}))
	assert.True(t, ran, "it runs once the job has ended")
}

// An upgrade holds the same lock as a job does, so WhenIdle tells the two
// apart and never blames a job that isn't there.
func TestWhenIdle_NamesARunningUpgrade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.upgrade.lockWait = 50 * time.Millisecond

	unlock, err := lockDir(h.path(EtcDir))
	require.NoError(t, err)

	defer unlock()

	free, err := h.ownerDir().LockQuiet(context.Background(), os.Getuid())
	require.NoError(t, err)

	defer func() { _ = free() }()

	err = h.host.WhenIdle(context.Background(), os.Getuid(), mustNotRun(t))
	require.ErrorIs(t, err, ErrUpgradeRunning)
}

// A bastion with no owner record's directory has no worker and runs no
// job, so the function runs, and nothing is made in the directory's place.
func TestWhenIdle_RunsOnABastionWithNoWorker(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	ran := false

	require.NoError(t, h.host.WhenIdle(context.Background(), os.Getuid(), func(context.Context) error {
		ran = true

		return nil
	}))
	assert.True(t, ran)
	assert.False(t, h.exists(ownerrecord.DefaultDir))
}

// A lock that can't be read might be a running job's, so nothing runs, and
// the refusal is not the one for a running job.
func TestWhenIdle_RefusesALockItCannotRead(t *testing.T) {
	t.Parallel()

	for name, spoil := range map[string]func(t *testing.T, dir string){
		"a lock that is a directory": func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.Mkdir(filepath.Join(dir, ownerrecord.LockFile), 0o700))
		},
		"a directory others can write": func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.Chmod(dir, 0o777)) // #nosec G302 -- the unsafe mode under test
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.ownerDir()
			spoil(t, h.path(ownerrecord.DefaultDir))

			err := h.host.WhenIdle(context.Background(), os.Getuid(), mustNotRun(t))
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrWorkerBusy)
			assert.Contains(t, err.Error(), "checking for a running job, so nothing changed")
		})
	}
}

func mustNotRun(t *testing.T) func(context.Context) error {
	t.Helper()

	return func(context.Context) error {
		t.Error("the function ran")

		return nil
	}
}

func TestParseBusy(t *testing.T) {
	t.Parallel()

	for out, want := range map[string]string{
		"":                       "",
		"worker-change: unit\n":  "",
		"echo worker-busy: job":  "",
		"worker-busy: job\n":     BusyJob,
		"hi\nworker-busy: job\r": BusyJob,
		"worker-busy: upgrade":   BusyUpgrade,
	} {
		assert.Equal(t, want, ParseBusy(out), "%q", out)
	}

	assert.Equal(t, BusyJob, ParseBusy(BusyLine(ErrWorkerBusy)))
	assert.Equal(t, BusyUpgrade, ParseBusy(BusyLine(ErrUpgradeRunning)))
	assert.Empty(t, BusyLine(errors.New("another trouble")))
}

// UpdateCommand holds every step's own script, in order, and the restart,
// inside the one command that when-idle runs.
func TestUpdateCommand(t *testing.T) {
	t.Parallel()

	probe := Probe{User: "ubuntu", Group: "ubuntu", Home: "/home/ubuntu"}

	cmd, err := UpdateCommand(testBloc, probe)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(cmd, RemoteOCFP+" --no-log worker when-idle -- bash -c '"), cmd)
	assert.Equal(t, 2, strings.Count(cmd, "'"), "the script holds no single quote")

	rec, err := NewRecord(testBloc, probe.User)
	require.NoError(t, err)
	unit, err := Render(testBloc, UnitParams{User: probe.User, Home: probe.Home})
	require.NoError(t, err)

	at := 0

	for _, build := range []func() (string, error){
		func() (string, error) { return DirectoryCommand(testBloc, probe) },
		func() (string, error) { return LoopbackCommand(testBloc) },
		func() (string, error) { return RecordCommand(testBloc, rec) },
		func() (string, error) { return InstallCommand(testBloc, unit) },
		func() (string, error) { return RestartCommand(testBloc) },
	} {
		step, err := build()
		require.NoError(t, err)

		step = strings.TrimSuffix(strings.TrimPrefix(step, "bash -c '"), "'")
		next := strings.Index(cmd[at:], step)
		require.GreaterOrEqual(t, next, 0, step)
		at += next + len(step)
	}

	_, body, _ := strings.Cut(strings.TrimSuffix(cmd, "'"), "bash -c '")
	out, err := exec.CommandContext(t.Context(), "bash", "-n", "-c", body).CombinedOutput()
	require.NoError(t, err, "%s", out)

	_, err = UpdateCommand("bad/bloc", probe)
	require.ErrorIs(t, err, ErrInvalidBloc)
	_, err = UpdateCommand(testBloc, Probe{User: "root", Group: "root", Home: "/root"})
	require.ErrorIs(t, err, ErrInvalidUnitParams)
}

// The update's script restarts the worker only when a step changed
// something, and a failed step ends it there and is named.
func TestUpdateScript_RestartsOnlyAfterAChange(t *testing.T) {
	t.Parallel()

	const (
		quiet  = "bash -c 'set -euo pipefail\necho all quiet'"
		change = "bash -c 'set -euo pipefail\necho \"" + ChangeMarker + " unit\"'"
		broken = "bash -c 'set -euo pipefail\necho \"" + ChangeMarker + " unit\"\nfalse\necho went on'"
	)

	for name, tc := range map[string]struct {
		steps  []string
		want   string
		failed string
	}{
		"nothing changed":  {steps: []string{quiet, quiet}, want: "all quiet\nall quiet\n"},
		"the first change": {steps: []string{change, quiet}, want: ChangeMarker + " unit\nall quiet\nrestarted\n"},
		"the last change":  {steps: []string{quiet, change}, want: "all quiet\n" + ChangeMarker + " unit\nrestarted\n"},
		"a failed step":    {steps: []string{quiet, broken, quiet}, want: "all quiet\n" + ChangeMarker + " unit\n", failed: "step 1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var steps []updateStep
			for i, cmd := range tc.steps {
				steps = append(steps, updateStep{what: "step " + string(rune('0'+i)), cmd: cmd})
			}

			cmd, err := updateScript(steps, "echo restarted")
			require.NoError(t, err)

			tmp := t.TempDir()
			body := strings.TrimSuffix(strings.TrimPrefix(cmd, "bash -c '"), "'")

			var out, errOut strings.Builder

			c := exec.CommandContext(t.Context(), "bash", "-c", body)
			c.Env = append(os.Environ(), "TMPDIR="+tmp)
			c.Stdout, c.Stderr = &out, &errOut

			err = c.Run()
			assert.Equal(t, tc.want, out.String())

			if tc.failed == "" {
				require.NoError(t, err, errOut.String())
				assert.Empty(t, errOut.String())
			} else {
				require.Error(t, err)
				assert.Contains(t, errOut.String(), "failed while "+tc.failed)
			}

			left, err := os.ReadDir(tmp)
			require.NoError(t, err)
			assert.Empty(t, left, "the script leaves no file behind")
		})
	}
}
