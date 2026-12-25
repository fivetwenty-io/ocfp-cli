//go:build darwin || linux

package commands

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// These carry a run on a real terminal to the child process that makes it.
const (
	unsealChildNode = "OCFP_TEST_UNSEAL_NODE"
	unsealChildCA   = "OCFP_TEST_UNSEAL_CA"
	unsealChildMode = "OCFP_TEST_UNSEAL_MODE"
)

// TestVaultUnsealChild is the child of the test below, and does nothing on its
// own. It runs the command as the CLI does, on the terminal it was given.
func TestVaultUnsealChild(t *testing.T) { //nolint:paralleltest // it has the process to itself
	node := os.Getenv(unsealChildNode)
	if node == "" {
		t.Skip("this is the child of TestVaultUnseal_TheEchoComesBack")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	deps := hostUnsealDeps()
	deps.flagBloc, deps.resolve = func() string { return "lab" }, func() string { return "lab" }
	deps.blocCA = func(context.Context, string, string) ([]byte, error) { return nil, errors.New("sealed") }

	if os.Getenv(unsealChildMode) == "panic" {
		deps.readHidden = func(context.Context) ([]byte, error) { panic("a fault while the echo is off") }
	}

	args := []string{"--node", node}
	if ca := os.Getenv(unsealChildCA); ca != "" {
		args = append(args, "--ca", ca)
	}

	cmd := newVaultUnsealCmd(deps)
	cmd.SetArgs(args)

	if cmd.ExecuteContext(ctx) != nil {
		os.Exit(7)
	}
}

// screen is what a child has written.
type screen struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.buf.Write(p) //nolint:wrapcheck // a buffer gives no error
}

func (s *screen) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.buf.String()
}

func echoes(t *testing.T, tty *os.File) bool {
	t.Helper()

	state, err := unix.IoctlGetTermios(int(tty.Fd()), getTermios) // #nosec G115 -- a file descriptor fits in int
	require.NoError(t, err)

	return state.Lflag&unix.ECHO != 0
}

// A run that ends while it waits for a key leaves the person a terminal that
// shows what they type, however it ends.
func TestVaultUnseal_TheEchoComesBack(t *testing.T) {
	t.Parallel()

	const keyPrompt, question = "Unseal key, hidden", "Type yes to go on"

	for name, c := range map[string]struct {
		mode   string
		signal os.Signal
		noCA   bool
	}{
		"interrupt":                 {signal: os.Interrupt},
		"termination":               {signal: syscall.SIGTERM},
		"hangup":                    {signal: syscall.SIGHUP},
		"quit":                      {signal: syscall.SIGQUIT},
		"panic":                     {mode: "panic"},
		"interrupt at the question": {signal: os.Interrupt, noCA: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			n := newUnsealNode(t)
			ctl, tty := openTestTerminal(t)
			require.True(t, echoes(t, tty))

			var out screen

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestVaultUnsealChild$") //nolint:gosec // this test's own binary
			child.Env = append(os.Environ(), unsealChildNode+"="+n.addr, unsealChildMode+"="+c.mode)

			wait := question
			if !c.noCA {
				ca := filepath.Join(t.TempDir(), "ca.pem")
				require.NoError(t, os.WriteFile(ca, n.ca(), 0o600))

				child.Env, wait = append(child.Env, unsealChildCA+"="+ca), keyPrompt
			}

			child.Stdin, child.Stdout, child.Stderr = tty, &out, &out
			require.NoError(t, child.Start())

			if c.signal != nil {
				require.Eventually(t, func() bool { return strings.Contains(out.String(), wait) && echoes(t, tty) == c.noCA }, time.Minute, 20*time.Millisecond)

				if !c.noCA {
					_, err := ctl.WriteString(unsealShareA)
					require.NoError(t, err)
				}

				require.NoError(t, child.Process.Signal(c.signal))
			}

			var exit *exec.ExitError

			require.ErrorAs(t, child.Wait(), &exit)
			require.NoError(t, ctx.Err(), "the run did not end by itself")
			assert.True(t, echoes(t, tty), "the terminal no longer shows what is typed")
			assert.NotContains(t, out.String(), unsealShareA)
			assert.Zero(t, n.given())

			if c.signal != nil {
				assert.Equal(t, 7, exit.ExitCode(), "the signal ended the run before it could clean up")
			}
		})
	}
}
