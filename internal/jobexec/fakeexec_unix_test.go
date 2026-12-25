//go:build unix

package jobexec

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// A fake runs as soon as it is written, whatever other tests start at the
// same time.
func TestWriteFakeRunsAtOnce(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	done := make(chan struct{})

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					_ = exec.Command("/bin/sh", "-c", ":").Run()
				}
			}
		})
	}

	defer wg.Wait()
	defer close(done)

	for i := range 100 {
		path := filepath.Join(dir, "fake"+strconv.Itoa(i))
		writeFake(t, path, "#!/bin/sh\nexit 0\n")

		err := exec.Command(path).Run() //nolint:gosec // the fake just written
		if err != nil {
			t.Fatalf("run fake %d: %v", i, err)
		}
	}
}
