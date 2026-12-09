//go:build windows

package jobexec

import "errors"

// offRootFilesystem cannot tell one filesystem from another on Windows,
// which no bastion runs, so the rescue refuses there.
func offRootFilesystem(string) (bool, error) {
	return false, errors.New("this host cannot tell which filesystem a directory is on")
}
