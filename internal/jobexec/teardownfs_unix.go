//go:build unix

package jobexec

import (
	"fmt"
	"os"
	"syscall"
)

// offRootFilesystem reports whether dir is on a filesystem other than the
// one mounted at /. A bastion keeps its data disk when it is rebuilt, and
// loses its root filesystem.
func offRootFilesystem(dir string) (bool, error) {
	at, err := deviceOf(dir)
	if err != nil {
		return false, err
	}

	root, err := deviceOf("/")
	if err != nil {
		return false, err
	}

	return at != root, nil
}

// deviceOf is the device that holds path.
func deviceOf(path string) (uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("read the filesystem of %s: %w", path, err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("read the filesystem of %s: the host gives no device", path)
	}

	return uint64(st.Dev), nil //nolint:unconvert,gosec // Dev is int32 on some unix hosts and uint64 on others
}
