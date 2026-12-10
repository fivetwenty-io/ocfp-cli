//go:build windows

package commands

// rescueExportSupported is whether `ocfp teardown rescue-export` runs here.
// It refuses on Windows, where the rescue's 0700 and 0600 modes cannot be
// kept.
const rescueExportSupported = false
