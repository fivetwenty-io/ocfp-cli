package workerunit

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// The codes the hosting route answers with while it has no address to
// give, or will never give one.
const (
	CodeHostingNotReady = "SETUP_HOSTING_NOT_READY"
	CodeHostingClosed   = "SETUP_HOSTING_CLOSED"
)

// The bounds of the hosting route's exchange.
const (
	maxHostingBody  = 64 << 10
	maxHostingToken = 4 << 10
	hostingTimeout  = 30 * time.Second
)

// Hosting asks the hosting route for the enrollment address. It returns
// the status and the body, read within maxHostingBody, or an error when
// no answer came.
type Hosting interface {
	Get(ctx context.Context, route, token string, ca []byte) (int, []byte, error)
}

// HTTPHosting is the Hosting of a bastion. It trusts the system's roots
// and the deployment's CA, and it never follows a redirect, so the token
// goes only to the route the kit named.
type HTTPHosting struct {
	// Transport replaces the TLS transport in a test.
	Transport http.RoundTripper
}

// Get sends GET route with the token as a bearer credential.
func (h HTTPHosting) Get(ctx context.Context, route, token string, ca []byte) (int, []byte, error) {
	transport := h.Transport
	if transport == nil {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}

		for _, c := range parseCerts(ca) {
			pool.AddCert(c)
		}

		transport = &http.Transport{
			TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: hostingTimeout,
			Proxy:               http.ProxyFromEnvironment,
		}
	}

	client := &http.Client{
		Transport:     transport,
		Timeout:       hostingTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, route, nil)
	if err != nil {
		return 0, nil, errors.New("the hosting route's URL does not form a request")
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, errors.New("the hosting route did not answer")
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHostingBody+1))
	if err != nil {
		return resp.StatusCode, nil, errors.New("the hosting route's answer did not read")
	}

	if len(body) > maxHostingBody {
		return resp.StatusCode, nil, fmt.Errorf("the hosting route's answer is longer than %d bytes", maxHostingBody)
	}

	return resp.StatusCode, body, nil
}

// hostingVerdict is what one answer of the hosting route means.
type hostingVerdict struct {
	address string
	closed  bool
	// code is the route's code or the enrollment code of the refusal,
	// and reason what the service logs. Neither names the address.
	code   string
	reason string
}

// readHostingAnswer reads one answer. A 200 must carry an address that
// parses and whose CA pin, when it has one, names a certificate of the
// deployment's CA. A 410 closes the route for good. Every other answer,
// a refused 200 included, is retried.
func readHostingAnswer(status int, body, ca []byte) hostingVerdict {
	var ans struct {
		Address string `json:"address,omitempty"`
		Code    string `json:"code,omitempty"`
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	decoded := dec.Decode(&ans) == nil

	switch status {
	case http.StatusOK:
		if !decoded || ans.Address == "" {
			return hostingVerdict{code: enroll.CodeAddressInvalid, reason: "an answer with no address"}
		}

		addr, err := parseEnrollment(ans.Address)
		if err != nil {
			return hostingVerdict{code: enroll.CodeAddressInvalid, reason: "an address that does not decode"}
		}

		if !pinNamesCA(addr, ca) {
			return hostingVerdict{
				code:   enroll.CodeAddressInvalid,
				reason: "an address whose CA pin names no certificate of the deployment's CA",
			}
		}

		return hostingVerdict{address: strings.TrimSpace(ans.Address)}
	case http.StatusGone:
		return hostingVerdict{closed: true, code: CodeHostingClosed, reason: CodeHostingClosed}
	case http.StatusConflict:
		return hostingVerdict{code: CodeHostingNotReady, reason: CodeHostingNotReady}
	}

	return hostingVerdict{reason: fmt.Sprintf("HTTP status %d", status)}
}

// parseEnrollment holds an enrollment address to the CLI's checks and
// parses it.
func parseEnrollment(raw string) (enroll.Address, error) {
	raw = strings.TrimSpace(raw)

	switch {
	case !strings.HasPrefix(raw, "https://"):
		return enroll.Address{}, errors.New("the enrollment address does not begin with https://")
	case len(raw) > enroll.MaxAddress:
		return enroll.Address{}, fmt.Errorf("the enrollment address is longer than %d bytes", enroll.MaxAddress)
	}

	return enroll.ParseAddress(raw)
}

// pinNamesCA reports whether addr's CA pin names a certificate of ca. An
// address with no pin uses public roots, so any ca accepts it.
func pinNamesCA(addr enroll.Address, ca []byte) bool {
	if addr.CAPin == "" {
		return true
	}

	for _, c := range parseCerts(ca) {
		if enroll.CAPinOf(c) == addr.CAPin {
			return true
		}
	}

	return false
}

// parseCerts returns every certificate of a PEM bundle, skipping blocks
// that aren't one.
func parseCerts(b []byte) []*x509.Certificate {
	var out []*x509.Certificate

	for {
		var block *pem.Block

		block, b = pem.Decode(b)
		if block == nil {
			return out
		}

		if block.Type != "CERTIFICATE" {
			continue
		}

		if c, err := x509.ParseCertificate(block.Bytes); err == nil {
			out = append(out, c)
		}
	}
}

// validRoute holds the hosting route's URL to https with a host and no
// credentials of its own.
func validRoute(route string) error {
	u, err := url.Parse(route)

	switch {
	case err != nil, len(route) > enroll.MaxAddress, strings.ContainsAny(route, " \t\r\n"):
		return errors.New("the hosting route is not a URL")
	case u.Scheme != "https" || u.Host == "":
		return errors.New("the hosting route must be an https URL with a host")
	case u.User != nil:
		return errors.New("the hosting route must not carry credentials")
	}

	return nil
}

// validToken holds the hosting token to printable ASCII with no space.
func validToken(token string) error {
	if token == "" || len(token) > maxHostingToken {
		return fmt.Errorf("the hosting token must be between 1 and %d bytes", maxHostingToken)
	}

	for _, r := range token {
		if r <= ' ' || r > '~' {
			return errors.New("the hosting token must be printable ASCII with no spaces")
		}
	}

	return nil
}

// AwaitHosting is the service's waiting mode on the bloc that hosts its
// managing system. It polls the hosting route that await handed it, on
// the fetch backoff, until the route gives an address. It then writes
// the address and the ready marker that trigger configure, and ends. It
// logs codes only, never the token, the route, or the address.
func (s *Service) AwaitHosting(ctx context.Context) error {
	route, err := s.read(AwaitDir+"/"+awaitURLFile, enroll.MaxAddress)
	if err != nil {
		return fmt.Errorf("reading the hosting route: %w", err)
	}

	token, err := s.read(AwaitDir+"/"+awaitTokenFile, maxHostingToken)
	if err != nil {
		return fmt.Errorf("reading the hosting token: %w", err)
	}

	ca, err := s.read(AwaitDir+"/"+caFile, enroll.MaxCAFile)
	if err != nil {
		return fmt.Errorf("reading the deployment's CA: %w", err)
	}

	r, t := strings.TrimSpace(string(route)), strings.TrimSpace(string(token))
	if err := validRoute(r); err != nil {
		return err
	}

	if err := validToken(t); err != nil {
		return err
	}

	retry := s.backoff(enroll.FetchBackoff())

	for {
		s.note(PhaseWaiting, s.status.Code)

		status, body, err := s.Hosting.Get(ctx, r, t, ca)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		v := hostingVerdict{reason: "no answer"}
		if err == nil {
			v = readHostingAnswer(status, body, ca)
		}

		switch {
		case v.address != "":
			return s.handAddress(v.address)
		case v.closed:
			s.note(PhaseStopped, v.code)
			s.logf("the hosting route answered %s", v.reason)

			return errHostingClosed
		}

		s.status.Code = v.code
		s.logf("the hosting route answered %s; the bastion asks again", v.reason)

		if err := s.sleep(ctx, retry.Next()); err != nil {
			return err
		}
	}
}

// handAddress leaves the address and then the ready marker in the await
// directory, for configure to check and adopt.
func (s *Service) handAddress(address string) error {
	dir := s.Layout.P(AwaitDir)

	if err := replaceFile(dir, awaitAddrFile, []byte(address+"\n"), 0o600); err != nil {
		return fmt.Errorf("writing the awaited address: %w", err)
	}

	if err := replaceFile(dir, readyFile, []byte("1\n"), 0o600); err != nil {
		return fmt.Errorf("writing the awaited address: %w", err)
	}

	s.note(PhaseWaiting, "")
	s.logf("the hosting route gave the enrollment address, which configure adopts next")

	return nil
}
