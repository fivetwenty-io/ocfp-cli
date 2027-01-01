//go:build unix

package jobexec

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// standInBosh is a stand-in for a BOSH CLI that follows a task. It catches
// SIGHUP and runs on, as the CLI does, and leaves INT and TERM alone, so
// either one ends it. It records its pid under GENESIS_FAKE_OUT and then
// prints until it is ended.
func standInBosh() int {
	out := os.Getenv(fakeOutEnv)

	signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP)

	for _, name := range []string{"bosh-pid", "started"} {
		err := os.WriteFile(filepath.Join(out, name), fmt.Appendf(nil, "%d\n", os.Getpid()), 0o600)
		if err != nil {
			return 1
		}
	}

	for {
		_, _ = os.Stdout.WriteString("task still running\n")

		time.Sleep(100 * time.Millisecond)
	}
}
