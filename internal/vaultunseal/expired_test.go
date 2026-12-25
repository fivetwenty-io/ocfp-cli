package vaultunseal_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

// signed is a certificate that parent signed, or that signed itself.
type signed struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func sign(t *testing.T, name string, from, to time.Time, parent *signed) *signed {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)

	//nolint:exhaustruct // a certificate has many fields
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: name}, NotBefore: from, NotAfter: to, //nolint:exhaustruct // a name is enough
		KeyUsage: x509.KeyUsageDigitalSignature,
	}

	by, byKey := tmpl, key
	if parent == nil {
		tmpl.IsCA, tmpl.BasicConstraintsValid, tmpl.KeyUsage = true, true, x509.KeyUsageCertSign
	} else {
		by, byKey = parent.cert, parent.key
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, by, &key.PublicKey, byKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return &signed{cert: cert, key: key}
}

func (s *signed) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.cert.Raw})
}

func TestTrustCA_TellsAnExpiredCertificateFromAStrangers(t *testing.T) {
	t.Parallel()

	const day = 24 * time.Hour

	now := time.Now().UTC().Truncate(time.Second)
	from, to := now.Add(-30*day), now.Add(30*day)
	past, before := now.Add(-day), now.Add(-2*day)

	ca := sign(t, "the vault's CA", from, to, nil)
	oldCA := sign(t, "the vault's CA", from, before, nil)
	newCA := sign(t, "the vault's CA", now.Add(-time.Hour), to, nil)
	other := sign(t, "the vault's CA", from, to, nil)
	node := func(from, to time.Time, by *signed) *x509.Certificate { return sign(t, "a node", from, to, by).cert }

	for name, c := range map[string]struct {
		leaf     *x509.Certificate
		ca       *signed
		node, by time.Time
		err      error
	}{
		"both valid":                       {leaf: node(from, to, ca), ca: ca},
		"expired leaf":                     {leaf: node(from, past, ca), ca: ca, node: past},
		"expired CA":                       {leaf: node(from, to, oldCA), ca: oldCA, by: before},
		"both expired":                     {leaf: node(from, past, oldCA), ca: oldCA, node: past, by: before},
		"expired before its CA was made":   {leaf: node(from, past, newCA), ca: newCA, node: past},
		"signed by another CA":             {leaf: node(from, to, other), ca: ca, err: vaultunseal.ErrUntrusted},
		"expired and signed by another CA": {leaf: node(from, past, other), ca: ca, err: vaultunseal.ErrUntrusted},
		"another CA, and ours expired":     {leaf: node(from, to, other), ca: oldCA, err: vaultunseal.ErrUntrusted},
		"not valid yet":                    {leaf: node(now.Add(day), to, ca), ca: ca, err: vaultunseal.ErrTooEarly},
	} {
		trust, err := vaultunseal.TrustCA(c.ca.pem())
		require.NoError(t, err, name)

		err = trust([]*x509.Certificate{c.leaf})
		if c.node.IsZero() && c.by.IsZero() {
			require.ErrorIs(t, err, c.err, name)

			continue
		}

		var expired *vaultunseal.ExpiredError

		require.ErrorAs(t, err, &expired, name)
		require.NotErrorIs(t, err, vaultunseal.ErrUntrusted, name)
		assert.True(t, c.node.Equal(expired.Node), "%s: the node's certificate: %v", name, expired.Node)
		assert.True(t, c.by.Equal(expired.CA), "%s: the CA certificate: %v", name, expired.CA)

		for _, at := range []time.Time{c.node, c.by} {
			if !at.IsZero() {
				assert.Contains(t, err.Error(), at.Format("2006-01-02 15:04 UTC"), name)
			}
		}
	}
}

// A node with an expired certificate gets no request until a person accepts
// that certificate, and the run says that it expired.
func TestClient_AnExpiredNodeGetsNothing(t *testing.T) {
	t.Parallel()

	now := time.Now()
	ca := sign(t, "the vault's CA", now.Add(-time.Hour), now.Add(time.Hour), nil)
	node := sign(t, "a node", now.Add(-time.Hour), now.Add(-time.Minute), ca)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a node with an expired certificate got a request")
	}))
	//nolint:exhaustruct // the rest is optional
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{node.cert.Raw}, PrivateKey: node.key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	_, err := caClient(t, ca.pem()).Unseal(context.Background(), strings.TrimPrefix(srv.URL, "https://"), []byte(testShare))

	var expired *vaultunseal.ExpiredError

	require.ErrorAs(t, err, &expired)
}

func TestKeepCA_KeepsNoExpiredCA(t *testing.T) {
	t.Parallel()

	now := time.Now()
	old := sign(t, "the vault's CA", now.Add(-time.Hour), now.Add(-time.Minute), nil)
	ca := sign(t, "the vault's CA", now.Add(-time.Hour), now.Add(time.Hour), nil)
	home := t.TempDir()

	for _, keep := range []func(string, string, []byte) error{vaultunseal.KeepCA, vaultunseal.ReplaceCA} {
		require.ErrorContains(t, keep(home, "lab-mgmt", old.pem()), "expired")

		_, err := vaultunseal.KeptCA(home, "lab-mgmt")
		require.ErrorIs(t, err, os.ErrNotExist)
	}

	require.NoError(t, vaultunseal.KeepCA(home, "lab-mgmt", append(old.pem(), ca.pem()...)))

	kept, err := vaultunseal.KeptCA(home, "lab-mgmt")
	require.NoError(t, err)
	assert.Equal(t, string(ca.pem()), string(kept))
}
