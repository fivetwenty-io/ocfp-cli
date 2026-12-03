//go:build linux

package jobexec

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
)

// TestHostAsideReadsALiveProcess checks the host's read against real
// processes: a child started with the read-only marker stands aside, and
// the same child without it does not.
func TestHostAsideReadsALiveProcess(t *testing.T) {
	t.Parallel()

	for _, marked := range []bool{true, false} {
		cmd := exec.Command("sleep", "30")
		cmd.Env = append(os.Environ(), childSentinel)

		if marked {
			cmd.Env = append(cmd.Env, boshinventory.ReadOnlyGenesis)
		}

		must(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})

		waitExeced(t, cmd.Process.Pid)

		if got := hostAside(cmd.Process.Pid); got != marked {
			t.Errorf("hostAside of a child marked %v = %v", marked, got)
		}
	}
}

// childSentinel is an entry every test child carries, so that its
// arrival in /proc shows the child's own environment is in place.
const childSentinel = "OCFP_TEST_CHILD=1"

// waitExeced waits until the environment of process pid in /proc is the
// one it was started with. Until the child execs, and for a moment while
// it does, /proc shows the parent's environment or none.
func waitExeced(t *testing.T, pid int) {
	t.Helper()

	environ := filepath.Join("/proc", strconv.Itoa(pid), "environ")

	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, err := os.ReadFile(environ) //nolint:gosec // a fixed file of the proc file system
		if err == nil && slices.Contains(strings.Split(string(b), "\x00"), childSentinel) {
			return
		}
	}

	t.Fatalf("process %d did not exec with its own environment", pid)
}
