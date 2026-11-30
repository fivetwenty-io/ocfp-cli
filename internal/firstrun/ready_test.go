package firstrun

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	root "github.com/fivetwenty-io/ocfp-cli/firstrun"
)

// testCA is a CA made for one test, with a leaf for 127.0.0.1.
type testCA struct {
	pem  string
	pool *x509.CertPool
	leaf tls.Certificate
}

func newTestCA(t *testing.T) testCA {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "first-run test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}

	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	return testCA{
		pem:  string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})),
		pool: pool,
		leaf: tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey},
	}
}

// fakeSetup is a loopback TLS server that plays the setup page's
// challenge route. answers gives the status of each ask in turn, and the
// last one repeats.
type fakeSetup struct {
	origin  string
	mu      sync.Mutex
	answers []int
	asks    []string
}

func startFakeSetup(t *testing.T, ca testCA, answers ...int) *fakeSetup {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	f := &fakeSetup{origin: "https://" + listener.Addr().String(), answers: answers}

	server := &http.Server{
		Handler:           http.HandlerFunc(f.serve),
		ReadHeaderTimeout: time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	tlsListener := tls.NewListener(listener, &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{ca.leaf},
	})

	go func() { _ = server.Serve(tlsListener) }()

	t.Cleanup(func() { _ = server.Close() })

	return f
}

func (f *fakeSetup) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.asks = append(f.asks, r.Method+" "+r.URL.RequestURI())
	status := f.answers[0]

	if len(f.answers) > 1 {
		f.answers = f.answers[1:]
	}
	f.mu.Unlock()

	switch status {
	case http.StatusOK:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"label":"x","nonce":"bm9uY2U=","issued":"2026-11-30T00:00:00Z","challenge":"Y2hhbGxlbmdl","mac":"bWFj"}`))
	case http.StatusFound:
		http.Redirect(w, r, "https://127.0.0.1:1/elsewhere", http.StatusFound)
	default:
		w.WriteHeader(status)
	}
}

func (f *fakeSetup) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.asks...)
}

func TestCheckLink(t *testing.T) {
	t.Parallel()

	good, err := CheckLink("https://Setup.Example:443/", "https://setup.example/#/setup?code=")
	if err != nil {
		t.Fatalf("a same-origin link was refused: %v", err)
	}

	if good.Origin != "https://setup.example" || good.Link != "https://setup.example/#/setup?code=" {
		t.Fatalf("target = %+v", good)
	}

	if got, err := CheckLink("https://[::1]:8443", "https://[::1]:8443/#/setup?code="); err != nil || got.Origin != "https://[::1]:8443" {
		t.Fatalf("an IPv6 origin = %+v, %v", got, err)
	}

	for _, tc := range []struct {
		name, url, link, code string
	}{
		{"http address", "http://setup.example", "https://setup.example/#c=", CodeLinkInvalid},
		{"no address", "", "https://setup.example/#c=", CodeLinkInvalid},
		{"address with a user", "https://u:p@setup.example", "https://setup.example/#c=", CodeLinkInvalid},
		{"http link", "https://setup.example", "http://setup.example/#c=", CodeLinkInvalid},
		{"no fragment", "https://setup.example", "https://setup.example/setup?code=", CodeLinkInvalid},
		{"link with a user", "https://setup.example", "https://u@setup.example/#c=", CodeLinkInvalid},
		{"space in link", "https://setup.example", "https://setup.example/ #c=", CodeLinkInvalid},
		{"newline in link", "https://setup.example", "https://setup.example/\n#c=", CodeLinkInvalid},
		{"empty port", "https://setup.example:", "https://setup.example/#c=", CodeLinkInvalid},
		{"zero port", "https://setup.example:0", "https://setup.example:0/#c=", CodeLinkInvalid},
		{"padded port", "https://setup.example:0443", "https://setup.example:0443/#c=", CodeLinkInvalid},
		{"opaque link", "https://setup.example", "https:setup.example#c=", CodeLinkInvalid},
		{"other host", "https://setup.example", "https://evil.example/#c=", CodeLinkCrossOrigin},
		{"other port", "https://setup.example", "https://setup.example:8443/#c=", CodeLinkCrossOrigin},
		{"subdomain", "https://setup.example", "https://a.setup.example/#c=", CodeLinkCrossOrigin},
	} {
		_, err := CheckLink(tc.url, tc.link)
		if root.CodeOf(err) != tc.code {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.code)
		}

		if err != nil && (strings.Contains(err.Error(), "evil") || strings.Contains(err.Error(), "#c=")) {
			t.Errorf("%s: the refusal repeats the link: %v", tc.name, err)
		}
	}
}

func TestRoots(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)

	if _, err := Roots(""); err != nil {
		t.Fatalf("system roots alone: %v", err)
	}

	pool, err := Roots(ca.pem)
	if err != nil || pool == nil {
		t.Fatalf("roots with the CA: %v", err)
	}

	if _, err := Roots("not a certificate"); root.CodeOf(err) != CodeCAInvalid {
		t.Fatalf("CA text with no certificate: %v", err)
	}
}

func TestWaitReturnsOnceAChallengeIsIssued(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusOK)

	var reasons []string

	err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
		Roots:    ca.pool,
		Timeout:  3 * time.Second,
		Interval: time.Millisecond,
		Waiting:  func(reason string) { reasons = append(reasons, reason) },
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(reasons) != 2 || !strings.Contains(reasons[1], "public half") {
		t.Fatalf("waiting reasons = %q", reasons)
	}

	for _, ask := range setup.seen() {
		if ask != "GET "+ChallengePath {
			t.Fatalf("asked %q, want only GET %s", ask, ChallengePath)
		}
	}
}

func TestWaitRefusesAnUntrustedCertificate(t *testing.T) {
	t.Parallel()

	setup := startFakeSetup(t, newTestCA(t), http.StatusOK)

	err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
		Roots:    newTestCA(t).pool,
		Timeout:  3 * time.Second,
		Interval: time.Millisecond,
	})
	if root.CodeOf(err) != CodeLinkUntrusted {
		t.Fatalf("Wait = %v, want %s", err, CodeLinkUntrusted)
	}

	if len(setup.seen()) != 0 {
		t.Fatalf("a request reached an untrusted server: %v", setup.seen())
	}
}

func TestWaitEndsOnAnAnswerThatWontChange(t *testing.T) {
	t.Parallel()

	for status, code := range map[int]string{
		http.StatusConflict:           CodeAlreadySetUp,
		http.StatusMisdirectedRequest: CodeWrongAddress,
	} {
		ca := newTestCA(t)
		setup := startFakeSetup(t, ca, status)

		err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
			Roots: ca.pool, Timeout: 3 * time.Second, Interval: time.Millisecond,
		})
		if root.CodeOf(err) != code {
			t.Errorf("status %d: %v, want %s", status, err, code)
		}

		if len(setup.seen()) != 1 {
			t.Errorf("status %d: asked %d times, want once", status, len(setup.seen()))
		}
	}
}

func TestWaitTimesOut(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusServiceUnavailable)

	start := time.Now()

	// The timeout leaves room for a slow handshake on a loaded machine,
	// so the refusal can carry the page's last answer.
	err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
		Roots: ca.pool, Timeout: time.Second, Interval: 10 * time.Millisecond,
	})
	if root.CodeOf(err) != CodeWaitTimedOut {
		t.Fatalf("Wait = %v, want %s", err, CodeWaitTimedOut)
	}

	if !strings.Contains(err.Error(), "public half") {
		t.Fatalf("the refusal doesn't give the last answer: %v", err)
	}

	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("the wait took %s", elapsed)
	}
}

func TestWaitFollowsNoRedirect(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusFound)

	var reasons atomic.Int32

	// The timeout leaves room for a slow handshake on a loaded machine,
	// so at least one ask is answered with the redirect before it ends.
	err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
		Roots: ca.pool, Timeout: time.Second, Interval: 10 * time.Millisecond,
		Waiting: func(string) { reasons.Add(1) },
	})
	if root.CodeOf(err) != CodeWaitTimedOut {
		t.Fatalf("Wait = %v, want %s", err, CodeWaitTimedOut)
	}

	if len(setup.seen()) == 0 {
		t.Fatal("the wait never asked the setup page")
	}

	if reasons.Load() == 0 {
		t.Fatal("a redirect counted as ready")
	}
}

func TestWaitStopsWhenTheCallerCancels(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusServiceUnavailable)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := Wait(ctx, Target{Origin: setup.origin}, Options{Roots: ca.pool, Timeout: time.Minute, Interval: time.Minute})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait = %v, want the cancellation", err)
	}
}

func TestWaitDialsOnlyTheOrigin(t *testing.T) {
	t.Parallel()

	client, err := newClient("https://127.0.0.1:1", nil)
	if err != nil {
		t.Fatal(err)
	}

	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatal("the client's transport is not an http.Transport")
	}

	_, err = transport.DialContext(context.Background(), "tcp", "127.0.0.1:2")
	if !errors.Is(err, errElsewhere) {
		t.Fatalf("dialing another address = %v", err)
	}

	if transport.Proxy != nil {
		t.Fatal("the client uses a proxy")
	}
}
