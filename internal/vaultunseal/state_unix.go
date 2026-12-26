//go:build unix

package vaultunseal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/fivetwenty-io/ocfp-cli/internal/writeguard"
)

// A writer of the state holds the lock for one read and one write, so a wait
// that lasts longer has another cause.
const (
	lockTime = 5 * time.Second
	lockPoll = 20 * time.Millisecond
)

// lockState makes the directory of the state file at path and takes the lock
// on it, so that a job and a holder who add nodes at the same time don't lose
// one. The kernel drops the lock when the process ends.
func lockState(path string) (func(), error) {
	dir := filepath.Dir(path)

	writeguard.Check("vault state lock", dir)

	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return nil, fmt.Errorf("make the state directory: %w", err)
	}

	d, err := os.Open(dir) //nolint:gosec // ocfp's own state directory
	if err != nil {
		return nil, fmt.Errorf("open the state directory: %w", err)
	}

	for until := time.Now().Add(lockTime); ; time.Sleep(lockPoll) {
		err = unix.Flock(int(d.Fd()), unix.LOCK_EX|unix.LOCK_NB) // #nosec G115 -- a file descriptor fits in int
		if err == nil {
			// Closing the directory gives the lock back.
			return func() { _ = d.Close() }, nil
		}

		busy := errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR)
		if !busy || time.Now().After(until) {
			_ = d.Close()

			return nil, fmt.Errorf("lock the state directory: %w", err)
		}
	}
}

// syncDir makes a rename in dir last through a power cut.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // ocfp's own state directory
	if err != nil {
		return fmt.Errorf("open the state directory: %w", err)
	}

	return errors.Join(d.Sync(), d.Close())
}
