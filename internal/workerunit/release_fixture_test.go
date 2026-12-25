//go:build unix

package workerunit

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// testArch is the architecture the install tests install for.
const testArch = "amd64"

// testChunk is the chunk size of the test binaries.
const testChunk = 256

// testBinary is a stand-in worker binary of 1,000 bytes for arch.
func testBinary(arch string) []byte {
	b := make([]byte, 1000)
	for i := range b {
		b[i] = byte(i*11+3) ^ arch[0]
	}

	return b
}

func binaryOf(arch string, data []byte) enroll.Binary {
	sum := sha256.Sum256(data)
	b := enroll.Binary{
		Arch: arch, Name: "bloc-worker-linux-" + arch, Size: int64(len(data)),
		SHA256: hex.EncodeToString(sum[:]), ChunkSize: testChunk,
	}

	for off := 0; off < len(data); off += testChunk {
		c := sha256.Sum256(data[off:min(off+testChunk, len(data))])
		b.Chunks = append(b.Chunks, hex.EncodeToString(c[:]))
	}

	return b
}

// releaseSpec describes a test release. Its zero fields take the
// defaults of a release that verifies at testNow.
type releaseSpec struct {
	version, minimum string
	serial           uint64
	from, to         time.Time
	// revoked lists the serials the release's revocation withdraws.
	revoked []uint64
	// statementKey signs the statement in place of the root.
	statementKey ed25519.PrivateKey
	// manifestKey signs the manifest in place of the online key.
	manifestKey ed25519.PrivateKey
	// binaries replaces the stand-in binaries, by architecture.
	binaries map[string][]byte
}

// testRelease is a signed manifest set, the binaries it names, and the
// root keys that verify it.
type testRelease struct {
	set      enroll.ManifestSet
	binaries map[string][]byte
	roots    sigchain.Trust
	version  string
}

func testRootKey() ed25519.PrivateKey   { return seededKey(41) }
func testOnlineKey() ed25519.PrivateKey { return seededKey(42) }

func newRelease(t testing.TB, spec releaseSpec) testRelease {
	t.Helper()

	if spec.version == "" {
		spec.version = "1.4.0"
	}

	if spec.minimum == "" {
		spec.minimum = "1.2.0"
	}

	if spec.serial == 0 {
		spec.serial = 7
	}

	if spec.from.IsZero() {
		spec.from = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	}

	if spec.to.IsZero() {
		spec.to = time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	}

	root, online := testRootKey(), testOnlineKey()
	if spec.statementKey == nil {
		spec.statementKey = root
	}

	if spec.manifestKey == nil {
		spec.manifestKey = online
	}

	bins := map[string][]byte{"amd64": testBinary("amd64"), "arm64": testBinary("arm64")}

	if spec.binaries != nil {
		bins = spec.binaries
	}

	m := enroll.Manifest{
		Domain: enroll.ManifestDomain, Version: spec.version, MinimumVersion: spec.minimum,
		BuildTime: time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC),
		Binaries:  []enroll.Binary{binaryOf("amd64", bins["amd64"]), binaryOf("arm64", bins["arm64"])},
	}

	mb, err := m.Canonical()
	require.NoError(t, err)

	pub, err := ssh.NewPublicKey(online.Public())
	require.NoError(t, err)

	st, err := sigchain.Statement{
		Domain: sigchain.WorkerManifest.StatementDomain, Key: sigchain.KeyLine(pub),
		Serial: spec.serial, NotBefore: spec.from, NotAfter: spec.to,
	}.Canonical()
	require.NoError(t, err)

	rev, err := sigchain.Revocation{
		Domain: sigchain.RevocationDomain, Sequence: 2, SignedAt: spec.from, Serials: append(slices.Clone(spec.revoked), 99),
	}.Canonical()
	require.NoError(t, err)

	rootPub, err := ssh.NewPublicKey(root.Public())
	require.NoError(t, err)

	return testRelease{
		set: enroll.ManifestSet{
			Manifest: mb, ManifestSig: signed(t, spec.manifestKey, enroll.ManifestDomain, mb),
			Statement: st, StatementSig: signed(t, spec.statementKey, sigchain.WorkerManifest.StatementDomain, st),
			Revocation: rev, RevocationSig: signed(t, root, sigchain.RevocationDomain, rev),
		},
		binaries: bins,
		roots:    sigchain.Trust{Roots: []ssh.PublicKey{rootPub}},
		version:  spec.version,
	}
}

func signed(t testing.TB, key ed25519.PrivateKey, ns string, b []byte) []byte {
	t.Helper()

	sig, err := sigchain.Sign(key, ns, b)
	require.NoError(t, err)

	return sig
}

func (r testRelease) files() map[string][]byte {
	return map[string][]byte{
		enroll.ManifestFile: r.set.Manifest, enroll.ManifestSigFile: r.set.ManifestSig,
		enroll.StatementFile: r.set.Statement, enroll.StatementSigFile: r.set.StatementSig,
		enroll.RevocationFile: r.set.Revocation, enroll.RevocationSigFile: r.set.RevocationSig,
	}
}

// stage writes the release into the staging directory as the service
// would, with the ready file's attempt.
func (h *harness) stage(r testRelease, attempt string) {
	h.t.Helper()

	for name, b := range r.files() {
		h.write(StagingDir+"/"+name, string(b), 0o644)
	}

	h.write(StagingDir+"/"+stagedBinary, string(r.binaries[testArch]), 0o644)
	h.write(StagingDir+"/"+readyFile, attempt+"\n", 0o644)
}

// testCA returns a self-signed CA certificate as PEM, and its pin.
func testCA(t testing.TB, name string) ([]byte, string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	c, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), enroll.CAPinOf(c)
}

// addressWithPin returns the address vector with its CA pin replaced.
func addressWithPin(t testing.TB, pin string) string {
	t.Helper()

	a, err := enroll.ParseAddress(testAddressRaw(t))
	require.NoError(t, err)

	a.CAPin = pin

	s, err := a.Encode()
	require.NoError(t, err)

	return s
}

// workerDirPath is the test bloc's worker directory.
func workerDirPath(t testing.TB) string {
	t.Helper()

	d, err := Dir(testBloc)
	require.NoError(t, err)

	return d
}

// makeWorkerDir makes the worker directory the bootstrap makes.
func (h *harness) makeWorkerDir() {
	h.t.Helper()

	p := h.path(workerDirPath(h.t))
	require.NoError(h.t, os.MkdirAll(p, 0o700))
	require.NoError(h.t, os.Chmod(p, 0o700))
	require.NoError(h.t, os.Chown(p, testWorkerUID(), -1))
}

// template is a bastion that Setup prepared once for the package. Each
// test that needs a prepared bastion copies it, because preparing
// writes every file durably and costs far more than a copy.
var template struct {
	sync.Once
	root string
	err  error
}

// TestMain removes the templates once the package's tests end.
func TestMain(m *testing.M) {
	code := m.Run()

	for _, root := range []string{template.root, enrolledTemplate.root} {
		if root != "" {
			_ = os.RemoveAll(root)
		}
	}

	os.Exit(code)
}

// prepared gives h's bastion the template's prepared enrollment: the
// pending directory, the service's copies, the trust directory, and the
// units, as Setup with start leaves them.
func (h *harness) prepared() {
	h.t.Helper()

	template.Do(func() {
		root, err := os.MkdirTemp("", "workerunit-template-")
		if err != nil {
			template.err = err

			return
		}

		template.root = root

		base := &harness{t: h.t, root: root, log: &syncBuffer{}, owners: map[string]int{}}
		base.sys = &fakeSys{users: map[string][2]int{}, hostKey: h.sys.hostKey, failOn: map[string]error{}}
		base.host = h.host
		base.host.Layout = Layout{Root: root}
		base.host.Rules = Rules{Owner: StatOwner, Log: base.log}
		base.host.Sys = base.sys
		base.host.Log = base.log

		for abs, mode := range map[string]os.FileMode{
			EnrollmentPath: 0o644, BlocPath: 0o644, HostPublicKeyPath: 0o644, HostPrivateKeyPath: 0o600,
		} {
			base.write(abs, string(h.read(abs)), mode)
		}

		for _, d := range []string{"/etc/systemd/system", "/var/lib", "/usr/local/bin", "/data"} {
			if template.err = os.MkdirAll(base.path(d), 0o755); template.err != nil {
				return
			}
		}

		_, template.err = base.host.Setup(context.Background(), true)
	})

	require.NoError(h.t, template.err)
	require.NoError(h.t, copyTree(template.root, h.root))

	h.sys.mu.Lock()
	h.sys.users[ServiceUser] = [2]int{os.Getuid(), os.Getgid()}
	h.sys.mu.Unlock()
}

// copyTree copies the directories and regular files of src over dst,
// keeping their modes.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		to := filepath.Join(dst, rel)

		if d.IsDir() {
			if err := os.MkdirAll(to, 0o700); err != nil {
				return err
			}

			return os.Chmod(to, info.Mode().Perm())
		}

		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}

		_ = os.Remove(to)

		if err := os.WriteFile(to, b, 0o600); err != nil {
			return err
		}

		return os.Chmod(to, info.Mode().Perm())
	})
}
