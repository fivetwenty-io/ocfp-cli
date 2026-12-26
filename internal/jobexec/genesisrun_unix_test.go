//go:build unix

package jobexec

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// lateInterruptEnv marks the process that
// TestInterruptGenesisGroupOutlivesALateCopy starts as a group's leader.
const lateInterruptEnv = "OCFP_TEST_LATE_INTERRUPT"

// The interrupt that a cancel sends goes to the verb process too, and the
// kernel can deliver that copy after genesis has exited and the interrupt has
// been released. The verb must live through it, because it still has to save
// what an interrupted deploy left, such as the create-env state.
func TestInterruptGenesisGroupOutlivesALateCopy(t *testing.T) {
	if os.Getenv(lateInterruptEnv) != "" {
		sendLateInterrupt()

		return
	}

	t.Parallel()

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), lateInterruptEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a late copy of the interrupt ended the verb process: %v\n%s", err, out)
	}
}

// sendLateInterrupt interrupts its own group as a cancel does, releases the
// interrupt, and then sends itself the copy that came late.
func sendLateInterrupt() {
	interrupt, release := interruptGenesisGroup()

	err := interrupt(nil)
	if err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")

		os.Exit(3)
	}

	release()

	err = unix.Kill(os.Getpid(), unix.SIGINT)
	if err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")

		os.Exit(3)
	}

	// Long enough for a signal that ends the process to be delivered.
	time.Sleep(200 * time.Millisecond)
	os.Exit(0)
}
