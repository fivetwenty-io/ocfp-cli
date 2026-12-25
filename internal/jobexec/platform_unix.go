//go:build unix

package jobexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// checkOwnedPrivate checks that info, the result of an Lstat of path, is
// owned by this process's effective user and not writable by group or other.
func checkOwnedPrivate(info fs.FileInfo, what, path string) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("spool: cannot read the owner of %s %s", what, path)
	}

	if uid := os.Geteuid(); int64(st.Uid) != int64(uid) {
		return fmt.Errorf("spool: %s %s is owned by uid %d, not this user's uid %d", what, path, st.Uid, uid)
	}

	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("spool: %s %s has mode %04o and is writable by group or other", what, path, perm)
	}

	return nil
}

// syncDir makes a rename in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // dir is the job's own spool directory
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}

	serr := d.Sync()
	cerr := d.Close()

	if serr != nil {
		return fmt.Errorf("sync directory: %w", serr)
	}

	if cerr != nil {
		return fmt.Errorf("close directory: %w", cerr)
	}

	return nil
}

// lockOut takes the exclusive lock on out that marks its run as live. It does
// not wait, because the run has only just made out and nothing else can hold
// the lock yet.
func lockOut(f *os.File) error {
	err := flock(f, unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		return fmt.Errorf("spool: lock %s: %w", outFile, err)
	}

	return nil
}

// lockShared takes a shared lock on f, which excludes the exclusive lock of
// lockOut and no other shared one. It does not wait.
func lockShared(f *os.File) error {
	err := flock(f, unix.LOCK_SH|unix.LOCK_NB)
	if err != nil {
		return fmt.Errorf("take a shared lock: %w", err)
	}

	return nil
}

// outHeld reports whether another open file holds the lock on out, which f
// is open on. It takes a shared lock without waiting, and gives it back at
// once when it gets it.
func outHeld(f *os.File) (bool, error) {
	err := flock(f, unix.LOCK_SH|unix.LOCK_NB)

	switch {
	case err == nil:
	case errors.Is(err, unix.EWOULDBLOCK):
		return true, nil
	default:
		return false, fmt.Errorf("spool: check the lock on %s: %w", outFile, err)
	}

	err = flock(f, unix.LOCK_UN)
	if err != nil {
		return false, fmt.Errorf("spool: unlock %s: %w", outFile, err)
	}

	return false, nil
}

// flock applies how to f's descriptor, retrying a call that a signal broke
// off.
func flock(f *os.File, how int) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return fmt.Errorf("lock file descriptor: %w", err)
	}

	var ferr error

	cerr := rc.Control(func(fd uintptr) {
		for {
			ferr = unix.Flock(int(fd), how) //nolint:gosec // a descriptor always fits in an int
			if !errors.Is(ferr, unix.EINTR) {
				return
			}
		}
	})
	if cerr != nil {
		return fmt.Errorf("lock file descriptor: %w", cerr)
	}

	return ferr
}

// startGroup starts cmd as the leader of a process group of its own, whose
// id is its pid. The kill is SIGKILL to the whole group: the cancel budget is
// the verb's grace, so there is no gentler signal first.
func startGroup(cmd *exec.Cmd) (*groupProc, error) {
	if !canWaitWithoutReaping {
		return nil, errors.New("start the verb process: verbs run only on Linux, Darwin, and Windows")
	}

	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}

	cmd.SysProcAttr.Setpgid = true

	err := cmd.Start()
	if err != nil {
		return nil, fmt.Errorf("start the verb process: %w", err)
	}

	pid := cmd.Process.Pid
	g := newGroupProc(cmd, func() error { return waitWithoutReaping(pid) }, nil, nil)

	g.killGroup = func() error {
		err := unix.Kill(-pid, unix.SIGKILL)

		switch {
		case err == nil, errors.Is(err, unix.ESRCH):
			return nil
		case errors.Is(err, unix.EPERM) && g.hasExited():
			// Darwin refuses to signal a group whose only member left is
			// its exited leader, so there is nothing left to kill. Darwin
			// may also refuse a group that still holds a member this user
			// cannot signal, such as one that has changed its user, and
			// that member is then left running unseen. Linux is no
			// stricter, since it reports success once any member takes
			// the signal, so on neither system does the kill reach a
			// member that this user cannot signal.
			return nil
		default:
			return fmt.Errorf("kill the verb's process group %d: %w", pid, err)
		}
	}

	return g, nil
}

// hasExited reports whether the leader has been seen to exit.
func (g *groupProc) hasExited() bool {
	select {
	case <-g.exited:
		return true
	default:
		return false
	}
}

// unlockClose gives back the lock that f holds, and closes f. Closing alone
// is not enough. A process that this one starts, for any job, holds a copy
// of every open file from its fork until it runs its program, and a lock
// stays held while any copy of its open file is open, so the next run would
// find it held for that moment. Unlocking gives the lock back at once,
// whatever copies remain.
func unlockClose(f *os.File) {
	unlockOut(f)

	_ = f.Close()
}

// unlockOut gives back the lock that f holds and leaves f open, for a
// caller that closes f itself and checks the close.
func unlockOut(f *os.File) {
	_ = flock(f, unix.LOCK_UN)
}
