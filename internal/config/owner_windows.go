//go:build !unix

package config

import "io/fs"

// ownedByUs reports true on Windows, where a file has no owning user id to
// compare.
func ownedByUs(fs.FileInfo) bool { return true }

// syncConfigDir does nothing on Windows, which cannot sync a directory.
func syncConfigDir(string) {}
