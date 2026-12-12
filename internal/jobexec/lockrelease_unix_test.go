//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// copyLockFile gives the test its own descriptor on the open file that
// this process holds on path, as a process forked from this one holds a
// copy of it until it runs its program. It finds the descriptor by the
// file's device and inode, and the test closes the copy when it ends.
func copyLockFile(t *testing.T, path string) {
	t.Helper()

	var want unix.Stat_t
	must(t, unix.Stat(path, &want))

	entries, err := os.ReadDir("/dev/fd")
	must(t, err)

	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}

		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Dev != want.Dev || st.Ino != want.Ino {
			continue
		}

		copied, err := unix.Dup(fd)
		must(t, err)
		t.Cleanup(func() { _ = unix.Close(copied) })

		return
	}

	t.Fatalf("this process holds no descriptor on %s", path)
}

// A process that this one starts holds a copy of the env's lock file from
// its fork until it runs its program, and the lock stays held while any
// copy of its open file is open. Giving the lock back must not wait for
// that copy, or the next run finds the env busy.
func TestEnvLockReleaseOutlastsAForkedCopy(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "lock")

	unlock, err := lockEnvState(t.Context(), dir)
	must(t, err)

	copyLockFile(t, path)
	unlock()

	if !lockFree(t, path) {
		t.Error("the env's lock is still held after its run gave it back")
	}
}

func TestUnlockCloseOutlastsAForkedCopy(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "lock")

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own lock
	must(t, err)
	must(t, lockOut(f))

	copyLockFile(t, path)
	unlockClose(f)

	if !lockFree(t, path) {
		t.Error("the lock is still held after unlockClose")
	}
}

// A finished job's out lock must be free as soon as the run returns, even
// while a process it started still holds a copy of out, or an attach
// would report the finished job as live for that moment.
func TestRunGivesBackOutsLockPastAForkedCopy(t *testing.T) {
	t.Parallel()

	root := spoolRoot(t)
	dir := filepath.Join(root, "job-0001")

	rc := newRun(t, storeWith(t, liveRecord()), root, signedRequest(t, goodRequest()))

	copied := false

	rc.clock.onNow = func() {
		if copied {
			return
		}

		if _, err := os.Stat(filepath.Join(dir, "out")); err != nil {
			return
		}

		copyLockFile(t, filepath.Join(dir, "out"))

		copied = true
	}

	err := rc.run(t)
	if err != nil {
		t.Fatalf("Run = %v", err)
	}

	if !copied {
		t.Fatal("the run never opened out")
	}

	if lockedByAnother(t, dir) {
		t.Error("out is still locked after Run returned")
	}
}
