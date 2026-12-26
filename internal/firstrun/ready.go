// Package firstrun decides when the managing system's first sign-in can
// take the bloc's first-run code, and whether the recorded link may carry
// it there, and then hands the code to the operator's browser.
//
// The code only ever travels in the fragment of a link that ocfp opens in
// the operator's own browser, and a fragment never leaves the browser in
// a request. This package checks the link and waits for the setup page
// to answer without the code. Only the hand-off itself takes the code,
// and it passes it to nothing but the local open command, as part of the
// link. Nothing here sends the code over the network, prints it, or
// repeats it in an error.
package firstrun

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	root "github.com/fivetwenty-io/ocfp-cli/firstrun"
)

// ChallengePath is the route at which the managing system issues a claim
// challenge. It answers one only while setup waits for a claim and the
// deployment holds the bloc's first-run public half.
const ChallengePath = "/setup/claim/challenge"

// Refusal codes of the link check and the wait.
const (
	// CodeLinkInvalid refuses a recorded address or link that isn't an
	// https address with a host, or a link with no fragment to carry
	// the code.
	CodeLinkInvalid = "FIRST_RUN_LINK_INVALID"
	// CodeLinkCrossOrigin refuses a link on another origin than the
	// recorded address.
	CodeLinkCrossOrigin = "FIRST_RUN_LINK_CROSS_ORIGIN"
	// CodeLinkUntrusted refuses an address whose certificate doesn't
	// verify against the system roots or the bloc's CA.
	CodeLinkUntrusted = "FIRST_RUN_LINK_UNTRUSTED"
	// CodeCAInvalid refuses CA text that holds no certificate.
	CodeCAInvalid = "FIRST_RUN_CA_INVALID"
	// CodeAlreadySetUp reports that the managing system is already set
	// up, so the code would claim nothing.
	CodeAlreadySetUp = "FIRST_RUN_ALREADY_SET_UP"
	// CodeWrongAddress reports that the managing system's public address
	// isn't the recorded one.
	CodeWrongAddress = "FIRST_RUN_WRONG_ADDRESS"
	// CodeWaitTimedOut reports that the setup page didn't answer a claim
	// challenge in time.
	CodeWaitTimedOut = "FIRST_RUN_WAIT_TIMED_OUT"
	// CodeOpenFailed reports that the local open command didn't open the
	// link.
	CodeOpenFailed = "FIRST_RUN_OPEN_FAILED"
	// CodeNotBrowserTrusted reports a managing system that serves a
	// certificate a browser doesn't verify and has no other coming, so
	// its setup page won't take the code and the deployment's own setup
	// command is the way.
	CodeNotBrowserTrusted = "FIRST_RUN_TLS_NOT_BROWSER_TRUSTED"
)

// What /setup/status says about the listener's certificate.
const (
	// TLSPublic is a certificate a public CA issued.
	TLSPublic = "public"
	// TLSSiteCA is the certificate of an air-gapped site's own CA.
	TLSSiteCA = "site-ca"
	// tlsNone is a development core that serves plain HTTP.
	tlsNone = "none"
	// tlsPending is the code of a certificate the core still orders.
	tlsPending = "TLS_CERTIFICATE_PENDING"
	// tlsUntrusted is the reason of an order whose certificate a browser
	// rejects, which another order from the same directory repeats.
	tlsUntrusted = "TLS_CERTIFICATE_UNTRUSTED"
	// ReasonTermsNotAccepted is the reason while the ACME directory's
	// terms wait for an acceptance.
	ReasonTermsNotAccepted = termsWaitingReason
)

// The way that fits a certificate the setup page won't take the code over.
// ocfp doesn't know the managing system's command, so it names whose it is.
const (
	setupCommandWay = "start setup with the deployment's own setup command instead, which takes the same code " +
		"and checks the address against that CA, and which the deployment's deploy output names"
	untrustedWay = "; if the deployment serves a certificate from a private CA of its own, its setup page won't " +
		"take the code either, so use the deployment's own setup command, which checks the address against that CA"
)

// Defaults of the wait.
const (
	// DefaultTimeout bounds the whole wait.
	DefaultTimeout = 15 * time.Minute
	// DefaultInterval is the pause between two asks.
	DefaultInterval = 5 * time.Second
	// requestTimeout bounds one ask.
	requestTimeout = 15 * time.Second
	// maxAnswer bounds the answer read. A challenge is a few hundred
	// bytes.
	maxAnswer = 64 << 10
	// defaultHTTPSPort is the port an https origin leaves unsaid.
	defaultHTTPSPort = "443"
)

// Target is a checked hand-off: the recorded address's origin and the
// link that the code is appended to, which lies on that origin and
// carries the code in its fragment.
type Target struct {
	// Origin is the scheme and host of the recorded address, in lower
	// case, with the default port dropped.
	Origin string
	// Link is the recorded link, unchanged.
	Link string
}

func refuse(code, detail string) *root.Error { return &root.Error{Code: code, Detail: detail} }

// CheckLink checks the address and link a deployment recorded. The
// address must be an https address with a host and no user. The link
// must be an https address on the same origin, and it must hold a
// fragment marker, so the code appended to it stays in the fragment and
// never reaches a server. Neither value is repeated in a refusal.
func CheckLink(recordedURL, link string) (Target, error) {
	origin, ok := httpsOrigin(recordedURL)
	if !ok {
		return Target{}, refuse(CodeLinkInvalid,
			"the recorded address is not an https address with a host; redeploy to record it again")
	}

	linkOrigin, ok := httpsOrigin(link)
	if !ok || !strings.Contains(link, "#") {
		return Target{}, refuse(CodeLinkInvalid,
			"the recorded link is not an https address that carries the code in its fragment; redeploy to record it again")
	}

	if linkOrigin != origin {
		return Target{}, refuse(CodeLinkCrossOrigin,
			"the recorded link is not on the recorded address's origin, so the code was not handed to it")
	}

	return Target{Origin: origin, Link: link}, nil
}

// httpsOrigin returns raw's origin when raw is an https address with a
// host, no user information, and no space or control character.
func httpsOrigin(raw string) (string, bool) {
	for i := range len(raw) {
		if raw[i] <= ' ' || raw[i] == 0x7f {
			return "", false
		}
	}

	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Opaque != "" || parsed.User != nil {
		return "", false
	}

	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", false
	}

	port := parsed.Port()
	if strings.HasSuffix(parsed.Host, ":") {
		return "", false
	}

	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", false
		}
	}

	if port == defaultHTTPSPort {
		port = ""
	}

	hostPort := host
	if strings.Contains(host, ":") {
		hostPort = "[" + host + "]"
	}

	if port != "" {
		hostPort += ":" + port
	}

	return "https://" + hostPort, true
}

// Roots returns the system roots with the certificates in caPEM added.
// Empty caPEM gives the system roots alone. CA text that holds no
// certificate is refused, because a wrong CA must not pass for none.
func Roots(caPEM string) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}

	if strings.TrimSpace(caPEM) == "" {
		return pool, nil
	}

	if !pool.AppendCertsFromPEM([]byte(caPEM)) {
		return nil, refuse(CodeCAInvalid, "the bloc's CA holds no certificate")
	}

	return pool, nil
}

// Options shape the wait. The zero value waits DefaultTimeout, asks
// every DefaultInterval, and trusts the system roots.
type Options struct {
	// Roots verifies the managing system's certificate before the code
	// goes anywhere. Nil means the system roots.
	Roots *x509.CertPool
	// StatusRoots verifies the managing system while the wait reads its
	// setup status, which carries nothing secret. They may add the
	// deployment CA, which signs the certificate the managing system
	// serves until its public one arrives. Nil means Roots.
	StatusRoots *x509.CertPool
	// Terms, when set, is called once for each terms link the setup
	// status says waits for an acceptance. The wait goes on when it
	// returns nil, and ends with its error otherwise. Without it, the
	// wait only reports that the terms wait.
	Terms func(ctx context.Context, terms string) error
	// Timeout bounds the whole wait.
	Timeout time.Duration
	// Interval is the pause between two asks.
	Interval time.Duration
	// Waiting, when set, is called once each time an ask finds the page
	// not ready yet, with a reason that holds no secret.
	Waiting func(reason string)
}

// Wait reads target's setup status and asks it for a claim challenge
// until the managing system serves a certificate a browser verifies and
// issues a challenge, which means it is up, the workstation verifies it,
// and it holds the bloc's first-run public half. It returns nil then.
//
// While the status says the certificate is the deployment CA's and a
// public one is pending, the wait reports the status's codes and asks
// for no challenge, and it hands each terms link that waits to
// opts.Terms. It refuses at once when a certificate doesn't verify, when
// no certificate a browser verifies is coming, when the managing system
// is already set up, or when it names another public address, and it
// refuses with CodeWaitTimedOut when the wait runs out. It sends no code
// and no credential.
func Wait(ctx context.Context, target Target, opts Options) error {
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}

	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}

	statusRoots := opts.StatusRoots
	if statusRoots == nil {
		statusRoots = opts.Roots
	}

	client, err := newClient(target.Origin, opts.Roots)
	if err != nil {
		return err
	}

	statusClient, err := newClient(target.Origin, statusRoots)
	if err != nil {
		return err
	}

	step := waitStep{client: client, status: statusClient, origin: target.Origin, terms: opts.Terms, handed: map[string]bool{}}

	parent := ctx

	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	last := "the managing system could not be reached"

	for {
		if parent.Err() != nil {
			return fmt.Errorf("waiting for the setup page: %w", parent.Err())
		}

		reason, err := step.ask(ctx)
		if err == nil && reason == "" {
			return nil
		}

		if err != nil {
			return err
		}

		// An ask the wait's own end cut short says nothing about the
		// managing system, so the last real answer stands.
		if ctx.Err() == nil {
			last = reason

			if opts.Waiting != nil {
				opts.Waiting(reason)
			}
		}

		timer := time.NewTimer(opts.Interval)

		select {
		case <-ctx.Done():
			timer.Stop()

			if parent.Err() != nil {
				return fmt.Errorf("waiting for the setup page: %w", parent.Err())
			}

			return refuse(CodeWaitTimedOut, fmt.Sprintf(
				"the setup page did not answer a claim challenge within %s; the last answer was that %s",
				opts.Timeout, last))
		case <-timer.C:
		}
	}
}

// waitStep is one ask of the wait: a read of the setup status, and then,
// once the status allows, a request for a challenge.
type waitStep struct {
	// client verifies against the wait's Roots, and status against its
	// StatusRoots.
	client, status *http.Client
	origin         string
	terms          func(ctx context.Context, terms string) error
	// handed holds each terms link already handed to terms.
	handed map[string]bool
}

// ask returns an empty reason when the managing system serves a
// certificate a browser verifies and issued a challenge, a reason to keep
// waiting, or a refusal that ends the wait.
func (w waitStep) ask(ctx context.Context) (string, error) {
	st, reason, err := readStatus(ctx, w.status, w.origin)
	if err != nil || reason != "" {
		return reason, err
	}

	if st == nil || st.TLS == "" || st.TLS == TLSPublic || st.TLS == TLSSiteCA || st.TLS == tlsNone {
		return ask(ctx, w.client, w.origin)
	}

	codes := statusCodes(st)

	// The challenge would say this too, but it is never asked over a
	// certificate that only the status is read over.
	if st.Initialized {
		return "", alreadySetUp()
	}

	switch {
	case st.Code != tlsPending:
		return "", refuse(CodeNotBrowserTrusted, "the managing system serves a certificate a browser doesn't verify, and "+
			"it orders no other"+codes+", so its setup page won't take the code; "+setupCommandWay)
	case st.Reason == tlsUntrusted:
		return "", refuse(CodeNotBrowserTrusted, "the certificate the managing system's ACME directory issues isn't one a "+
			"browser verifies"+codes+", so its setup page won't take the code; check the bloc's acme.directory, or "+
			setupCommandWay)
	case st.Reason == ReasonTermsNotAccepted && w.terms != nil && checkTermsURL(st.Terms) == nil && !w.handed[st.Terms]:
		w.handed[st.Terms] = true

		err = w.terms(ctx, st.Terms)
		if err != nil {
			return "", err
		}

		return "the managing system took the ACME terms and orders its public certificate", nil
	}

	return "the managing system serves its deployment CA's certificate while its public one is pending" + codes, nil
}

// setupStatus is the certificate's part of the setup status.
type setupStatus struct {
	Initialized bool   `json:"initialized"`
	TLS         string `json:"tls"`
	Code        string `json:"tlsCode"`
	Reason      string `json:"tlsReason"`
	Terms       string `json:"tlsTerms"`
}

// readStatus reads the setup status. It returns the status when the page
// answered one, nil when it answered anything else, which leaves the
// challenge to decide, a reason to keep waiting when it couldn't be
// reached, or a refusal when its certificate doesn't verify.
func readStatus(ctx context.Context, client *http.Client, origin string) (*setupStatus, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, origin+termsPathStatus, nil)
	if err != nil {
		return nil, "", refuse(CodeLinkInvalid, "the recorded address does not form a request")
	}

	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		if untrusted(err) {
			return nil, "", refuse(CodeLinkUntrusted,
				"the managing system's certificate does not verify against the system roots or the CAs the bloc "+
					"names for it, so the code was not handed to it"+untrustedWay)
		}

		return nil, "the managing system could not be reached", nil
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil, "", nil //nolint:nilerr // an unread status leaves the challenge to decide
	}

	var st setupStatus

	if json.Unmarshal(body, &st) != nil {
		return nil, "", nil
	}

	return &st, "", nil
}

// statusCodes gives the status's code and reason as " (CODE, REASON)",
// leaving out any that isn't a code's shape, or "" when neither is.
func statusCodes(st *setupStatus) string {
	var parts []string

	for _, code := range []string{st.Code, st.Reason} {
		if termsCodeShape.MatchString(code) {
			parts = append(parts, code)
		}
	}

	if len(parts) == 0 {
		return ""
	}

	return " (" + strings.Join(parts, ", ") + ")"
}

// ask makes one request for a challenge. It returns an empty reason when
// a challenge was issued, a reason to keep waiting, or a refusal that
// ends the wait.
func ask(ctx context.Context, client *http.Client, origin string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, origin+ChallengePath, nil)
	if err != nil {
		return "", refuse(CodeLinkInvalid, "the recorded address does not form a request")
	}

	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		if untrusted(err) {
			return "", refuse(CodeLinkUntrusted,
				"the managing system's certificate does not verify against the system roots or the bloc's CA, "+
					"so the code was not handed to it"+untrustedWay)
		}

		return "the managing system could not be reached", nil
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return "the managing system's answer was cut off", nil
	}

	switch resp.StatusCode {
	case http.StatusOK:
		if challengeIssued(body) {
			return "", nil
		}

		return "the managing system's answer was not a claim challenge", nil
	case http.StatusConflict:
		return "", alreadySetUp()
	case http.StatusMisdirectedRequest:
		return "", refuse(CodeWrongAddress,
			"the managing system's public address is not the recorded one; redeploy to record it again")
	case http.StatusServiceUnavailable:
		return "the managing system does not hold the bloc's first-run public half yet", nil
	case http.StatusTooManyRequests:
		return "the managing system asked for fewer requests", nil
	default:
		return "the setup page answered " + strconv.Itoa(resp.StatusCode), nil
	}
}

// alreadySetUp refuses a managing system that finished its setup.
func alreadySetUp() *root.Error {
	return refuse(CodeAlreadySetUp,
		"the managing system is already set up, so the first-run code would claim nothing")
}

// challengeIssued reports whether body is a claim challenge: a JSON
// object with a challenge and a MAC.
func challengeIssued(body []byte) bool {
	var issued struct {
		Challenge string `json:"challenge"`
		MAC       string `json:"mac"`
	}

	err := json.Unmarshal(body, &issued)

	return err == nil && issued.Challenge != "" && issued.MAC != ""
}

// untrusted reports whether err is a certificate that didn't verify.
func untrusted(err error) bool {
	var unknown x509.UnknownAuthorityError

	var hostname x509.HostnameError

	var invalid x509.CertificateInvalidError

	var verify *tls.CertificateVerificationError

	return errors.As(err, &unknown) || errors.As(err, &hostname) ||
		errors.As(err, &invalid) || errors.As(err, &verify)
}

var errElsewhere = errors.New("the request was bound for another address than the recorded one")

// newClient builds a client that verifies the server against roots, uses
// no proxy, dials only the origin's host and port, keeps no connection,
// and follows no redirect, so an answer can't carry the wait elsewhere.
func newClient(origin string, roots *x509.CertPool) (*http.Client, error) {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Hostname() == "" {
		return nil, refuse(CodeLinkInvalid, "the recorded address does not form a request")
	}

	port := parsed.Port()
	if port == "" {
		port = defaultHTTPSPort
	}

	want := net.JoinHostPort(parsed.Hostname(), port)

	//nolint:exhaustruct // Using zero values for optional fields
	transport := &http.Transport{
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if addr != want {
				return nil, errElsewhere
			}

			var dialer net.Dialer

			return dialer.DialContext(ctx, "tcp", want)
		},
	}

	//nolint:exhaustruct // Using zero values for optional fields
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// HandOff hands a bloc's first-run code to the operator's browser once the
// managing system's setup page can take it.
type HandOff struct {
	// URL and Link are the address and link the deployment recorded.
	URL, Link string
	// Code is the bloc's first-run code, in any form Normalize accepts.
	Code string
	// CA is the bloc CA's PEM text, or empty for the system roots alone.
	CA string
	// StatusCA is the deployment CA's PEM text, which verifies the
	// managing system only while the wait reads its setup status, or
	// empty when the status verifies as the challenge does.
	StatusCA string
	// Options shape the wait. Roots and StatusRoots are filled from CA
	// and StatusCA.
	Options Options
	// Wait waits for the setup page. Nil means the package's Wait.
	Wait func(ctx context.Context, target Target, opts Options) error
	// Browse opens a link. Nil means the package's Browse.
	Browse func(ctx context.Context, link string) error
}

// Run checks the recorded link, waits for the setup page to answer a claim
// challenge over verified TLS, and then opens the link with the code
// appended in the fragment. It returns the origin it opened, which holds
// no code. Every refusal is coded, and none repeats the link or the code.
func (h HandOff) Run(ctx context.Context) (string, error) {
	target, err := CheckLink(h.URL, h.Link)
	if err != nil {
		return "", err
	}

	roots, err := Roots(h.CA)
	if err != nil {
		return "", err
	}

	normalized, err := root.Normalize(h.Code)
	if err != nil {
		return "", fmt.Errorf("reading the first-run code: %w", err)
	}

	wait, browse := h.Wait, h.Browse
	if wait == nil {
		wait = Wait
	}

	if browse == nil {
		browse = Browse
	}

	opts := h.Options
	opts.Roots = roots
	opts.StatusRoots = nil

	if strings.TrimSpace(h.StatusCA) != "" {
		opts.StatusRoots, err = Roots(h.CA)
		if err != nil {
			return "", err
		}

		if !opts.StatusRoots.AppendCertsFromPEM([]byte(h.StatusCA)) {
			return "", refuse(CodeCAInvalid, "the deployment CA holds no certificate")
		}
	}

	err = wait(ctx, target, opts)
	if err != nil {
		return "", err
	}

	err = browse(ctx, target.Link+normalized)
	if err != nil {
		detail := "the local open command failed"
		if msg := err.Error(); !strings.Contains(msg, normalized) && !strings.Contains(msg, h.Code) &&
			!strings.Contains(msg, target.Link) {
			detail += ": " + msg
		}

		return "", refuse(CodeOpenFailed, detail)
	}

	return target.Origin, nil
}

// Browse runs the local open command with link as one argument. No shell
// is involved. The error never repeats the link, which holds the code.
func Browse(ctx context.Context, link string) error {
	name, args, err := browserCommand(runtime.GOOS, link)
	if err != nil {
		return err
	}

	// #nosec G204 -- the command is fixed per platform and the link is one argument.
	err = exec.CommandContext(ctx, name, args...).Run()
	if err != nil {
		return fmt.Errorf("running %s: %w", name, err)
	}

	return nil
}

// browserCommand names the local open command for goos and its
// arguments, with target as the last argument on its own.
func browserCommand(goos, target string) (string, []string, error) {
	switch goos {
	case "darwin":
		return "open", []string{target}, nil
	case "linux", "freebsd", "openbsd", "netbsd", "dragonfly", "illumos", "solaris":
		return "xdg-open", []string{target}, nil
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", target}, nil
	default:
		return "", nil, fmt.Errorf("%w: %s", errNoLocalOpenCommand, goos)
	}
}

var errNoLocalOpenCommand = errors.New("no local open command is known for this operating system")
