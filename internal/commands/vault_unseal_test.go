package commands

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

const (
	unsealShareA = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	unsealShareB = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB="
)

// unsealNode is a vault node over TLS that opens on two shares.
type unsealNode struct {
	mu     sync.Mutex
	shares map[string]bool
	addr   string
	cert   *x509.Certificate
}

func newUnsealNode(t *testing.T, certs ...tls.Certificate) *unsealNode {
	t.Helper()

	n := &unsealNode{shares: map[string]bool{}}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()

		if r.Method == http.MethodPost {
			var req struct {
				Key string `json:"key"`
			}

			_ = json.NewDecoder(r.Body).Decode(&req)
			n.shares[req.Key] = true
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"type": "shamir", "initialized": true, "sealed": len(n.shares) < 2, "n": 3, "t": 2, "progress": len(n.shares) % 2,
		})
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: certs}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	n.addr, n.cert = strings.TrimPrefix(srv.URL, "https://"), srv.Certificate()

	return n
}

func (n *unsealNode) given() int {
	n.mu.Lock()
	defer n.mu.Unlock()

	return len(n.shares)
}

func (n *unsealNode) ca() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: n.cert.Raw})
}

// unsealHost is a bastion with a bloc's vault env, whose secrets vault
// answers only when vaultCA is set.
type unsealHost struct {
	deps    vaultUnsealDeps
	vaultCA []byte
	typed   []string
	stdin   string

	// echo is the terminal's echo, and echoes each change to it.
	echo   bool
	echoes []bool
}

func newUnsealHost(t *testing.T, nodes ...*unsealNode) *unsealHost {
	t.Helper()

	h := &unsealHost{echo: true}
	h.deps = vaultUnsealDeps{
		flagBloc:    func() string { return "" },
		resolve:     func() string { return "lab" },
		kit:         func(string) (string, error) { return "openbao", nil },
		deployments: t.TempDir(),
		stateHome:   t.TempDir(),
		targetURL:   func(string) (string, error) { return "", errors.New("no target") },
		blocCA: func(_ context.Context, bloc, base string) ([]byte, error) {
			if bloc != "lab" || base != "secret/lab/mgmt/openbao" {
				t.Errorf("read the CA of bloc %q at %q", bloc, base)
			}

			if h.vaultCA == nil {
				return nil, errors.New("sealed")
			}

			return h.vaultCA, nil
		},
		nodes: func(string, string) ([]string, error) {
			addrs := make([]string, 0, len(nodes))
			for _, n := range nodes {
				addrs = append(addrs, n.addr)
			}

			return addrs, nil
		},
		terminal: func() bool { return true },
		setEcho: func(on bool) error {
			h.echo = on
			h.echoes = append(h.echoes, on)

			return nil
		},
		readHidden: func(context.Context) ([]byte, error) {
			if h.echo {
				t.Error("asked for a key with the echo on")
			}

			if len(h.typed) == 0 {
				return nil, nil
			}

			next := h.typed[0]
			h.typed = h.typed[1:]

			return []byte(next), nil
		},
	}

	return h
}

func (h *unsealHost) run(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	cmd := newVaultUnsealCmd(h.deps)
	cmd.SetArgs(args)
	cmd.SetIn(strings.NewReader(h.stdin))
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.ExecuteContext(context.Background())

	text := out.String()
	if err != nil {
		text += err.Error()
	}

	for _, s := range []string{unsealShareA, unsealShareB} {
		assert.NotContains(t, text, s, "the output holds a key")
	}

	return text, err
}

func TestVaultUnseal_OpensEveryNodeWithTheKeptCA(t *testing.T) {
	t.Parallel()

	a, b := newUnsealNode(t), newUnsealNode(t)
	h := newUnsealHost(t, a, b)
	h.typed = []string{unsealShareA, unsealShareB}
	require.NoError(t, vaultunseal.KeepCA(h.deps.stateHome, "lab-mgmt", a.ca()))

	out, err := h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, "Every node is open.")
	assert.Equal(t, 2, a.given())
	assert.Equal(t, 2, b.given())
}

// signer is a CA whose certificate expires when a test says.
type signer struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newSigner(t *testing.T, notAfter time.Time) signer {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	//nolint:exhaustruct // a certificate has many fields
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "the vault's CA"}, //nolint:exhaustruct // a name is enough
		NotBefore: notAfter.Add(-48 * time.Hour), NotAfter: notAfter,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return signer{cert: cert, key: key}
}

func (s signer) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.cert.Raw})
}

// issue signs a node's certificate.
func (s signer) issue(t *testing.T, notAfter time.Time) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)

	//nolint:exhaustruct // a certificate has many fields
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "a vault node"}, //nolint:exhaustruct // a name is enough
		NotBefore: notAfter.Add(-48 * time.Hour), NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, s.cert, &key.PublicKey, s.key)
	require.NoError(t, err)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key} //nolint:exhaustruct // the rest is optional
}

// requireKept fails unless the host keeps want, or no CA when want is nil.
func (h *unsealHost) requireKept(t *testing.T, want []byte) {
	t.Helper()

	kept, err := vaultunseal.KeptCA(h.deps.stateHome, "lab-mgmt")
	if want == nil {
		require.ErrorIs(t, err, os.ErrNotExist)

		return
	}

	require.NoError(t, err)
	assert.Equal(t, string(want), string(kept))
}

// openVault is a host whose vault is open and signed for by its own CA.
func openVault(t *testing.T) (*unsealHost, signer) {
	t.Helper()

	soon := time.Now().Add(time.Hour)
	ca := newSigner(t, soon)
	n := newUnsealNode(t, ca.issue(t, soon))
	n.shares = map[string]bool{"x": true, "y": true}

	h := newUnsealHost(t, n)
	h.vaultCA = ca.pem()

	return h, ca
}

// A run while the vault is open keeps the CA that a run needs once it isn't,
// and every later run trusts that CA. The vault can be read over a link that
// checks no certificate, so a person compares the CA's fingerprint first.
func TestVaultUnseal_AnOpenVaultLeavesItsCA(t *testing.T) {
	t.Parallel()

	h, ca := openVault(t)

	for _, answer := range []string{"", "\n", "y\n", "no\n"} {
		h.stdin = answer
		out, err := h.run(t)
		require.NoError(t, err, "the vault is open whatever the answer")
		assert.Contains(t, out, unsealFingerprint(ca.cert))
		assert.Contains(t, out, "keeps no copy")
		h.requireKept(t, nil)
	}

	h.stdin = "yes\n"
	out, err := h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, unsealFingerprint(ca.cert))
	h.requireKept(t, ca.pem())
	assert.True(t, h.echo, "the question left the echo off")

	// The kept copy is trusted from then on, so nothing is asked.
	h.stdin = ""
	out, err = h.run(t)
	require.NoError(t, err)
	assert.NotContains(t, out, "Type yes")
}

func TestVaultUnseal_KeepsNoCAThatNobodyCanCompare(t *testing.T) {
	t.Parallel()

	h, _ := openVault(t)
	h.stdin, h.deps.terminal = "yes\n", func() bool { return false }

	out, err := h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, "Every node is open.")
	assert.Contains(t, out, "keeps no copy")
	assert.NotContains(t, out, "Type yes")
	h.requireKept(t, nil)
}

// stopReader is a person who interrupts the run at the question.
type stopReader struct{ stop, done func() }

func (r stopReader) Read([]byte) (int, error) {
	r.stop()
	r.done()

	return 0, io.EOF
}

func TestVaultUnseal_AnInterruptAtTheCAQuestion(t *testing.T) {
	t.Parallel()

	h, _ := openVault(t)

	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})

	cmd := newVaultUnsealCmd(h.deps)
	cmd.SetArgs(nil)
	cmd.SetIn(stopReader{stop: cancel, done: func() { <-over }})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	err := cmd.ExecuteContext(ctx)

	close(over)
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, h.echo)
	h.requireKept(t, nil)
}

// The bloc's vault can be read over a link that checks no certificate, so
// whoever answers at the nodes' addresses could answer for the vault as well,
// and vouch for itself. The kept CA stands until a person names another.
func TestVaultUnseal_OnlyAPersonReplacesTheKeptCA(t *testing.T) {
	t.Parallel()

	old, err := artifacts.GenerateInternalCA("lab")
	require.NoError(t, err)

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.typed = []string{unsealShareA, unsealShareB}
	require.NoError(t, vaultunseal.KeepCA(h.deps.stateHome, "lab-mgmt", []byte(old.CertPEM)))

	out, err := h.run(t)
	require.Error(t, err)
	assert.Contains(t, out, "--ca")
	assert.Zero(t, n.given(), "a node that the CA does not vouch for got a key")

	h.vaultCA = n.ca()
	out, err = h.run(t)
	require.Error(t, err)
	assert.Contains(t, out, "--ca")
	assert.Zero(t, n.given(), "the vault's own word replaced the kept CA")

	named := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(named, n.ca(), 0o600))
	_, err = h.run(t, "--ca", named)
	require.NoError(t, err)

	kept, err := vaultunseal.KeptCA(h.deps.stateHome, "lab-mgmt")
	require.NoError(t, err)
	assert.Equal(t, string(n.ca()), string(kept))
}

// A kept copy that can't be read could be the one that says no.
func TestVaultUnseal_AKeptCAThatCannotBeRead(t *testing.T) {
	t.Parallel()

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.vaultCA, h.stdin, h.typed = n.ca(), "yes\n", []string{unsealShareA, unsealShareB}
	require.NoError(t, os.MkdirAll(filepath.Join(h.deps.stateHome, "vault", "lab-mgmt", "ca.pem"), 0o700))

	_, err := h.run(t)
	require.Error(t, err)
	assert.Zero(t, n.given())
}

// The CA is read again once the vault is open, and it is kept only when it
// signed what the nodes presented.
func TestVaultUnseal_KeepsNoCAThatVouchesForNoNode(t *testing.T) {
	t.Parallel()

	other, err := artifacts.GenerateInternalCA("other")
	require.NoError(t, err)

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.stdin, h.typed = "yes\n", []string{unsealShareA, unsealShareB}
	h.deps.blocCA = func(context.Context, string, string) ([]byte, error) {
		if n.given() < 2 {
			return nil, errors.New("sealed")
		}

		return []byte(other.CertPEM), nil
	}

	_, err = h.run(t)
	require.NoError(t, err)
	_, err = vaultunseal.KeptCA(h.deps.stateHome, "lab-mgmt")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestVaultUnseal_TheCAFlag(t *testing.T) {
	t.Parallel()

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.typed = []string{unsealShareA, unsealShareB}

	other, err := artifacts.GenerateInternalCA("other")
	require.NoError(t, err)

	good, bad := filepath.Join(t.TempDir(), "ca.pem"), filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(good, n.ca(), 0o600))
	require.NoError(t, os.WriteFile(bad, []byte(other.CertPEM), 0o600))

	_, err = h.run(t, "--ca", bad)
	require.Error(t, err)
	assert.Zero(t, n.given())

	_, err = vaultunseal.KeptCA(h.deps.stateHome, "lab-mgmt")
	require.ErrorIs(t, err, os.ErrNotExist, "a CA that vouches for no node was kept")

	// The CA is kept even while the vault waits for further keys.
	h.typed = nil
	_, err = h.run(t, "--ca", good)
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)

	kept, err := vaultunseal.KeptCA(h.deps.stateHome, "lab-mgmt")
	require.NoError(t, err)
	assert.Equal(t, string(n.ca()), string(kept))

	h.typed = []string{unsealShareA, unsealShareB}
	_, err = h.run(t, "--ca", good)
	require.NoError(t, err)
}

// With no copy of the CA anywhere, a person compares the fingerprint.
func TestVaultUnseal_APersonAcceptsTheFingerprint(t *testing.T) {
	t.Parallel()

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.typed = []string{unsealShareA, unsealShareB}

	for _, answer := range []string{"", "\n", "y\n", "no\n"} {
		h.stdin = answer
		_, err := h.run(t)
		require.Error(t, err, "%q", answer)
		assert.Zero(t, n.given())
	}

	h.stdin = "yes\n"
	out, err := h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, unsealFingerprint(n.cert))

	// One fingerprint can't stand for two certificates.
	other, err := artifacts.GenerateInternalCA("other")
	require.NoError(t, err)
	pair, err := tls.X509KeyPair([]byte(other.CertPEM), []byte(other.KeyPEM))
	require.NoError(t, err)

	first, second := newUnsealNode(t), newUnsealNode(t, pair)
	h = newUnsealHost(t, first, second)
	h.stdin, h.typed = "yes\n", []string{unsealShareA, unsealShareB}
	_, err = h.run(t)
	require.ErrorIs(t, err, errUnsealMixed)
	assert.Zero(t, first.given()+second.given())

	// Nobody can compare anything without a terminal.
	sealed := newUnsealNode(t)
	h = newUnsealHost(t, sealed)
	h.stdin, h.deps.terminal = "yes\n", func() bool { return false }
	_, err = h.run(t)
	require.ErrorIs(t, err, errUnsealTerminal)
	assert.Zero(t, sealed.given())
}

func TestVaultUnseal_KeysComeOnlyFromATerminal(t *testing.T) {
	t.Parallel()

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.stdin = unsealShareA + "\n" + unsealShareB + "\n"
	h.deps.terminal = func() bool { return false }
	require.NoError(t, vaultunseal.KeepCA(h.deps.stateHome, "lab-mgmt", n.ca()))

	out, err := h.run(t)
	require.ErrorIs(t, err, errUnsealTerminal)
	assert.Contains(t, out, "terminal")
	assert.Zero(t, n.given())

	// An argument that isn't a bloc is refused, and not repeated.
	out, err = h.run(t, unsealShareA)
	require.Error(t, err)
	assert.NotContains(t, out, unsealShareA)
}

func TestVaultUnseal_WhereTheNodesComeFrom(t *testing.T) {
	t.Parallel()

	h := newUnsealHost(t)
	h.deps.nodes = vaultunseal.ManifestNodes

	_, _, err := unsealNodes(h.deps, "lab", nil)
	require.Error(t, err)

	h.deps.targetURL = func(name string) (string, error) {
		assert.Equal(t, "lab-mgmt", name)

		return "https://10.0.0.5", nil
	}

	got, note, err := unsealNodes(h.deps, "lab", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.5:443"}, got)
	assert.Contains(t, note, "--node", "it says that other nodes may be missing")

	dir := filepath.Join(h.deps.deployments, "openbao", ".genesis", "manifests")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lab-mgmt.yml"), []byte(
		"instance_groups: [{name: openbao, networks: [{static_ips: [10.0.0.5, 10.0.1.5]}]}]"), 0o600))

	got, note, err = unsealNodes(h.deps, "lab", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.5:443", "10.0.1.5:443"}, got)
	assert.Empty(t, note)

	got, _, err = unsealNodes(h.deps, "lab", []string{"10.9.0.5", "10.9.1.5:8200", "fd00::5", "10.9.0.5"})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.9.0.5:443", "10.9.1.5:8200", "[fd00::5]:443"}, got)

	_, _, err = unsealNodes(h.deps, "lab", []string{"https://10.9.0.5/x"})
	require.Error(t, err)
}

// The bloc's config can be what is broken on the day the vault is sealed, and
// the manifest of the last deploy still says which backend the bloc has.
func TestUnsealKit_WithoutTheBlocsConfig(t *testing.T) {
	t.Parallel()

	h := newUnsealHost(t)
	h.deps.kit = func(string) (string, error) { return "", errors.New("no config") }

	for _, kit := range []string{"openbao", "vault"} {
		h.deps.nodes = func(path, group string) ([]string, error) {
			if group != kit || path != filepath.Join(h.deps.deployments, kit, ".genesis", "manifests", "lab-mgmt.yml") {
				return nil, os.ErrNotExist
			}

			return []string{"192.0.2.1:443"}, nil
		}

		assert.Equal(t, kit, unsealKit(h.deps, "lab"))
	}

	h.deps.nodes = func(string, string) ([]string, error) { return nil, os.ErrNotExist }
	assert.Equal(t, "openbao", unsealKit(h.deps, "lab"))
}

// A holder can paste several keys at once, or type ahead of the prompt, so the
// echo is off between the prompts too. Only the answer to a question shows.
func TestVaultUnseal_TheEchoIsOffAllAlong(t *testing.T) {
	t.Parallel()

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.stdin, h.typed = "yes\n", []string{unsealShareA, unsealShareB}

	_, err := h.run(t)
	require.NoError(t, err)
	assert.Equal(t, []bool{false, true, false, true}, h.echoes)

	h = newUnsealHost(t, newUnsealNode(t))
	h.stdin = "no\n"
	_, err = h.run(t)
	require.Error(t, err)
	assert.True(t, h.echo, "a refused run left the echo off")

	h = newUnsealHost(t, newUnsealNode(t))
	h.stdin, h.deps.setEcho = "yes\n", func(bool) error { return errors.New("no such terminal") }
	h.deps.readHidden = func(context.Context) ([]byte, error) {
		t.Error("asked for a key on a terminal that shows it")

		return nil, nil
	}
	_, err = h.run(t)
	require.Error(t, err)
}

// On a bloc that is older than this command, one node can restart while the
// vault still answers. The CA is then read from the vault in the same run that
// asks for keys, over a link that may check no certificate, so a person has to
// compare the fingerprint before any key is asked for.
func TestVaultUnseal_TheVaultsWordAloneGetsNoKey(t *testing.T) {
	t.Parallel()

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.vaultCA, h.typed = n.ca(), []string{unsealShareA, unsealShareB}

	for _, answer := range []string{"", "\n", "no\n"} {
		h.stdin = answer
		out, err := h.run(t)
		require.ErrorIs(t, err, errUnsealDeclined)
		assert.Contains(t, out, unsealFingerprint(n.cert))
		assert.Len(t, h.typed, 2, "asked for a key before the answer")
		assert.Zero(t, n.given())

		_, err = vaultunseal.KeptCA(h.deps.stateHome, "lab-mgmt")
		require.ErrorIs(t, err, os.ErrNotExist, "kept a CA that a person had just declined")
	}

	h.stdin = "yes\n"
	_, err := h.run(t)
	require.NoError(t, err)
	assert.Equal(t, 2, n.given())

	kept, err := vaultunseal.KeptCA(h.deps.stateHome, "lab-mgmt")
	require.NoError(t, err)
	assert.Equal(t, string(n.ca()), string(kept))
}

// A CA that is kept vouches for nodes on every later run, so one that only the
// vault gave is kept unchecked just when no node needs a key.
func TestVaultUnseal_KeepsNoUncheckedCAWhileANodeIsSealed(t *testing.T) {
	t.Parallel()

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.vaultCA, h.deps.terminal = n.ca(), func() bool { return false }

	_, err := h.run(t)
	require.ErrorIs(t, err, errUnsealTerminal)
	_, err = vaultunseal.KeptCA(h.deps.stateHome, "lab-mgmt")
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Once a person has compared a certificate, only a node that presents it gets
// a key, whatever else the CA in the vault signed.
func TestVaultUnseal_OnlyTheComparedCertificateGetsAKey(t *testing.T) {
	t.Parallel()

	other, err := artifacts.GenerateInternalCA("other")
	require.NoError(t, err)
	pair, err := tls.X509KeyPair([]byte(other.CertPEM), []byte(other.KeyPEM))
	require.NoError(t, err)

	first, second := newUnsealNode(t), newUnsealNode(t, pair)
	h := newUnsealHost(t, first, second)
	h.vaultCA = append(first.ca(), second.ca()...)
	h.stdin, h.typed = "yes\n", []string{unsealShareA, unsealShareB}

	_, err = h.run(t)
	require.ErrorIs(t, err, errUnsealMixed)
	assert.Zero(t, first.given()+second.given())
}

// The vault's answer can hold a further CA beside the right one. Keeping it
// would let its owner stand in for a node on the next run.
func TestVaultUnseal_KeepsOnlyTheCAThatVouches(t *testing.T) {
	t.Parallel()

	other, err := artifacts.GenerateInternalCA("other")
	require.NoError(t, err)

	n := newUnsealNode(t)
	h := newUnsealHost(t, n)
	h.vaultCA = append([]byte(other.CertPEM), n.ca()...)
	h.stdin, h.typed = "yes\n", []string{unsealShareA, unsealShareB}

	_, err = h.run(t)
	require.NoError(t, err)

	kept, err := vaultunseal.KeptCA(h.deps.stateHome, "lab-mgmt")
	require.NoError(t, err)
	assert.Equal(t, string(n.ca()), string(kept))
}

// expiredVault is a sealed vault whose CA certificate expires at caEnds and
// whose node's certificate expires at nodeEnds.
func expiredVault(t *testing.T, caEnds, nodeEnds time.Time) (*unsealHost, *unsealNode, signer) {
	t.Helper()

	ca := newSigner(t, caEnds)
	n := newUnsealNode(t, ca.issue(t, nodeEnds))
	h := newUnsealHost(t, n)
	h.typed = []string{unsealShareA, unsealShareB}

	return h, n, ca
}

// A vault that was left alone for long enough comes back from a restart with
// an expired certificate, and Genesis can't renew it while the vault is
// sealed. A person who knows the certificate can still open the vault.
func TestVaultUnseal_AnExpiredCertificate(t *testing.T) {
	t.Parallel()

	past, soon := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)

	for name, c := range map[string]struct {
		caEnds, nodeEnds time.Time
		from             string
		says             string
		kept             bool
	}{
		"expired leaf, kept CA":        {soon, past, "kept", "its certificate expired on ", true},
		"expired CA, kept CA":          {past, soon, "kept", "the CA certificate that signed it expired on ", true},
		"expired leaf, --ca":           {soon, past, "flag", "its certificate expired on ", true},
		"expired CA, --ca":             {past, soon, "flag", "the CA certificate that signed it expired on ", false},
		"expired leaf, vault's CA":     {soon, past, "vault", "its certificate expired on ", true},
		"expired CA, vault's CA":       {past, soon, "vault", "the CA certificate that signed it expired on ", false},
		"both expired, the vault's CA": {past, past, "vault", "the CA certificate that signed it on ", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, n, ca := expiredVault(t, c.caEnds, c.nodeEnds)

			var (
				args   []string
				before []byte
			)

			switch c.from {
			case "kept":
				// The copy is older than the day its CA expired on.
				before = ca.pem()
				path := filepath.Join(h.deps.stateHome, "vault", "lab-mgmt", "ca.pem")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, before, 0o600))
			case "flag":
				file := filepath.Join(t.TempDir(), "ca.pem")
				require.NoError(t, os.WriteFile(file, ca.pem(), 0o600))

				args = []string{"--ca", file}
			default:
				h.vaultCA = ca.pem()
			}

			for _, answer := range []string{"", "\n", "no\n"} {
				h.stdin = answer
				out, err := h.run(t, args...)
				require.ErrorIs(t, err, errUnsealDeclined)
				assert.Contains(t, out, c.says)
				assert.Contains(t, out, unsealFingerprint(n.cert))
				assert.Zero(t, n.given())
				assert.Len(t, h.typed, 2, "asked for a key before the answer")
				h.requireKept(t, before)
			}

			h.stdin = "yes\n"
			out, err := h.run(t, args...)
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(out, "Type yes"))
			assert.Equal(t, 2, n.given())

			if c.kept {
				h.requireKept(t, ca.pem())
			} else {
				h.requireKept(t, nil)
				assert.Contains(t, out, "could not be kept")
			}
		})
	}
}

func TestVaultUnseal_AnExpiredCertificateWithoutATerminal(t *testing.T) {
	t.Parallel()

	h, n, ca := expiredVault(t, time.Now().Add(time.Hour), time.Now().Add(-time.Hour))
	h.stdin, h.deps.terminal = "yes\n", func() bool { return false }
	require.NoError(t, vaultunseal.KeepCA(h.deps.stateHome, "lab-mgmt", ca.pem()))

	out, err := h.run(t)
	require.ErrorIs(t, err, errUnsealTerminal)
	assert.Contains(t, out, "expired on ")
	assert.Zero(t, n.given())
}

// An expired certificate that another CA signed is a stranger's, and nobody is
// asked to accept it.
func TestVaultUnseal_AnExpiredCertificateOfAnotherCA(t *testing.T) {
	t.Parallel()

	h, n, _ := expiredVault(t, time.Now().Add(time.Hour), time.Now().Add(-time.Hour))
	h.stdin = "yes\n"
	require.NoError(t, vaultunseal.KeepCA(h.deps.stateHome, "lab-mgmt", newSigner(t, time.Now().Add(time.Hour)).pem()))

	out, err := h.run(t)
	require.ErrorIs(t, err, errUnsealCA)
	assert.NotContains(t, out, "Type yes")
	assert.Zero(t, n.given())
}

// A node that missed a deploy still presents the certificate from before, and
// that one alone needs a person.
func TestVaultUnseal_OnlyOneNodesCertificateExpired(t *testing.T) {
	t.Parallel()

	past, soon := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	ca := newSigner(t, soon)
	good, old := newUnsealNode(t, ca.issue(t, soon)), newUnsealNode(t, ca.issue(t, past))
	stranger := newUnsealNode(t, newSigner(t, soon).issue(t, past))

	h := newUnsealHost(t, good, old, stranger)
	h.stdin, h.typed = "yes\n", []string{unsealShareA, unsealShareB}
	require.NoError(t, vaultunseal.KeepCA(h.deps.stateHome, "lab-mgmt", ca.pem()))

	out, err := h.run(t)
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
	assert.Contains(t, out, unsealFingerprint(old.cert))
	assert.NotContains(t, out, unsealFingerprint(good.cert))
	assert.NotContains(t, out, unsealFingerprint(stranger.cert))
	assert.Equal(t, 2, good.given())
	assert.Equal(t, 2, old.given())
	assert.Zero(t, stranger.given())
}

// A host whose clock went back sees a certificate that is not valid yet.
func TestVaultUnseal_ACertificateThatIsNotValidYet(t *testing.T) {
	t.Parallel()

	h, n, ca := expiredVault(t, time.Now().Add(time.Hour), time.Now().Add(72*time.Hour))
	require.NoError(t, vaultunseal.KeepCA(h.deps.stateHome, "lab-mgmt", ca.pem()))

	out, err := h.run(t)
	require.ErrorIs(t, err, vaultunseal.ErrTooEarly)
	assert.Contains(t, out, "clock")
	assert.Zero(t, n.given())
}

func TestReadLine(t *testing.T) {
	t.Parallel()

	in := strings.NewReader("yes\r\nleft for the hidden prompt\n")
	assert.Equal(t, "yes", readLine(in))

	rest, err := io.ReadAll(in)
	require.NoError(t, err)
	assert.Equal(t, "left for the hidden prompt\n", string(rest))
}
