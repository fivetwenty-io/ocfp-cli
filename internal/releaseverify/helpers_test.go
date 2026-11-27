package releaseverify

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/sigchain"
	"golang.org/x/crypto/ssh"
)

var (
	testNotBefore = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	testNotAfter  = time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	testNow       = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
)

const testVersion = "0.7.0"

// testChain holds keys that each test generates for itself, so no test
// ever touches a real signing key.
type testChain struct {
	root   ed25519.PrivateKey
	online ed25519.PrivateKey
	serial uint64
	from   time.Time
	to     time.Time
}

func newKey(t testing.TB) ed25519.PrivateKey {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return key
}

func newChain(t testing.TB) *testChain {
	t.Helper()

	return &testChain{root: newKey(t), online: newKey(t), serial: 7, from: testNotBefore, to: testNotAfter}
}

func sshPub(t testing.TB, key ed25519.PrivateKey) ssh.PublicKey {
	t.Helper()

	pub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}

	return pub
}

func (c *testChain) trust(t testing.TB) sigchain.Trust {
	t.Helper()

	return sigchain.Trust{Roots: []ssh.PublicKey{sshPub(t, c.root)}}
}

func sign(t testing.TB, key ed25519.PrivateKey, ns string, b []byte) []byte {
	t.Helper()

	sig, err := sigchain.Sign(key, ns, b)
	if err != nil {
		t.Fatal(err)
	}

	return sig
}

func (c *testChain) statement(t testing.TB, kind sigchain.Kind) ([]byte, []byte) {
	t.Helper()

	st := sigchain.Statement{
		Domain: kind.StatementDomain, Key: sigchain.KeyLine(sshPub(t, c.online)), Serial: c.serial,
		NotBefore: c.from, NotAfter: c.to,
	}

	b, err := st.Canonical()
	if err != nil {
		t.Fatal(err)
	}

	return b, sign(t, c.root, kind.StatementDomain, b)
}

func (c *testChain) revocation(t testing.TB, seq uint64, serials ...uint64) ([]byte, []byte) {
	t.Helper()

	if serials == nil {
		serials = []uint64{}
	}

	r := sigchain.Revocation{Domain: sigchain.RevocationDomain, Sequence: seq, SignedAt: testNotBefore, Serials: serials}

	b, err := r.Canonical()
	if err != nil {
		t.Fatal(err)
	}

	return b, sign(t, c.root, sigchain.RevocationDomain, b)
}

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:])
}

// sumsFor builds a SHA256SUMS file in goreleaser's layout for version,
// with both linux tarballs, a darwin tarball, a zip, and an rpm whose
// name does not carry the version prefix.
func sumsFor(version string) []byte {
	names := []string{
		"ocfp-" + version + "-1.x86_64.rpm",
		"ocfp_" + version + "_darwin_arm64.tar.gz",
		"ocfp_" + version + "_linux_amd64.tar.gz",
		"ocfp_" + version + "_linux_arm64.tar.gz",
		"ocfp_" + version + "_windows_amd64.zip",
	}

	var out string
	for _, n := range names {
		out += fmt.Sprintf("%s  %s\n", digestOf("contents of "+n), n)
	}

	return []byte(out)
}

// files returns a whole, valid signature set over sums.
func (c *testChain) files(t testing.TB, sums []byte) Files {
	t.Helper()

	st, stSig := c.statement(t, sigchain.CLIRelease)
	rev, revSig := c.revocation(t, 1)

	return Files{
		Sums:          sums,
		SumsSig:       sign(t, c.online, sigchain.CLIRelease.PayloadNamespace, sums),
		Statement:     st,
		StatementSig:  stSig,
		Revocation:    rev,
		RevocationSig: revSig,
	}
}
