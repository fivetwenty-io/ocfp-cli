//go:build windows

package jobexec

import (
	"errors"
	"os"
)

// interruptGenesisGroup readies the interrupt that a cancel sends genesis.
// Windows has no interrupt that one process can send another's group, so the
// interrupt fails, and the run kills genesis at once. The wrapper's Job
// Object then ends what genesis started.
func interruptGenesisGroup() (func(p *os.Process) error, func()) {
	return func(*os.Process) error {
		return errors.New("genesis cannot be sent an interrupt on Windows, so it is killed")
	}, func() {}
}

// endVerbProcess ends the verb process. The wrapper's Job Object then ends
// what the process started.
func endVerbProcess() {
	os.Exit(exitVerbFailed)
}
