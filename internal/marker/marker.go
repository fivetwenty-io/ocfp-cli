// Package marker reads the marker files ocfp keeps in its state directory.
// A marker's presence is the whole of its meaning, so a marker that cannot
// be read answers nothing, and no caller may take it as absent.
package marker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrNotRegular reports something at a marker's path that is no file.
var ErrNotRegular = errors.New("it is not a regular file")

// Held reports whether the marker at path is there, following a link. It
// says false only when nothing is at path, not even a link to a missing
// file, and no link on the way there leads to something missing. It returns
// an error when that cannot be told.
func Held(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		info, err = os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, absent(filepath.Dir(path))
		}
	}

	if err != nil {
		return false, err //nolint:wrapcheck // the error names the path, and the caller names the marker
	}

	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s: %w", path, ErrNotRegular)
	}

	return true, nil
}

// absent returns nil when a path below dir that was not found is absent,
// and an error when a link among dir and its parents leads to something
// missing, as a state directory on a disk that is not mounted does.
func absent(dir string) error {
	for {
		_, err := os.Lstat(dir)
		if err == nil {
			_, err = os.Stat(dir)

			return err //nolint:wrapcheck // the error names the path, and the caller names the marker
		}

		up := filepath.Dir(dir)
		if !errors.Is(err, fs.ErrNotExist) || up == dir {
			return err //nolint:wrapcheck // the error names the path, and the caller names the marker
		}

		dir = up
	}
}
