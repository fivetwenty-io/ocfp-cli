//go:build !unix

package vaultunseal

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/fivetwenty-io/ocfp-cli/internal/writeguard"
)

// lockState makes the directory of the state file at path. It takes no lock,
// since the jobs that write the state beside a person run only on Unix.
func lockState(path string) (func(), error) {
	writeguard.Check("vault state lock", path)

	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return nil, fmt.Errorf("make the state directory: %w", err)
	}

	return func() {}, nil
}

func syncDir(string) error { return nil }
