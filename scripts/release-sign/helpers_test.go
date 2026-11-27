package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
	"golang.org/x/crypto/ssh"
)

var (
	testNotBefore = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	testNotAfter  = time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	testNow       = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
)

// fixture holds keys each test generates for itself, so no test ever
// touches a real signing key.
type fixture struct {
	root     ed25519.PrivateKey
	online   ed25519.PrivateKey
	serial   uint64
	from, to time.Time
	revSeq   uint64
	revoked  []uint64
	dir      string
}

func newKey(t testing.TB) ed25519.PrivateKey {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return key
}

func newFixture(t testing.TB) *fixture {
	t.Helper()

	return &fixture{
		root: newKey(t), online: newKey(t), serial: 4,
		from: testNotBefore, to: testNotAfter, revSeq: 1, dir: t.TempDir(),
	}
}

func pubOf(t testing.TB, key ed25519.PrivateKey) ssh.PublicKey {
	t.Helper()

	pub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}

	return pub
}

func signed(t testing.TB, key ed25519.PrivateKey, ns string, b []byte) []byte {
	t.Helper()

	sig, err := sigchain.Sign(key, ns, b)
	if err != nil {
		t.Fatal(err)
	}

	return sig
}

func (f *fixture) statement(t testing.TB) ([]byte, []byte) {
	t.Helper()

	st := sigchain.Statement{
		Domain: sigchain.CLIRelease.StatementDomain, Key: sigchain.KeyLine(pubOf(t, f.online)),
		Serial: f.serial, NotBefore: f.from, NotAfter: f.to,
	}

	b, err := st.Canonical()
	if err != nil {
		t.Fatal(err)
	}

	return b, signed(t, f.root, sigchain.CLIRelease.StatementDomain, b)
}

func (f *fixture) revocation(t testing.TB) ([]byte, []byte) {
	t.Helper()

	serials := f.revoked
	if serials == nil {
		serials = []uint64{}
	}

	r := sigchain.Revocation{Domain: sigchain.RevocationDomain, Sequence: f.revSeq, SignedAt: testNotBefore, Serials: serials}

	b, err := r.Canonical()
	if err != nil {
		t.Fatal(err)
	}

	return b, signed(t, f.root, sigchain.RevocationDomain, b)
}

func keyText(t testing.TB, key ed25519.PrivateKey) string {
	t.Helper()

	block, err := ssh.MarshalPrivateKey(key, "release signing test key")
	if err != nil {
		t.Fatal(err)
	}

	return string(pem.EncodeToMemory(block))
}

// environ returns the signing material as the workflow passes it.
func (f *fixture) environ(t testing.TB) map[string]string {
	t.Helper()

	st, stSig := f.statement(t)
	rev, revSig := f.revocation(t)
	b64 := base64.StdEncoding.EncodeToString

	return map[string]string{
		envKey:           keyText(t, f.online),
		envStatement:     b64(st),
		envStatementSig:  b64(stSig),
		envRevocation:    b64(rev),
		envRevocationSig: b64(revSig),
		"GITHUB_TOKEN":   "test-token",
	}
}

func (f *fixture) rootsFile(t testing.TB) string {
	t.Helper()

	path := filepath.Join(f.dir, "roots.pub")
	if err := os.WriteFile(path, []byte("# test root\n"+sigchain.KeyLine(pubOf(t, f.root))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func (f *fixture) trust(t testing.TB) sigchain.Trust {
	t.Helper()

	return sigchain.Trust{Roots: []ssh.PublicKey{pubOf(t, f.root)}}
}

func sumsFor(version string) []byte {
	var b strings.Builder

	for _, n := range []string{
		"ocfp-" + version + "-1.x86_64.rpm",
		"ocfp_" + version + "_linux_amd64.tar.gz",
		"ocfp_" + version + "_linux_arm64.tar.gz",
	} {
		fmt.Fprintf(&b, "%064x  %s\n", len(n), n)
	}

	return []byte(b.String())
}

// harness runs the command with a fixed clock, the given environment,
// and captured output.
type harness struct {
	vars   map[string]string
	now    time.Time
	client *http.Client
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func (h *harness) run(args ...string) int {
	h.stdout.Reset()
	h.stderr.Reset()

	client := h.client
	if client == nil {
		client = http.DefaultClient
	}

	e := env{
		ctx:    context.Background(),
		getenv: func(k string) string { return h.vars[k] },
		now:    func() time.Time { return h.now },
		stdout: &h.stdout,
		stderr: &h.stderr,
		http:   client,
	}

	return run(e, args)
}

// assertNoKey fails when the output holds any line of the private key's
// text.
func (h *harness) assertNoKey(t *testing.T) {
	t.Helper()

	out := h.stdout.String() + h.stderr.String()

	for _, line := range strings.Split(h.vars[envKey], "\n") {
		if strings.HasPrefix(line, "-----") || strings.TrimSpace(line) == "" {
			continue
		}

		if strings.Contains(out, line) {
			t.Fatalf("the output holds a line of the private key")
		}
	}
}

func readSet(t *testing.T, sumsPath, sigPath, setDir string) releaseverify.Files {
	t.Helper()

	read := func(p string) []byte {
		b, err := os.ReadFile(p) // #nosec G304 -- a path under t.TempDir
		if err != nil {
			t.Fatal(err)
		}

		return b
	}

	return releaseverify.Files{
		Sums:          read(sumsPath),
		SumsSig:       read(sigPath),
		Statement:     read(filepath.Join(setDir, releaseverify.StatementFile)),
		StatementSig:  read(filepath.Join(setDir, releaseverify.StatementFile+releaseverify.SignatureSuffix)),
		Revocation:    read(filepath.Join(setDir, releaseverify.RevocationFile)),
		RevocationSig: read(filepath.Join(setDir, releaseverify.RevocationFile+releaseverify.SignatureSuffix)),
	}
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func pemEncode(block *pem.Block) []byte { return pem.EncodeToMemory(block) }
