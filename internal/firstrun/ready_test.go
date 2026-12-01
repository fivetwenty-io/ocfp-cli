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
// challenge and status routes. answers gives the HTTP status of each
// challenge ask in turn, and the last one repeats. statuses gives the
// setup status of each status read in the same way, and with none the
// status route answers 404, as an older core's does.
type fakeSetup struct {
	origin   string
	mu       sync.Mutex
	answers  []int
	asks     []string
	statuses []string
	reads    int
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

	if r.URL.Path == "/setup/status" {
		f.reads++

		if len(f.statuses) == 0 {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)

			return
		}

		body := f.statuses[0]
		if len(f.statuses) > 1 {
			f.statuses = f.statuses[1:]
		}
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))

		return
	}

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

// playStatuses sets the setup statuses the fake answers in turn.
func (f *fakeSetup) playStatuses(statuses ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.statuses = statuses
}

func (f *fakeSetup) statusReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.reads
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

const handOffCode = "AAAQ-EAYE-AUDA-OCAJ-BIFQ-YDIO"

// browser records the links a hand-off opened, and fails with fail when
// it is set.
type browser struct {
	mu     sync.Mutex
	opened []string
	fail   error
}

func (b *browser) open(_ context.Context, link string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.opened = append(b.opened, link)

	return b.fail
}

func TestHandOffOpensTheLinkOnceThePageAnswers(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusServiceUnavailable, http.StatusOK)
	link := setup.origin + "/#/setup?code="

	var b browser

	origin, err := HandOff{
		URL:     setup.origin,
		Link:    link,
		Code:    handOffCode,
		CA:      ca.pem,
		Options: Options{Timeout: 3 * time.Second, Interval: time.Millisecond},
		Browse:  b.open,
	}.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	normalized, err := root.Normalize(handOffCode)
	if err != nil {
		t.Fatal(err)
	}

	if origin != setup.origin {
		t.Fatalf("origin = %q, want %q", origin, setup.origin)
	}

	if len(b.opened) != 1 || b.opened[0] != link+normalized {
		t.Fatalf("opened %d links, want the link with the code appended once", len(b.opened))
	}

	for _, ask := range setup.seen() {
		if strings.Contains(ask, normalized) || strings.Contains(ask, handOffCode) {
			t.Fatal("the setup page was sent the code")
		}
	}
}

func TestHandOffRefusesWithoutOpening(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusOK)
	taken := startFakeSetup(t, ca, http.StatusConflict)
	normalized, _ := root.Normalize(handOffCode)

	cases := map[string]struct {
		h    HandOff
		code string
	}{
		"cross-origin link": {
			h:    HandOff{URL: setup.origin, Link: "https://elsewhere.example/#/setup?code=", Code: handOffCode, CA: ca.pem},
			code: CodeLinkCrossOrigin,
		},
		"link without a fragment": {
			h:    HandOff{URL: setup.origin, Link: setup.origin + "/setup?code=", Code: handOffCode, CA: ca.pem},
			code: CodeLinkInvalid,
		},
		"untrusted certificate": {
			h:    HandOff{URL: setup.origin, Link: setup.origin + "/#/setup?code=", Code: handOffCode},
			code: CodeLinkUntrusted,
		},
		"CA without a certificate": {
			h:    HandOff{URL: setup.origin, Link: setup.origin + "/#/setup?code=", Code: handOffCode, CA: "not a certificate"},
			code: CodeCAInvalid,
		},
		"already set up": {
			h:    HandOff{URL: taken.origin, Link: taken.origin + "/#/setup?code=", Code: handOffCode, CA: ca.pem},
			code: CodeAlreadySetUp,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var b browser

			tc.h.Browse = b.open
			tc.h.Options = Options{Timeout: 3 * time.Second, Interval: time.Millisecond}

			_, err := tc.h.Run(context.Background())
			if got := root.CodeOf(err); got != tc.code {
				t.Fatalf("refusal = %q (%v), want %q", got, err, tc.code)
			}

			if len(b.opened) != 0 {
				t.Fatal("a refused hand-off opened the browser")
			}

			if strings.Contains(err.Error(), normalized) || strings.Contains(err.Error(), handOffCode) {
				t.Fatal("the refusal repeats the code")
			}
		})
	}
}

func TestHandOffRefusesACodeItCantRead(t *testing.T) {
	t.Parallel()

	var b browser

	waited := false

	_, err := HandOff{
		URL:    "https://setup.example",
		Link:   "https://setup.example/#/setup?code=",
		Code:   "NOT-A-CODE-!!!!",
		Wait:   func(context.Context, Target, Options) error { waited = true; return nil },
		Browse: b.open,
	}.Run(context.Background())
	if err == nil || waited || len(b.opened) != 0 {
		t.Fatalf("an unreadable code: err %v, waited %v, opened %d", err, waited, len(b.opened))
	}

	if strings.Contains(err.Error(), "NOT-A-CODE") {
		t.Fatal("the refusal repeats the code")
	}
}

func TestHandOffReportsABrowserFailureWithoutTheLink(t *testing.T) {
	t.Parallel()

	link := "https://setup.example/#/setup?code="
	normalized, _ := root.Normalize(handOffCode)

	b := browser{fail: errors.New("exec: no browser for " + link + normalized)}

	_, err := HandOff{
		URL:    "https://setup.example",
		Link:   link,
		Code:   handOffCode,
		Wait:   func(context.Context, Target, Options) error { return nil },
		Browse: b.open,
	}.Run(context.Background())
	if root.CodeOf(err) != CodeOpenFailed {
		t.Fatalf("refusal = %v, want %s", err, CodeOpenFailed)
	}

	if strings.Contains(err.Error(), normalized) || strings.Contains(err.Error(), link) {
		t.Fatal("the refusal repeats the link or the code")
	}

	b = browser{fail: errors.New("running open: exit status 1")}

	_, err = HandOff{
		URL:    "https://setup.example",
		Link:   link,
		Code:   handOffCode,
		Wait:   func(context.Context, Target, Options) error { return nil },
		Browse: b.open,
	}.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("a safe browser error was dropped: %v", err)
	}
}

// TestBrowserCommandPassesTheTargetAsOneArgument checks the local open
// command for each platform: the target is its own argument, never part
// of a shell string.
func TestBrowserCommandPassesTheTargetAsOneArgument(t *testing.T) {
	t.Parallel()

	target := "https://setup.example/#/setup?code=AAAQEAYEAUDAOCAJBIFQYDIO"

	for _, goos := range []string{"darwin", "linux", "freebsd", "windows"} {
		name, args, err := browserCommand(goos, target)
		if err != nil {
			t.Fatalf("%s: %v", goos, err)
		}

		if name == "" || len(args) == 0 || args[len(args)-1] != target {
			t.Fatalf("%s: %s %v doesn't end with the target", goos, name, args)
		}

		for _, a := range args[:len(args)-1] {
			if strings.Contains(a, target) {
				t.Fatalf("%s: the target is folded into another argument", goos)
			}
		}
	}

	if _, _, err := browserCommand("plan9", target); err == nil {
		t.Fatal("an unsupported system was given a command")
	}
}

// Setup statuses the fake plays.
const (
	statusTermsWait = `{"tls":"deployment-ca","tlsCode":"TLS_CERTIFICATE_PENDING",` +
		`"tlsReason":"TLS_TERMS_NOT_ACCEPTED","tlsTerms":"https://acme.example/terms.pdf"}`
	statusPending = `{"tls":"deployment-ca","tlsCode":"TLS_CERTIFICATE_PENDING","tlsReason":"TLS_DNS_CREDENTIAL_REFUSED"}`
	statusPublic  = `{"tls":"public","tlsCode":"","tlsReason":"","tlsExpires":"2027-02-28T00:00:00Z"}`
)

func TestWaitHandsTheTermsOverAndWaitsForAPublicCertificate(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusOK)
	setup.playStatuses(statusTermsWait, statusTermsWait, statusPending, statusPublic)

	var (
		reasons []string
		handed  []string
	)

	err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
		Roots:       ca.pool,
		StatusRoots: ca.pool,
		Timeout:     3 * time.Second,
		Interval:    time.Millisecond,
		Waiting:     func(reason string) { reasons = append(reasons, reason) },
		Terms: func(_ context.Context, terms string) error {
			handed = append(handed, terms)

			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(handed) != 1 || handed[0] != "https://acme.example/terms.pdf" {
		t.Fatalf("terms handed over = %q, want the link once", handed)
	}

	joined := strings.Join(reasons, "\n")
	if !strings.Contains(joined, "(TLS_CERTIFICATE_PENDING, TLS_TERMS_NOT_ACCEPTED)") ||
		!strings.Contains(joined, "(TLS_CERTIFICATE_PENDING, TLS_DNS_CREDENTIAL_REFUSED)") {
		t.Fatalf("the waiting reasons don't carry the codes: %q", reasons)
	}

	if setup.statusReads() != 4 || len(setup.seen()) != 1 {
		t.Fatalf("read the status %d times and asked %v, want 4 reads and one ask once public",
			setup.statusReads(), setup.seen())
	}
}

func TestWaitEndsWithTheTermsRefusal(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusOK)
	setup.playStatuses(statusTermsWait)

	declined := refuse("TERMS_DECLINED", "declined")

	err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
		Roots: ca.pool, Timeout: 3 * time.Second, Interval: time.Millisecond,
		Terms: func(context.Context, string) error { return declined },
	})
	if !errors.Is(err, declined) {
		t.Fatalf("Wait = %v, want the terms refusal", err)
	}

	if len(setup.seen()) != 0 {
		t.Fatalf("asked for a challenge under the deployment CA's certificate: %v", setup.seen())
	}
}

func TestWaitRefusesWhenNoBrowserTrustedCertificateIsComing(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]string{
		"nothing pending":   `{"tls":"deployment-ca","tlsCode":"","tlsReason":""}`,
		"an untrusted CA":   `{"tls":"deployment-ca","tlsCode":"TLS_CERTIFICATE_PENDING","tlsReason":"TLS_CERTIFICATE_UNTRUSTED"}`,
		"a renewal failing": `{"tls":"deployment-ca","tlsCode":"TLS_RENEWAL_FAILING","tlsReason":"x y"}`,
	} {
		ca := newTestCA(t)
		setup := startFakeSetup(t, ca, http.StatusOK)
		setup.playStatuses(status)

		err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
			Roots: ca.pool, Timeout: 3 * time.Second, Interval: time.Millisecond,
		})
		if root.CodeOf(err) != CodeNotBrowserTrusted {
			t.Errorf("%s: %v, want %s", name, err, CodeNotBrowserTrusted)
		}

		if err != nil && strings.Contains(err.Error(), "x y") {
			t.Errorf("%s: the refusal repeats text that isn't a code: %v", name, err)
		}

		if len(setup.seen()) != 0 {
			t.Errorf("%s: asked for a challenge: %v", name, setup.seen())
		}
	}
}

func TestWaitAsksForTheChallengeOnlyOverTheStrictRoots(t *testing.T) {
	t.Parallel()

	deployment := newTestCA(t)
	setup := startFakeSetup(t, deployment, http.StatusOK)
	setup.playStatuses(statusPublic)

	// The status verifies through the deployment CA and claims a public
	// certificate, but the challenge must verify through Roots alone.
	err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
		Roots: newTestCA(t).pool, StatusRoots: deployment.pool, Timeout: 3 * time.Second, Interval: time.Millisecond,
	})
	if root.CodeOf(err) != CodeLinkUntrusted {
		t.Fatalf("Wait = %v, want %s", err, CodeLinkUntrusted)
	}

	if len(setup.seen()) != 0 {
		t.Fatalf("a challenge request reached a server the strict roots don't verify: %v", setup.seen())
	}
}

func TestWaitTimesOutWithTheLastCodes(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusOK)
	setup.playStatuses(statusPending)

	err := Wait(context.Background(), Target{Origin: setup.origin}, Options{
		Roots: ca.pool, Timeout: time.Second, Interval: 10 * time.Millisecond,
	})
	if root.CodeOf(err) != CodeWaitTimedOut || !strings.Contains(err.Error(), "TLS_DNS_CREDENTIAL_REFUSED") {
		t.Fatalf("Wait = %v, want %s with the last codes", err, CodeWaitTimedOut)
	}
}

func TestHandOffReadsTheStatusThroughTheDeploymentCAAndOpensNothing(t *testing.T) {
	t.Parallel()

	deployment := newTestCA(t)
	setup := startFakeSetup(t, deployment, http.StatusOK)
	setup.playStatuses(statusPending)

	var b browser

	_, err := HandOff{
		URL:      setup.origin,
		Link:     setup.origin + "/#/setup?code=",
		Code:     handOffCode,
		CA:       newTestCA(t).pem,
		StatusCA: deployment.pem,
		Options:  Options{Timeout: 300 * time.Millisecond, Interval: 10 * time.Millisecond},
		Browse:   b.open,
	}.Run(context.Background())
	if root.CodeOf(err) != CodeWaitTimedOut {
		t.Fatalf("Run = %v, want %s", err, CodeWaitTimedOut)
	}

	if setup.statusReads() == 0 || len(setup.seen()) != 0 || len(b.opened) != 0 {
		t.Fatalf("status reads %d, asks %v, opened %d; want reads, no ask, and nothing opened",
			setup.statusReads(), setup.seen(), len(b.opened))
	}
}

func TestHandOffRefusesADeploymentCAWithNoCertificate(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)

	_, err := HandOff{
		URL: "https://127.0.0.1:1", Link: "https://127.0.0.1:1/#/setup?code=", Code: handOffCode,
		CA: ca.pem, StatusCA: "not a certificate",
	}.Run(context.Background())
	if root.CodeOf(err) != CodeCAInvalid || !strings.Contains(err.Error(), "deployment CA") {
		t.Fatalf("Run = %v, want %s naming the deployment CA", err, CodeCAInvalid)
	}
}
