//go:build unix

package jobexec

import (
	"fmt"
	"os"
	"os/signal"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// interruptGenesisGroup readies the interrupt that a cancel sends genesis.
// A verb process that the wrapper started leads a process group of its own,
// which genesis and every process genesis starts join. The interrupt then
// goes to that whole group, the way a Ctrl-C at a terminal reaches genesis
// and the bosh process it runs, and this process catches its own copy until
// the release. The wrapper's kill and its last sweep reach the same group,
// so nothing that genesis started outlives the job. A process that does not
// lead its group, such as one that runs the verb in place, interrupts the
// genesis process alone, since its group holds processes that are not the
// verb's.
//
// The kernel can deliver this process's own copy after genesis has exited.
// Once an interrupt was sent, the release therefore leaves the catch in
// place, since a copy that came after it would end the verb before it saved
// what genesis left. The verb is ending then, and its wrapper stops it with a
// kill that no process can catch.
func interruptGenesisGroup() (func(p *os.Process) error, func()) {
	if unix.Getpgrp() != os.Getpid() {
		return interruptGenesisAlone()
	}

	caught := make(chan os.Signal, 1)
	signal.Notify(caught, os.Interrupt)

	var sent atomic.Bool

	interrupt := func(*os.Process) error {
		sent.Store(true)
		ownInterrupts.Add(1)

		err := unix.Kill(0, unix.SIGINT)
		if err != nil {
			ownInterrupts.Add(-1)

			return fmt.Errorf("interrupt the verb's process group: %w", err)
		}

		return nil
	}

	return interrupt, func() {
		if !sent.Load() {
			signal.Stop(caught)
		}
	}
}

// endVerbProcess ends the verb process and everything it started, at once,
// when the process leads a group of its own, and the process alone otherwise.
func endVerbProcess() {
	if unix.Getpgrp() == os.Getpid() {
		_ = unix.Kill(0, unix.SIGKILL)
	}

	os.Exit(exitVerbFailed)
}
