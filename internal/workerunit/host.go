package workerunit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/nats-io/nkeys"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// Host is what every root step works through: the bastion's layout, the
// file rules, the system's tools, and the clock. RootUID is the uid that
// owns the root-owned files, which is 0 on a bastion and the test's own
// uid in a test.
type Host struct {
	Layout  Layout
	Rules   Rules
	Sys     System
	RootUID int
	RootGID int
	Now     func() time.Time
	Log     io.Writer
	// NewKey generates a user nkey. It is nkeys.CreateUser on a bastion.
	NewKey func() (nkeys.KeyPair, error)

	// upgrade, when set, replaces the bounds of an upgrade.
	upgrade upgradeBounds
	// reached, when set, is called with the name of each step an upgrade
	// has finished.
	reached func(step string)
}

// NewHost returns the Host of a bastion.
func NewHost(log io.Writer) Host {
	return Host{
		Rules:  Rules{Owner: StatOwner, Log: log},
		Sys:    HostSystem{},
		Now:    time.Now,
		Log:    log,
		NewKey: nkeys.CreateUser,
	}
}

func (h Host) now() time.Time {
	if h.Now == nil {
		return time.Now()
	}

	return h.Now()
}

func (h Host) logf(format string, args ...any) {
	if h.Log != nil {
		_, _ = fmt.Fprintf(h.Log, format+"\n", args...)
	}
}

// p maps an absolute bastion path beneath the layout's root.
func (h Host) p(abs string) string { return h.Layout.P(abs) }

// rootFile is what a root-owned input must be: owned by root, never
// writable by its group or others, and at most limit bytes.
func (h Host) rootFile(limit int64) Expect {
	return Expect{UID: h.RootUID, Limit: limit}
}

// readRoot reads a root-owned file at abs.
func (h Host) readRoot(abs string, want Expect) ([]byte, error) {
	return h.Rules.ReadFound(h.p(filepath.Dir(abs)), filepath.Base(abs), want)
}

// Inputs are the root-owned inputs of the enrollment.
type Inputs struct {
	Raw     string
	Address enroll.Address
	Bloc    string
	HostKey string
}

// ErrNotConfigured reports a bastion with no enrollment address, whose
// enrollment service stays stopped until configure gives it one.
var ErrNotConfigured = errors.New("this bastion has no enrollment address yet")

// ErrWorkerInstalled reports a bastion whose bloc worker is installed,
// so its enrollment is finished. Prepare and configure change nothing
// there, because a new request would ask to enroll the bastion twice.
var ErrWorkerInstalled = errors.New("the bloc worker is installed, so the enrollment is finished")

// ReadInputs reads the enrollment address, the bloc name, and the host
// public key, each from its root-owned file under the file rules.
func (h Host) ReadInputs() (Inputs, error) {
	raw, err := h.readRoot(EnrollmentPath, Expect{UID: h.RootUID, Mode: 0o644, Limit: enroll.MaxAddress + 1})
	if errors.Is(err, ErrMissing) {
		return Inputs{}, fmt.Errorf("%w: %s is not there", ErrNotConfigured, EnrollmentPath)
	}

	if err != nil {
		return Inputs{}, err
	}

	in := Inputs{Raw: strings.TrimSpace(string(raw))}

	if !strings.HasPrefix(in.Raw, "https://") {
		return Inputs{}, fmt.Errorf("%s does not hold an https:// enrollment address", EnrollmentPath)
	}

	if in.Address, err = enroll.ParseAddress(in.Raw); err != nil {
		return Inputs{}, fmt.Errorf("%s: %w", EnrollmentPath, err)
	}

	bloc, err := h.readRoot(BlocPath, Expect{UID: h.RootUID, Mode: 0o644, Limit: 64})
	if err != nil {
		return Inputs{}, fmt.Errorf("reading the bloc name: %w", err)
	}

	in.Bloc = strings.TrimSpace(string(bloc))
	if !enroll.ValidBloc(in.Bloc) {
		return Inputs{}, fmt.Errorf("%s does not hold a bloc name", BlocPath)
	}

	key, err := h.readRoot(HostPublicKeyPath, h.rootFile(enroll.MaxSmallFile))
	if err != nil {
		return Inputs{}, fmt.Errorf("%w: %w", ErrNoHostKey, err)
	}

	in.HostKey = strings.TrimSpace(string(key))

	if _, err := enroll.HostKeyDigest(in.HostKey); err != nil {
		return Inputs{}, fmt.Errorf("%w: %w", ErrNoHostKey, err)
	}

	return in, nil
}

// serviceIDs returns the service user's uid and gid, and creates the
// user when create is set and the user is missing.
func (h Host) serviceIDs(ctx context.Context, create bool) (int, int, error) {
	uid, gid, found, err := h.Sys.LookupUser(ServiceUser)
	if err != nil {
		return 0, 0, err
	}

	if found {
		return uid, gid, nil
	}

	if !create {
		return 0, 0, fmt.Errorf("the user %s does not exist", ServiceUser)
	}

	if err := h.Sys.AddServiceUser(ctx, ServiceUser); err != nil {
		return 0, 0, err
	}

	uid, gid, found, err = h.Sys.LookupUser(ServiceUser)
	if err != nil {
		return 0, 0, err
	}

	if !found {
		return 0, 0, fmt.Errorf("the user %s is missing after it was created", ServiceUser)
	}

	return uid, gid, nil
}

// ensureDir makes the directory at abs, owned by uid and gid at mode,
// under the file rules. Its parent must already exist.
func (h Host) ensureDir(abs string, uid, gid int, mode fs.FileMode) error {
	if _, err := ensureDir(h.p(filepath.Dir(abs)), filepath.Base(abs), uid, gid, mode, h.Rules.Owner); err != nil {
		h.logf("refused %s: %v; it is left in place", abs, err)

		return fmt.Errorf("%w: %s: %w", enroll.ErrFileRule, abs, err)
	}

	return nil
}

// ensureParents makes each missing parent of abs as a root-owned
// directory at mode 0755, as install -d would, without following a link.
func (h Host) ensureParents(abs string) error {
	var chain []string

	for d := filepath.Dir(abs); d != "/" && d != "."; d = filepath.Dir(d) {
		chain = append([]string{d}, chain...)
	}

	for _, d := range chain {
		if err := h.ensureDir(d, h.RootUID, h.RootGID, 0o755); err != nil {
			return err
		}
	}

	return nil
}

// modeOf returns a permission as a file mode.
func modeOf(perm uint32) fs.FileMode { return fs.FileMode(perm) & fs.ModePerm }
