//go:build unix

package config

import (
	"io/fs"
	"os"
	"syscall"
)

// effectiveUID is the user that a file of ours belongs to. A test replaces
// it.
var effectiveUID = os.Geteuid

// ownedByUs reports whether the file that info describes belongs to the
// process's effective user.
func ownedByUs(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)

	return ok && int64(st.Uid) == int64(effectiveUID())
}

// syncConfigDir makes a rename in dir durable. A file system that cannot
// sync a directory is not an error, because the rename is already done.
func syncConfigDir(dir string) {
	d, err := os.Open(dir) //nolint:gosec // the directory of the host's own config file
	if err != nil {
		return
	}

	_ = d.Sync()
	_ = d.Close()
}
