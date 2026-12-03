//go:build linux

package jobexec

// hostAside reports whether one of the host's processes stays out of a
// mgmt env's way, from what its environment holds in /proc.
func hostAside(pid int) bool { return asideIn("/proc", pid) }
