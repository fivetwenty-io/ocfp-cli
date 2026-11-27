//go:build unix

package jobexec

import (
	"fmt"
	"os"
	"os/signal"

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
func interruptGenesisGroup() (func(p *os.Process) error, func()) {
	if unix.Getpgrp() != os.Getpid() {
		return interruptGenesisAlone()
	}

	caught := make(chan os.Signal, 1)
	signal.Notify(caught, os.Interrupt)

	interrupt := func(*os.Process) error {
		err := unix.Kill(0, unix.SIGINT)
		if err != nil {
			return fmt.Errorf("interrupt the verb's process group: %w", err)
		}

		return nil
	}

	return interrupt, func() { signal.Stop(caught) }
}
