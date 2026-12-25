//go:build unix

package workerunit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// testBloc is the bloc the address vector's approval link names.
const testBloc = "ocfp-acme-prod"

// testNow is the clock every root step test runs at, inside the window
// of the test manifest set.
var testNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// testWorkerUID is the uid the test worker directory belongs to.
// A test run as an ordinary user can only chown to its own ids, so it
// uses those. A test run as root would make the worker root, which the
// rules refuse, so it uses an id of its own that root can chown to.
func testWorkerUID() int {
	if id := os.Getuid(); id != 0 {
		return id
	}

	return 4711
}

// seededKey returns an Ed25519 key made from a seed of the byte b.
func seededKey(b byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{b}, ed25519.SeedSize))
}

func keyLineOf(t testing.TB, k ed25519.PrivateKey) string {
	t.Helper()

	pub, err := ssh.NewPublicKey(k.Public())
	require.NoError(t, err)

	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

// testAddressRaw is the enrollment package's address vector.
func testAddressRaw(t testing.TB) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("..", "..", "enroll", "testdata", "address.txt"))
	require.NoError(t, err)

	return strings.TrimSpace(string(b))
}

// fakeSys stands in for the system's tools. It records every call, and
// it signs with the host key it holds, as ssh-keygen would.
type fakeSys struct {
	mu      sync.Mutex
	users   map[string][2]int
	calls   []string
	hostKey ed25519.PrivateKey
	signs   int
	failOn  map[string]error
	// onSystemctl, when set, runs in place of an unfailing systemctl.
	onSystemctl func(ctx context.Context, args ...string) error
	// invocation is the id of the worker's current run.
	invocation string
}

func (f *fakeSys) record(call string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, call)

	return f.failOn[call]
}

func (f *fakeSys) LookupUser(name string) (int, int, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	ids, ok := f.users[name]

	return ids[0], ids[1], ok, nil
}

func (f *fakeSys) AddServiceUser(_ context.Context, name string) error {
	if err := f.record("useradd " + name); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.users[name] = [2]int{os.Getuid(), os.Getgid()}

	return nil
}

func (f *fakeSys) DeleteUser(_ context.Context, name string) error {
	if err := f.record("userdel " + name); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.users, name)

	return nil
}

func (f *fakeSys) Systemctl(ctx context.Context, args ...string) error {
	if err := f.record("systemctl " + strings.Join(args, " ")); err != nil || f.onSystemctl == nil {
		return err
	}

	return f.onSystemctl(ctx, args...)
}

func (f *fakeSys) Invocation(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.invocation, nil
}

func (f *fakeSys) SignWithHostKey(_ context.Context, keyPath, namespace string, msg []byte) ([]byte, error) {
	if err := f.record("sign " + filepath.Base(keyPath)); err != nil {
		return nil, err
	}

	f.mu.Lock()
	f.signs++
	key := f.hostKey
	f.mu.Unlock()

	return sigchain.Sign(key, namespace, msg)
}

func (f *fakeSys) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.calls...)
}

// harness is a temporary bastion root with a fake system and an owner
// checker that can make any path read as owned by another uid.
type harness struct {
	t      *testing.T
	root   string
	host   Host
	sys    *fakeSys
	log    *syncBuffer
	owners map[string]int
	mu     sync.Mutex
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.buf.String()
}

// newHarness lays out a bastion that the bootstrap has configured: the
// enrollment address, the bloc name, and the host key.
func newHarness(t *testing.T) *harness {
	t.Helper()

	h := &harness{t: t, root: t.TempDir(), log: &syncBuffer{}, owners: map[string]int{}}
	h.sys = &fakeSys{users: map[string][2]int{}, hostKey: seededKey(7), failOn: map[string]error{}}

	for _, d := range []string{"/etc/bloc-worker", "/etc/ssh", "/etc/systemd/system", "/var/lib", "/usr/local/bin", "/data"} {
		require.NoError(t, os.MkdirAll(h.path(d), 0o755))
	}

	h.write(EnrollmentPath, testAddressRaw(t)+"\n", 0o644)
	h.write(BlocPath, testBloc+"\n", 0o644)
	h.write(HostPublicKeyPath, keyLineOf(t, h.sys.hostKey)+" root@bastion\n", 0o644)
	h.write(HostPrivateKeyPath, "the host's private key, which no step but the signer reads\n", 0o600)

	h.host = Host{
		Layout:  Layout{Root: h.root},
		Rules:   Rules{Owner: h.ownerOf, Log: h.log},
		Sys:     h.sys,
		RootUID: os.Getuid(),
		RootGID: os.Getgid(),
		Now:     func() time.Time { return testNow },
		Log:     h.log,
	}

	return h
}

func (h *harness) ownerOf(path string, fi fs.FileInfo) (int, int, bool) {
	h.mu.Lock()
	uid, ok := h.owners[path]
	h.mu.Unlock()

	if ok {
		return uid, uid, true
	}

	return StatOwner(path, fi)
}

// ownedByOther makes abs read as owned by a uid that is neither root's
// nor the service's.
func (h *harness) ownedByOther(abs string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.owners[h.path(abs)] = 4242
}

func (h *harness) path(abs string) string { return filepath.Join(h.root, abs) }

func (h *harness) write(abs, content string, mode fs.FileMode) {
	h.t.Helper()

	require.NoError(h.t, os.MkdirAll(filepath.Dir(h.path(abs)), 0o755))
	require.NoError(h.t, os.WriteFile(h.path(abs), []byte(content), mode))
	require.NoError(h.t, os.Chmod(h.path(abs), mode))
}

func (h *harness) read(abs string) []byte {
	h.t.Helper()

	b, err := os.ReadFile(h.path(abs))
	require.NoError(h.t, err)

	return b
}

func (h *harness) exists(abs string) bool {
	_, err := os.Lstat(h.path(abs))

	return err == nil
}

func (h *harness) mode(abs string) fs.FileMode {
	h.t.Helper()

	fi, err := os.Lstat(h.path(abs))
	require.NoError(h.t, err)

	return fi.Mode()
}

// plant puts something that breaks the file rules at abs, and returns a
// check that it is still there, unchanged, afterward.
func (h *harness) plant(kind, abs string) func() {
	h.t.Helper()

	p := h.path(abs)
	_ = os.Remove(p)

	switch kind {
	case "link":
		target := h.path("/etc/bloc-worker/target")
		require.NoError(h.t, os.WriteFile(target, []byte("target"), 0o600))
		require.NoError(h.t, os.Symlink(target, p))

		return func() {
			fi, err := os.Lstat(p)
			require.NoError(h.t, err)
			require.Equal(h.t, fs.ModeSymlink, fi.Mode()&fs.ModeSymlink, "the planted link is left in place")
			require.Equal(h.t, []byte("target"), mustRead(h.t, target), "the link's target is untouched")
		}
	case "directory":
		require.NoError(h.t, os.Mkdir(p, 0o755))

		return func() {
			fi, err := os.Lstat(p)
			require.NoError(h.t, err)
			require.True(h.t, fi.IsDir(), "the planted directory is left in place")
		}
	case "oversize":
		big := bytes.Repeat([]byte("x"), 3<<20)
		require.NoError(h.t, os.WriteFile(p, big, 0o600))
		sum := sha256.Sum256(big)

		return func() {
			got := sha256.Sum256(mustRead(h.t, p))
			require.Equal(h.t, sum, got, "the oversize file is left as it was")
		}
	case "owner":
		require.NoError(h.t, os.WriteFile(p, []byte("planted"), 0o600))
		h.ownedByOther(abs)

		return func() {
			require.Equal(h.t, []byte("planted"), mustRead(h.t, p), "the foreign file is left as it was")
		}
	default:
		h.t.Fatalf("unknown plant %q", kind)

		return nil
	}
}

func mustRead(t testing.TB, p string) []byte {
	t.Helper()

	b, err := os.ReadFile(p)
	require.NoError(t, err)

	return b
}

// plantKinds are the four breaks of the file rules every root step must
// refuse.
var plantKinds = []string{"link", "directory", "oversize", "owner"}

// requireRefused checks that err is a break of the file rules and that
// the log names abs.
func (h *harness) requireRefused(err error, abs string) {
	h.t.Helper()

	require.ErrorIs(h.t, err, enroll.ErrFileRule)
	require.Contains(h.t, h.log.String(), h.path(abs), "the log line names the path")
}
