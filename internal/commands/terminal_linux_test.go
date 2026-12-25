package commands

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// openTestTerminal opens a terminal of its own for a test, and returns the end
// that types into it and the terminal itself.
func openTestTerminal(t *testing.T) (*os.File, *os.File) {
	t.Helper()

	ctl, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ctl.Close() })

	fd := int(ctl.Fd()) // #nosec G115 -- a file descriptor fits in int
	require.NoError(t, unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0))

	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	require.NoError(t, err)

	tty, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tty.Close() })

	return ctl, tty
}
