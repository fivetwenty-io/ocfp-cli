package testenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// TmuxSocketEnv names the socket of the tmux server that a test run has to
// itself. It is set only while tmux on PATH talks to that server.
const TmuxSocketEnv = "OCFP_TEST_TMUX_SOCKET"

// privateTmux gives the run a tmux server of its own, so that no test can
// make, attach to, or close a session of the developer's. It puts a tmux
// ahead of the real one on PATH that names a private socket and reads no
// configuration but the run's. Naming the socket there holds whatever a
// test does to TMUX, HOME, or TMUX_TMPDIR.
//
// Every pane of that server runs only while the process that called this
// lives. A run that panics, times out, or is killed therefore leaves no
// session, and a server without sessions exits.
//
// It returns the function that closes the server. It does nothing when tmux
// isn't installed, or when the process that started this one already gave
// it a server.
func privateTmux() (func(), error) {
	noop := func() {}

	if os.Getenv(TmuxSocketEnv) != "" {
		return noop, nil
	}

	tmuxPath, err := exec.LookPath("tmux")
	if errors.Is(err, exec.ErrNotFound) {
		return noop, nil
	}

	if err != nil {
		return nil, fmt.Errorf("find tmux: %w", err)
	}

	tmuxPath, err = filepath.Abs(tmuxPath)
	if err != nil {
		return nil, fmt.Errorf("find tmux: %w", err)
	}

	// A socket's path must be short, and macOS's temporary directory
	// leaves little room in it.
	dir, err := os.MkdirTemp("/tmp", "ocfp-tmux-*")
	if err != nil {
		return nil, fmt.Errorf("make the tmux directory: %w", err)
	}

	socket, conf, bin := filepath.Join(dir, "s"), filepath.Join(dir, "tmux.conf"), filepath.Join(dir, "bin")
	pane := fmt.Sprintf("while kill -0 %d 2>/dev/null; do sleep 1; done", os.Getpid())
	config := "set -g default-shell /bin/sh\nset -g default-command " + quote(pane) + "\n"
	wrapper := "#!/bin/sh\nexec " + quote(tmuxPath) + " -S " + quote(socket) + " -f " + quote(conf) + " \"$@\"\n"

	err = errors.Join(
		os.Mkdir(bin, 0o700),
		os.WriteFile(conf, []byte(config), 0o600),
		os.WriteFile(filepath.Join(bin, "tmux"), []byte(wrapper), 0o700), // #nosec G306 -- the run's own tmux must be executable
	)
	if err == nil {
		err = errors.Join(
			os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH")),
			os.Setenv(TmuxSocketEnv, socket),
			os.Unsetenv("TMUX"),
			os.Unsetenv("TMUX_PANE"),
		)
	}

	if err != nil {
		_ = os.RemoveAll(dir)

		return nil, fmt.Errorf("set up the tmux server: %w", err)
	}

	return func() {
		// There is no server to close unless a test made a session.
		_ = exec.CommandContext(context.Background(), tmuxPath, "-S", socket, "kill-server").Run() // #nosec G204 -- the tmux found above and the run's socket
		_ = os.RemoveAll(dir)
	}, nil
}

// quote quotes s for sh and for tmux's configuration.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
