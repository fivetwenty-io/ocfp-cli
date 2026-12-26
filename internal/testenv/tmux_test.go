package testenv_test

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/testenv"
)

// tmuxVictimEnv marks the run of this test binary that makes a session on
// a server of its own and waits to be killed.
const tmuxVictimEnv = "OCFP_TEST_TMUX_VICTIM"

// privateSocket returns the run's tmux socket, and stops the test before
// it runs any tmux command when tmux would not use it.
func privateSocket(t *testing.T) string {
	t.Helper()

	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}

	socket := os.Getenv(testenv.TmuxSocketEnv)
	if socket == "" {
		t.Fatal("the test run has no tmux server of its own")
	}

	found, err := exec.LookPath("tmux")
	if err != nil || filepath.Dir(filepath.Dir(found)) != filepath.Dir(socket) {
		t.Fatalf("tmux on PATH is %q, which is not the run's own (%v)", found, err)
	}

	return socket
}

func tmux(t *testing.T, args ...string) (string, error) {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "tmux", args...).CombinedOutput() // #nosec G204 -- fixed test arguments

	return strings.TrimSpace(string(out)), err
}

// A tmux command a test runs reaches the run's own server, whatever TMUX
// and HOME say, so a session the test makes can never be, or be taken
// for, one of the developer's.
func TestTmuxRunsOnAServerOfItsOwn(t *testing.T) {
	socket := privateSocket(t)

	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMUX", "/nonexistent/socket,1,0")

	if out, err := tmux(t, "new-session", "-d", "-s", "ocfp"); err != nil {
		t.Fatalf("new-session: %v: %s", err, out)
	}

	t.Cleanup(func() { _, _ = tmux(t, "kill-server") })

	got, err := tmux(t, "display-message", "-p", "-t", "ocfp", "#{socket_path}")
	if err != nil {
		t.Fatalf("display-message: %v: %s", err, got)
	}

	// The temporary directory is behind a link on macOS.
	want, err := filepath.EvalSymlinks(socket)
	if err != nil {
		t.Fatal(err)
	}

	if resolved, err := filepath.EvalSymlinks(got); err != nil || resolved != want {
		t.Fatalf("the session is on %q (%v), want %q", got, err, want)
	}
}

// A run that is killed removes nothing itself, so its server's sessions
// end with the process that made them.
func TestAKilledRunLeavesNoTmuxSession(t *testing.T) {
	// The victim's TestMain has made it a server of its own already.
	if os.Getenv(tmuxVictimEnv) != "" {
		socket := privateSocket(t)
		if out, err := tmux(t, "new-session", "-d", "-s", "ocfp"); err != nil {
			t.Fatalf("new-session: %v: %s", err, out)
		}

		_, _ = os.Stdout.WriteString("socket " + socket + "\n")
		time.Sleep(time.Minute)

		return
	}

	own := privateSocket(t)
	ownTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}

	// The victim makes a server of its own, so it gets neither this run's
	// socket nor this run's tmux.
	path := filepath.SplitList(os.Getenv("PATH"))
	path = slices.DeleteFunc(path, func(dir string) bool { return dir == filepath.Dir(ownTmux) })

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAKilledRunLeavesNoTmuxSession$") // #nosec G204,G702 -- this test binary
	// Its home sits in this test's directory, since a killed run leaves it.
	cmd.Env = append(os.Environ(), tmuxVictimEnv+"=1", testenv.TmuxSocketEnv+"=", "TMPDIR="+t.TempDir(),
		"PATH="+strings.Join(path, string(os.PathListSeparator)))

	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	socket := ""

	for lines := bufio.NewScanner(out); socket == "" && lines.Scan(); {
		socket, _ = strings.CutPrefix(lines.Text(), "socket ")
	}

	if socket == "" || socket == own {
		_ = cmd.Process.Kill()
		t.Fatalf("the victim named the socket %q, want one of its own", socket)
	}

	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(socket)) })

	if out, err := tmux(t, "-S", socket, "has-session", "-t", "ocfp"); err != nil {
		t.Fatalf("the victim's session is not there: %v: %s", err, out)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	_ = cmd.Wait()

	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, err := tmux(t, "-S", socket, "has-session", "-t", "ocfp"); err != nil {
			return
		}

		if time.Now().After(deadline) {
			_, _ = tmux(t, "-S", socket, "kill-server")
			t.Fatal("the killed run's session is still there")
		}
	}
}
