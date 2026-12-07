package vault

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// targetServer is a vault in TLS that answers a read of secret/a, and the
// PEM of the certificate it presents.
func targetServer(t *testing.T) (*httptest.Server, []byte) {
	t.Helper()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "test-target-token" {
			w.WriteHeader(http.StatusForbidden)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"k":"v"}}`))
	}))
	t.Cleanup(srv.Close)

	return srv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// writeSaferc writes a ~/.saferc under a home of the test's own with one
// target, named t1, at url.
func writeSaferc(t *testing.T, url string, skipVerify bool) {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)

	skip := "false"
	if skipVerify {
		skip = "true"
	}

	body := "version: 1\ncurrent: t1\nvaults:\n  t1:\n    url: " + url + "\n    token: test-target-token\n    skip_verify: " + skip + "\n"
	must(t, os.WriteFile(filepath.Join(home, ".saferc"), []byte(body), 0o600))
}

func TestSafeTargetURLReadsTheTarget(t *testing.T) {
	writeSaferc(t, "https://192.0.2.9:443", false)

	got, err := SafeTargetURL("t1")
	if err != nil || got != "https://192.0.2.9:443" {
		t.Fatalf("SafeTargetURL = %q, %v", got, err)
	}

	_, err = SafeTargetURL("t2")
	if err == nil {
		t.Error("a missing target has a URL")
	}
}

func TestNewClientForSafeTargetPinsTheChain(t *testing.T) {
	srv, caPEM := targetServer(t)

	// skip_verify off: the system roots do not hold the test server's CA,
	// so only the pinned CA lets the read through.
	writeSaferc(t, srv.URL, false)

	c, err := NewClientForSafeTarget("t1", caPEM)
	must(t, err)

	data, err := NewSafe(c).GetAll("secret/a")
	if err != nil || data["k"] != "v" {
		t.Fatalf("a read through the pinned client = %v, %v", data, err)
	}
}

func TestNewClientForSafeTargetRefusesAnotherChainDespiteSkipVerify(t *testing.T) {
	srv, _ := targetServer(t)

	// skip_verify on: the pinned CA still holds.
	writeSaferc(t, srv.URL, true)

	_, err := NewClientForSafeTarget("t1", []byte("not a certificate"))
	if !errors.Is(err, ErrChainCANotPEM) {
		t.Errorf("a CA that is not PEM = %v", err)
	}

	c, err := NewClientForSafeTarget("t1", selfSignedPEM(t))
	must(t, err)

	_, err = NewSafe(c).GetAll("secret/a")
	if err == nil {
		t.Fatal("a vault whose certificate does not chain to the pinned CA was read")
	}
}

// selfSignedPEM is a CA certificate of the test's own, which no test
// server's certificate chains to.
func selfSignedPEM(t *testing.T) []byte {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
