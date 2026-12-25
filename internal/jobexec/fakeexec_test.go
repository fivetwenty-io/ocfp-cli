package jobexec

import (
	"os"
	"syscall"
	"testing"
)

// writeFake writes an executable that a test runs, such as a stand-in for
// genesis or a git hook. A process that another test starts while the file
// is open for writing inherits that open file for a moment, and Linux
// refuses to run a file that anyone has open for writing. So the write holds
// the lock that keeps this process from starting others until the file is
// closed.
func writeFake(t *testing.T, path, content string) {
	t.Helper()

	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()

	must(t, os.WriteFile(path, []byte(content), 0o700)) //nolint:gosec // the fake must run
}

// WriteFake is writeFake for the tests outside the package.
func WriteFake(t *testing.T, path, content string) {
	t.Helper()
	writeFake(t, path, content)
}
