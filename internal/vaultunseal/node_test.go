package vaultunseal_test

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

const testShare = "c2hhcmUtb25lLW9mLXRoZS10ZXN0LXZhdWx0LWtleQ=="

// tlsNode serves handler as a vault node, and returns its address and the CA
// that signed its certificate.
func tlsNode(t *testing.T, handler http.HandlerFunc) (*httptest.Server, string, []byte) {
	t.Helper()

	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	return srv, strings.TrimPrefix(srv.URL, "https://"), ca
}

func sealAnswer(w http.ResponseWriter, sealed bool, progress int) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "shamir", "initialized": true, "sealed": sealed, "n": 5, "t": 3, "progress": progress,
	})
}

func caClient(t *testing.T, ca []byte) *vaultunseal.Client {
	t.Helper()

	trust, err := vaultunseal.TrustCA(ca)
	require.NoError(t, err)

	return vaultunseal.NewClient(trust)
}

func TestClient_SendsTheShareOnlyInTheBody(t *testing.T) {
	t.Parallel()

	_, addr, ca := tlsNode(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/sys/unseal", r.RequestURI)
		assert.JSONEq(t, `{"key":"`+testShare+`"}`, string(body))
		assert.Empty(t, r.Header.Get("X-Vault-Token"))
		sealAnswer(w, true, 1)
	})

	got, err := caClient(t, ca).Unseal(context.Background(), addr, []byte(testShare))
	require.NoError(t, err)
	assert.Equal(t, vaultunseal.Seal{Initialized: true, Sealed: true, Type: "shamir", Shares: 5, Threshold: 3, Progress: 1}, got)
}

// A node that isn't the vault's gets no request at all, so no share.
func TestClient_AnUntrustedNodeGetsNothing(t *testing.T) {
	t.Parallel()

	_, addr, _ := tlsNode(t, func(http.ResponseWriter, *http.Request) { t.Error("an untrusted node got a request") })

	ca, err := artifacts.GenerateInternalCA("another")
	require.NoError(t, err)

	anotherCA, err := vaultunseal.TrustCA([]byte(ca.CertPEM))
	require.NoError(t, err)

	trusts := map[string]vaultunseal.Trust{
		"another CA":          anotherCA,
		"another certificate": vaultunseal.TrustCertificate(sha256.Sum256([]byte("another"))),
	}

	for name, trust := range trusts {
		_, err := vaultunseal.NewClient(trust).Unseal(context.Background(), addr, []byte(testShare))
		require.ErrorIs(t, err, vaultunseal.ErrUntrusted, name)
	}
}

func TestClient_TrustsTheCertificateAPersonAccepted(t *testing.T) {
	t.Parallel()

	srv, addr, _ := tlsNode(t, func(w http.ResponseWriter, _ *http.Request) { sealAnswer(w, false, 0) })

	certs, err := vaultunseal.Certificates(context.Background(), addr)
	require.NoError(t, err)
	require.Equal(t, srv.Certificate().Raw, certs[0].Raw)

	got, err := vaultunseal.NewClient(vaultunseal.TrustCertificate(sha256.Sum256(certs[0].Raw))).Seal(context.Background(), addr)
	require.NoError(t, err)
	assert.False(t, got.Sealed)
}

// A redirect that keeps the method would carry the share to another host.
func TestClient_FollowsNoRedirect(t *testing.T) {
	t.Parallel()

	_, elsewhere, _ := tlsNode(t, func(http.ResponseWriter, *http.Request) { t.Error("the share followed a redirect") })
	_, addr, ca := tlsNode(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+elsewhere+"/v1/sys/unseal", http.StatusTemporaryRedirect)
	})

	_, err := caClient(t, ca).Unseal(context.Background(), addr, []byte(testShare))
	require.ErrorIs(t, err, vaultunseal.ErrNotAVault)
}

//nolint:paralleltest // it sets the proxy variables
func TestClient_UsesNoProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the proxy got a request") }))
	t.Cleanup(proxy.Close)

	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY"} {
		t.Setenv(name, proxy.URL)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	// Go sends nothing on the loopback address through a proxy, so the
	// address is one that isn't, and the only question is who is asked.
	_, err := vaultunseal.NewClient(func([]*x509.Certificate) error { return nil }).Seal(ctx, "192.0.2.1:443")
	require.ErrorIs(t, err, vaultunseal.ErrUnreachable)
}

// What a node answers to a share could hold the share, so no error quotes it.
func TestClient_NoErrorQuotesTheAnswer(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]error{
		http.StatusBadRequest:          vaultunseal.ErrRefused,
		http.StatusInternalServerError: vaultunseal.ErrRefused,
		http.StatusForbidden:           vaultunseal.ErrNotAVault,
		http.StatusOK:                  vaultunseal.ErrNotAVault,
	} {
		_, addr, ca := tlsNode(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.Copy(w, r.Body)
		})

		_, err := caClient(t, ca).Unseal(context.Background(), addr, []byte(testShare))
		require.ErrorIs(t, err, want)
		assert.NotContains(t, err.Error(), testShare)
	}
}

func TestClient_ANodeThatDoesNotAnswer(t *testing.T) {
	t.Parallel()

	srv, addr, ca := tlsNode(t, nil)
	srv.Close()

	_, err := caClient(t, ca).Seal(context.Background(), addr)
	require.ErrorIs(t, err, vaultunseal.ErrUnreachable)

	_, err = vaultunseal.Certificates(context.Background(), addr)
	require.ErrorIs(t, err, vaultunseal.ErrUnreachable)
}

func TestLooksLikeShare(t *testing.T) {
	t.Parallel()

	for share, want := range map[string]bool{
		testShare:                     true,
		strings.Repeat("0aF9", 16):    true,
		"":                            false,
		"short":                       false,
		strings.Repeat("a", 513):      false,
		testShare + `"`:               false,
		"-----BEGIN PGP MESSAGE-----": false,
		testShare + "\n" + testShare:  false,
		strings.Replace(testShare, "c2", `\u0`, 1): false,
	} {
		assert.Equal(t, want, vaultunseal.LooksLikeShare([]byte(share)), "%q", share)
	}

	_, err := vaultunseal.TrustCA([]byte("not PEM"))
	require.Error(t, err)
	assert.False(t, errors.Is(err, vaultunseal.ErrUntrusted))
}
