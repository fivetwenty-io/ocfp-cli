package vaultboot

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const retireBloc = "ocfp-lab-drgao"

// readRecord runs the real command under sh with the environment env, and
// parses what it prints.
func readRecord(t *testing.T, env ...string) (RetireRecord, error) {
	t.Helper()

	command, err := RetireRecordCommand(retireBloc)
	require.NoError(t, err)

	cmd := exec.Command("sh", "-c", command) //nolint:gosec // the command under test
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)

	out, err := cmd.Output()
	require.NoError(t, err)

	return ParseRetireRecord(string(out))
}

// recordIn returns the record's path under the state home, with its
// directory made.
func recordIn(t *testing.T, stateHome string) string {
	t.Helper()

	dir := filepath.Join(stateHome, "vault", retireBloc+"-mgmt")
	require.NoError(t, os.MkdirAll(dir, 0o700))

	return filepath.Join(dir, "inception-decommissioned")
}

func TestRetireRecord_ReadsTheRecordWhereStateHomePutsIt(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ env, under string }{
		"OCFP_HOME":      {"OCFP_HOME=", ""},
		"XDG_STATE_HOME": {"XDG_STATE_HOME=", "ocfp"},
		"HOME":           {"HOME=", ".local/state/ocfp"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			home := t.TempDir()

			rec, err := readRecord(t, tc.env+home)
			require.NoError(t, err)
			assert.False(t, rec.Retired, "a bloc with no state was never retired")

			path := recordIn(t, filepath.Join(home, tc.under))

			rec, err = readRecord(t, tc.env+home)
			require.NoError(t, err)
			assert.False(t, rec.Retired, "a mgmt vault with no record was never retired")

			require.NoError(t, os.WriteFile(path, []byte("{\n  \"stopped_at\": \"2026-12-24T10:00:00Z\",\n  \"matched\": 9\n}\n"), 0o600))

			rec, err = readRecord(t, tc.env+home)
			require.NoError(t, err)
			assert.Equal(t, RetireRecord{Retired: true, StoppedAt: "2026-12-24T10:00:00Z"}, rec)
		})
	}
}

func TestRetireRecord_ExistsWithoutATime(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	require.NoError(t, os.WriteFile(recordIn(t, home), []byte(`{"stopped_at":"soon"}`), 0o600))

	rec, err := readRecord(t, "OCFP_HOME="+home)
	require.NoError(t, err)
	assert.Equal(t, RetireRecord{Retired: true}, rec)
}

// A record that is there and cannot be read never counts as absent, since
// that would start a vault that was retired.
func TestRetireRecord_UnreadableIsNeverAbsent(t *testing.T) {
	t.Parallel()

	for name, breakIt := range map[string]func(t *testing.T, path string){
		"empty": func(t *testing.T, path string) { t.Helper(); require.NoError(t, os.WriteFile(path, nil, 0o600)) },
		"not JSON": func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.WriteFile(path, []byte("yes"), 0o600))
		},
		"directory": func(t *testing.T, path string) { t.Helper(); require.NoError(t, os.Mkdir(path, 0o700)) },
		"dangling link": func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.Symlink(filepath.Join(filepath.Dir(path), "gone"), path))
		},
		"too long": func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.WriteFile(path, []byte(`{"stopped_at":"`+strings.Repeat("a", 70<<10)+`"}`), 0o600))
		},
		"mode": func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o000))
		},
		"directory mode": func(t *testing.T, path string) {
			t.Helper()

			dir := filepath.Dir(path)
			require.NoError(t, os.Chmod(dir, 0o000))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // lets the test's directory be removed
		},
		"state home is a file": func(t *testing.T, path string) {
			t.Helper()

			dir := filepath.Dir(path)
			require.NoError(t, os.Remove(dir))
			require.NoError(t, os.WriteFile(dir, nil, 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if os.Geteuid() == 0 && strings.HasSuffix(name, "mode") {
				t.Skip("root reads a file whatever its mode")
			}

			home := t.TempDir()
			path := recordIn(t, home)
			breakIt(t, path)

			_, err := readRecord(t, "OCFP_HOME="+home)

			var unreadable *RetireRecordError

			require.ErrorAs(t, err, &unreadable)
			assert.Equal(t, path, unreadable.Path)
			assert.NotEmpty(t, unreadable.Reason)
			assert.True(t, unreadable.FinalStep())
		})
	}
}

func TestParseRetireRecord_TakesTheLastAnswer(t *testing.T) {
	t.Parallel()

	rec, err := ParseRetireRecord("Welcome\nocfp-retire-record absent L2E= \r\n")
	require.NoError(t, err)
	assert.False(t, rec.Retired)

	for _, out := range []string{"", "Welcome\n", "ocfp-retire-record absent", "say ocfp-retire-record absent L2E= \n", "ocfp-retire-record present L2E= %%\n"} {
		var unreadable *RetireRecordError

		_, err := ParseRetireRecord(out)
		require.ErrorAs(t, err, &unreadable, "%q", out)
	}
}

func TestRetireRecordCommand_RefusesABlocItCannotName(t *testing.T) {
	t.Parallel()

	_, err := RetireRecordCommand(`x"; reboot; "`)
	require.ErrorIs(t, err, ErrInvalidBloc)
}
