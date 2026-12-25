package workerunit

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// OwnerFunc returns the owner of the file at path from what fstat gave
// for it. A bastion uses StatOwner, which reads only fi. A test injects
// its own, so it can stand in a file owned by another user without being
// root.
type OwnerFunc func(path string, fi fs.FileInfo) (uid, gid int, ok bool)

// Rules applies the file rules to the root steps. Every path under a
// directory that the enrollment service or the worker's user can write
// is opened without following a link at any component, only a regular
// file is accepted, each read is bounded, and a found file is never
// renamed, chowned, or chmodded. A file that breaks a rule is left in
// place, and the step refuses with a log line that names the path.
type Rules struct {
	Owner OwnerFunc
	Log   io.Writer
}

// Expect is what a root step requires of a file it finds. UID is the
// owner the file must have. Mode, when set, is the exact permission the
// file must carry, and when it is zero the file must only not be
// writable by its group or by others. Limit bounds the read. AnyOwner
// takes a file of any owner and mode, for a file whose bytes a signature
// vouches for and whose place says nothing about them.
type Expect struct {
	UID      int
	Mode     fs.FileMode
	Limit    int64
	AnyOwner bool
}

// ErrMissing reports a file that isn't there. It is not a break of the
// rules, so it is never logged as one.
var ErrMissing = fs.ErrNotExist

// ReadFound reads dir/name under the rules and holds it to want. A file
// that isn't there returns an error that wraps ErrMissing. Every other
// refusal wraps enroll.ErrFileRule and is logged with the path.
func (r Rules) ReadFound(dir, name string, want Expect) ([]byte, error) {
	path := dir + "/" + name

	f, _, err := enroll.OpenNoFollow(dir, name, want.Limit)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s is not there: %w", path, ErrMissing)
	}

	if err != nil {
		return nil, r.refuse(path, err)
	}

	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, r.refuse(path, err)
	}

	if err := r.hold(path, fi, want); err != nil {
		return nil, r.refuse(path, err)
	}

	var buf bytes.Buffer

	n, err := io.Copy(&buf, io.LimitReader(f, want.Limit+1))
	if err != nil {
		return nil, r.refuse(path, err)
	}

	if n > want.Limit {
		return nil, r.refuse(path, fmt.Errorf("it grew past %d bytes while it was read", want.Limit))
	}

	return buf.Bytes(), nil
}

// hold checks a found file's owner and mode against want.
func (r Rules) hold(path string, fi fs.FileInfo, want Expect) error {
	if want.AnyOwner {
		return nil
	}

	uid, _, ok := r.owner()(path, fi)

	switch {
	case !ok:
		return errors.New("its owner can't be read")
	case uid != want.UID:
		return fmt.Errorf("it is owned by uid %d, not uid %d", uid, want.UID)
	case want.Mode != 0 && fi.Mode().Perm() != want.Mode:
		return fmt.Errorf("it has mode %#o, not %#o", fi.Mode().Perm(), want.Mode)
	case want.Mode == 0 && fi.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("it has mode %#o, which its group or others can write", fi.Mode().Perm())
	}

	return nil
}

func (r Rules) owner() OwnerFunc {
	if r.Owner == nil {
		return StatOwner
	}

	return r.Owner
}

// Place makes dir/name hold data, owned by uid and gid at mode. A file
// already there that holds to the rules and to want is kept when it
// holds exactly data, and replaced by a fresh file when it doesn't. A
// file that breaks a rule is left in place, and Place refuses. It
// reports whether it wrote a file.
func (r Rules) Place(dir, name string, data []byte, uid, gid int, mode fs.FileMode, want Expect) (bool, error) {
	found, err := r.ReadFound(dir, name, want)

	switch {
	case errors.Is(err, ErrMissing):
	case err != nil:
		return false, err
	case bytes.Equal(found, data):
		return false, nil
	default:
		if err := unlinkNoFollow(dir, name); err != nil {
			return false, r.refuse(dir+"/"+name, err)
		}
	}

	if err := enroll.CreateExclusive(dir, name, data, uid, gid, mode); err != nil {
		return false, r.refuse(dir+"/"+name, err)
	}

	return true, nil
}

// Remove deletes dir/name, a single name, without following a link. A
// name that isn't there is not an error.
func (r Rules) Remove(dir, name string) error {
	if err := unlinkNoFollow(dir, name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return r.refuse(dir+"/"+name, err)
	}

	return nil
}

// refuse logs a rule's break with the path, and returns it as an error
// that wraps enroll.ErrFileRule. It never logs a file's bytes.
func (r Rules) refuse(path string, err error) error {
	reason := strings.TrimPrefix(err.Error(), enroll.ErrFileRule.Error()+": ")

	if r.Log != nil {
		_, _ = fmt.Fprintf(r.Log, "refused %s: %s; the file is left in place\n", path, reason)
	}

	if errors.Is(err, enroll.ErrFileRule) {
		return fmt.Errorf("%s: %w", path, err)
	}

	return fmt.Errorf("%w: %s: %w", enroll.ErrFileRule, path, err)
}
