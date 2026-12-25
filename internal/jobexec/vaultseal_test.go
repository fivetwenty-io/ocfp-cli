package jobexec

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testCA is a CA of a test's own, as Genesis makes one for each vault.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) testCA {
	t.Helper()

	return makeTestCA()
}

// makeTestCA makes a CA, and panics when it can't, since a package variable
// has no test to fail.
func makeTestCA() testCA {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "vault ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}

	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// sealServer is a vault node that answers sys/seal-status over TLS with a
// certificate that ca signs, which names the vault's domain and loopback
// as the kit's does, and not the address the node is reached at.
func sealServer(t *testing.T, ca testCA) *httptest.Server {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "openbao.bosh"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"openbao.bosh"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	must(t, err)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sys/seal-status" || r.Header.Get("X-Vault-Token") != "" {
			http.Error(w, "unexpected request", http.StatusBadRequest)

			return
		}

		_, _ = w.Write([]byte(`{"initialized":true,"sealed":false,"t":3,"n":5}`))
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	return srv
}

func addrOf(srv *httptest.Server) string { return strings.TrimPrefix(srv.URL, "https://") }

func TestSealStatusTrustsANodeThatChainsToTheVaultCA(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)

	s, err := hostSealStatus(t.Context(), ca.pem, addrOf(sealServer(t, ca)))
	if err != nil || !s.Initialized || s.Sealed || s.Threshold != 3 || s.Shares != 5 {
		t.Fatalf("seal status = %+v, %v", s, err)
	}
}

func TestSealStatusRefusesANodeOfAnotherCA(t *testing.T) {
	t.Parallel()

	_, err := hostSealStatus(t.Context(), newTestCA(t).pem, addrOf(sealServer(t, newTestCA(t))))
	if err == nil || !strings.Contains(err.Error(), "does not chain to the vault's CA") {
		t.Fatalf("a node whose certificate the vault's CA did not sign was read: %v", err)
	}
}

func TestSealStatusRefusesACAThatIsNotPEM(t *testing.T) {
	t.Parallel()

	_, err := hostSealStatus(t.Context(), []byte("not a certificate"), addrOf(sealServer(t, newTestCA(t))))
	if err == nil || !strings.Contains(err.Error(), "not PEM") {
		t.Fatalf("err = %v", err)
	}
}
