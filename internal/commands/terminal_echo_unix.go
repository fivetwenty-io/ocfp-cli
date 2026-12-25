//go:build darwin || linux

package commands

import (
	"os"

	"golang.org/x/sys/unix"
)

// setTerminalEcho turns the echo of the terminal on standard input on or off.
// What was typed ahead stays there to be read when it goes off. When it comes
// on again, that is dropped, since a key that nothing read would go to the
// shell and into its history.
func setTerminalEcho(on bool) error {
	fd := int(os.Stdin.Fd()) // #nosec G115 -- a file descriptor fits in int

	state, err := unix.IoctlGetTermios(fd, getTermios)
	if err != nil {
		return err //nolint:wrapcheck // the caller says what it was for
	}

	if on {
		state.Lflag |= unix.ECHO

		return unix.IoctlSetTermios(fd, setTermiosFlush, state) //nolint:wrapcheck // the caller says what it was for
	}

	state.Lflag &^= unix.ECHO

	return unix.IoctlSetTermios(fd, setTermios, state) //nolint:wrapcheck // the caller says what it was for
}
