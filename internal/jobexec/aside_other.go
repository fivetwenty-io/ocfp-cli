//go:build !linux

package jobexec

// hostAside reports that no process stands aside here. The host offers no
// read of another process's environment that the busy check trusts, so
// every genesis on the env still counts, as it did before the marker.
func hostAside(int) bool { return false }
