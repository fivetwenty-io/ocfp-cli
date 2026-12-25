package workerunit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// System runs what a root step can't do through files: the service
// user's lifecycle, systemctl, and the one signing with the host key. A
// bastion uses HostSystem, and a test injects a fake, so no test runs a
// real command.
type System interface {
	// LookupUser returns name's uid and gid, and found false when there
	// is no such user.
	LookupUser(name string) (uid, gid int, found bool, err error)
	// AddServiceUser creates name as a system user with no shell, no
	// home, and no password.
	AddServiceUser(ctx context.Context, name string) error
	// DeleteUser deletes name. A user that is already gone is not an
	// error.
	DeleteUser(ctx context.Context, name string) error
	// Systemctl runs systemctl with args.
	Systemctl(ctx context.Context, args ...string) error
	// Invocation returns the id systemd gave unit's current run.
	Invocation(ctx context.Context, unit string) (string, error)
	// SignWithHostKey signs msg with the private key at keyPath under
	// namespace and returns the armored SSHSIG, as ssh-keygen -Y sign
	// writes it.
	SignWithHostKey(ctx context.Context, keyPath, namespace string, msg []byte) ([]byte, error)
}

// commandTimeout bounds each command a root step runs.
const commandTimeout = 2 * time.Minute

// maxCommandOutput bounds what a root step reads back from a command.
const maxCommandOutput = 64 << 10

// HostSystem is the bastion's System, which runs the system's own tools.
type HostSystem struct{}

var _ System = HostSystem{}

// LookupUser reads name from the system's user database.
func (HostSystem) LookupUser(name string) (int, int, bool, error) {
	u, err := user.Lookup(name)

	var unknown user.UnknownUserError
	if errors.As(err, &unknown) {
		return 0, 0, false, nil
	}

	if err != nil {
		return 0, 0, false, fmt.Errorf("looking up the user %s: %w", name, err)
	}

	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, false, fmt.Errorf("the user %s has a uid that is not a number", name)
	}

	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return 0, 0, false, fmt.Errorf("the user %s has a gid that is not a number", name)
	}

	return uid, gid, true, nil
}

// AddServiceUser runs useradd for a system user with its own group, no
// home directory, and no login shell.
func (HostSystem) AddServiceUser(ctx context.Context, name string) error {
	_, err := run(ctx, nil, "useradd", "--system", "--user-group", "--no-create-home",
		"--home-dir", "/nonexistent", "--shell", "/usr/sbin/nologin", name)

	return err
}

// DeleteUser runs userdel, and takes its "no such user" exit as done.
func (HostSystem) DeleteUser(ctx context.Context, name string) error {
	_, err := run(ctx, nil, "userdel", name)

	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == userdelNoUser {
		return nil
	}

	return err
}

// userdelNoUser is userdel's exit status for a user that doesn't exist.
const userdelNoUser = 6

// Systemctl runs systemctl.
func (HostSystem) Systemctl(ctx context.Context, args ...string) error {
	_, err := run(ctx, nil, "systemctl", args...)

	return err
}

// invocationForm is the form of a run's id, which systemd also hands the
// run itself as INVOCATION_ID.
var invocationForm = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Invocation asks systemctl for unit's InvocationID.
func (HostSystem) Invocation(ctx context.Context, unit string) (string, error) {
	b, err := run(ctx, nil, "systemctl", "show", "--property=InvocationID", "--value", unit)
	if err != nil {
		return "", err
	}

	return parseInvocation(unit, b)
}

// parseInvocation reads the id from what systemctl printed. A unit that
// never ran has none.
func parseInvocation(unit string, b []byte) (string, error) {
	id := strings.TrimSpace(string(b))
	if !invocationForm.MatchString(id) {
		return "", fmt.Errorf("systemd names no run of %s", unit)
	}

	return id, nil
}

// SignWithHostKey runs ssh-keygen -Y sign with msg on its standard input,
// which writes the signature to its standard output.
func (HostSystem) SignWithHostKey(ctx context.Context, keyPath, namespace string, msg []byte) ([]byte, error) {
	return run(ctx, msg, "ssh-keygen", "-q", "-Y", "sign", "-f", keyPath, "-n", namespace)
}

// run runs name with args and stdin, within commandTimeout, and returns
// its standard output. A failure names the command and the first line
// of its standard error, which none of these commands fills with a
// secret.
func run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // fixed tools with validated arguments

	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &limitedBuffer{buf: &stdout, limit: maxCommandOutput}
	cmd.Stderr = &limitedBuffer{buf: &stderr, limit: maxCommandOutput}

	if err := cmd.Run(); err != nil {
		first, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")

		return nil, fmt.Errorf("%s failed: %w: %s", name, err, first)
	}

	return stdout.Bytes(), nil
}

// limitedBuffer keeps at most limit bytes and drops the rest, so a
// command can't grow a root step's memory without bound.
type limitedBuffer struct {
	buf   *bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.limit - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(len(p), room)])
	}

	return len(p), nil
}

var _ io.Writer = (*limitedBuffer)(nil)
