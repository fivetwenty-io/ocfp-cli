package jobexec

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
)

// maxEnviron is the most bytes of a process's environment that are read.
// An environment is far smaller, and one that is larger is not read on.
const maxEnviron = 1 << 20

// asideIn reports whether process pid, under the proc file system at root,
// stays out of a mgmt env's way: its environment holds the read-only
// marker as an entry of its own, or it has exited, so it acts on nothing.
// A process whose environment cannot be read, such as one another user
// runs, does not stand aside.
func asideIn(root string, pid int) bool {
	dir := filepath.Join(root, strconv.Itoa(pid))

	f, err := os.Open(filepath.Join(dir, "environ")) //nolint:gosec // a fixed file of the proc file system
	if err != nil {
		_, serr := os.Stat(dir)

		return errors.Is(serr, fs.ErrNotExist)
	}

	defer func() { _ = f.Close() }()

	b, err := io.ReadAll(io.LimitReader(f, maxEnviron+1))
	if err != nil || len(b) > maxEnviron {
		return false
	}

	for entry := range bytes.SplitSeq(b, []byte{0}) {
		if string(entry) == boshinventory.ReadOnlyGenesis {
			return true
		}
	}

	return false
}
