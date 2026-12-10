//go:build !windows

package commands

// rescueExportSupported is whether `ocfp teardown rescue-export` runs here.
// It does on macOS and Linux.
const rescueExportSupported = true
