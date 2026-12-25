//go:build unix

package workerunit

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// StatOwner reads a file's owner from the stat that the system gave.
func StatOwner(_ string, fi fs.FileInfo) (int, int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}

	return int(st.Uid), int(st.Gid), true
}

// unlinkNoFollow removes name, a single name, from dir. It opens dir
// without following a link, and unlinking never follows one, so a
// planted link is removed as a link and nothing it points to is
// touched.
func unlinkNoFollow(dir, name string) error {
	if name == "" || strings.Contains(name, "/") || name == "." || name == ".." {
		return fmt.Errorf("%s is not a single name", name)
	}

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()

	err = unix.Unlinkat(fd, name, 0)
	if errors.Is(err, unix.EISDIR) || errors.Is(err, unix.EPERM) {
		return fmt.Errorf("%s/%s is not a file: %w", dir, name, err)
	}

	return err
}

// renameNoFollow moves fromDir/from to toDir/to, each a single name.
// It opens both directories without following a link, and a rename
// never follows its last component, so a planted link moves as a link
// and nothing it points to is touched. It refuses when to is there
// already, and it never copies, so a move across filesystems fails and
// leaves from in place.
func renameNoFollow(fromDir, from, toDir, to string) error {
	for _, name := range []string{from, to} {
		if name == "" || strings.Contains(name, "/") || name == "." || name == ".." {
			return fmt.Errorf("%s is not a single name", name)
		}
	}

	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

	src, err := unix.Open(fromDir, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("%s is not a directory: %w", fromDir, err)
	}
	defer func() { _ = unix.Close(src) }()

	dst, err := unix.Open(toDir, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("%s is not a directory: %w", toDir, err)
	}
	defer func() { _ = unix.Close(dst) }()

	var st unix.Stat_t

	switch err := unix.Fstatat(dst, to, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		return fmt.Errorf("%s/%s is there already", toDir, to)
	case !errors.Is(err, unix.ENOENT):
		return err
	}

	err = unix.Renameat(src, from, dst, to)
	if errors.Is(err, unix.EXDEV) {
		return fmt.Errorf("%s and %s are on different filesystems, so %s stays where it is: %w", fromDir, toDir, from, err)
	}

	return err
}

// dirState is what ensureDir found or made.
type dirState struct {
	made bool
}

// ensureDir makes dir/name a directory owned by uid and gid at mode. It
// creates a missing one and sets the owner and the mode on its own
// descriptor. One already there must be a real directory, not a link,
// owned by uid and not writable by its group or by others, and it is
// kept as it is. owner reads a found directory's owner. A uid or gid
// below zero leaves that id as the creating process's.
func ensureDir(dir, name string, uid, gid int, mode fs.FileMode, owner OwnerFunc) (dirState, error) {
	if name == "" || strings.Contains(name, "/") || name == "." || name == ".." {
		return dirState{}, fmt.Errorf("%s is not a single name", name)
	}

	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

	parent, err := unix.Open(dir, dirFlags, 0)
	if err != nil {
		return dirState{}, err
	}
	defer func() { _ = unix.Close(parent) }()

	var st dirState

	if err := unix.Mkdirat(parent, name, 0o700); err == nil {
		st.made = true
	} else if !errors.Is(err, unix.EEXIST) {
		return dirState{}, err
	}

	fd, err := unix.Openat(parent, name, dirFlags, 0)
	if err != nil {
		return dirState{}, fmt.Errorf("%s/%s is not a directory: %w", dir, name, err)
	}
	defer func() { _ = unix.Close(fd) }()

	if st.made {
		if uid >= 0 || gid >= 0 {
			if err := unix.Fchown(fd, uid, gid); err != nil {
				return dirState{}, err
			}
		}

		return st, unix.Fchmod(fd, uint32(mode.Perm()))
	}

	return st, checkFoundDir(fd, dir+"/"+name, uid, owner)
}

// checkFoundDir holds a directory that was already there to its owner,
// and refuses one its group or others can write.
func checkFoundDir(fd int, path string, uid int, owner OwnerFunc) error {
	fi, err := newFile(fd, path).Stat()
	if err != nil {
		return err
	}

	if owner == nil {
		owner = StatOwner
	}

	got, _, ok := owner(path, fi)

	switch {
	case !ok:
		return fmt.Errorf("the owner of %s can't be read", path)
	case uid >= 0 && got != uid:
		return fmt.Errorf("%s is owned by uid %d, not uid %d", path, got, uid)
	case fi.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("%s has mode %#o, which its group or others can write", path, fi.Mode().Perm())
	}

	return nil
}

// ownDir makes dir, a directory in the caller's own state directory,
// when it is missing, and refuses anything else there but a directory.
func ownDir(dir string) error {
	err := unix.Mkdir(dir, 0o755)
	if err == nil || !errors.Is(err, unix.EEXIST) {
		return err
	}

	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return err
	}

	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%s is not a directory", dir)
	}

	return nil
}

// openTarget opens dir/name for a fetch to write, creating it at mode
// 0600 when it is missing, without following a link. Only root reads it.
func openTarget(dir, name string) (*os.File, error) {
	if name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("%s is not a single name", name)
	}

	return os.OpenFile(filepath.Clean(dir+"/"+name), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
}

// dirOwner opens path as a directory without following a link, and
// returns its owner. It refuses a directory its group or others can
// write.
func dirOwner(path string, owner OwnerFunc) (int, int, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("%s is not a directory: %w", path, err)
	}
	defer func() { _ = unix.Close(fd) }()

	if err := checkFoundDir(fd, path, -1, owner); err != nil {
		return 0, 0, err
	}

	fi, err := newFile(fd, path).Stat()
	if err != nil {
		return 0, 0, err
	}

	if owner == nil {
		owner = StatOwner
	}

	uid, gid, _ := owner(path, fi)

	return uid, gid, nil
}

// lockDir takes the exclusive lock on the directory dir itself, so it
// leaves no file behind, and returns its release. The system frees the lock
// when the process ends. A lock held elsewhere is ErrUpgradeRunning.
func lockDir(dir string) (func(), error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%s is not a directory: %w", dir, err)
	}

	err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		_ = unix.Close(fd)

		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrUpgradeRunning
		}

		return nil, fmt.Errorf("locking %s: %w", dir, err)
	}

	return func() { _ = unix.Close(fd) }, nil
}

// syncDir makes the renames and removals in dir last through a power cut.
func syncDir(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%s is not a directory: %w", dir, err)
	}
	defer func() { _ = unix.Close(fd) }()

	if err := unix.Fsync(fd); err != nil {
		return fmt.Errorf("syncing %s: %w", dir, err)
	}

	return nil
}
