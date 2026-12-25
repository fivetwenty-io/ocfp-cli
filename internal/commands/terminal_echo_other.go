//go:build !darwin && !linux

package commands

// setTerminalEcho does nothing here, where only the hidden read itself turns
// the echo off. A bastion runs Linux.
func setTerminalEcho(bool) error { return nil }
