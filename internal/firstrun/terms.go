package firstrun

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	root "github.com/fivetwenty-io/ocfp-cli/firstrun"
)

// Refusal codes of the terms client. A refusal from the core keeps the
// core's own code, and a CA that holds no certificate is CodeCAInvalid.
const (
	// CodeAddressInvalid refuses an address that isn't the core's https
	// address in one form.
	CodeAddressInvalid = "FIRST_RUN_ADDRESS_INVALID"
	// CodeCoreUnreachable reports a core that couldn't be reached or
	// verified.
	CodeCoreUnreachable = "FIRST_RUN_CORE_UNREACHABLE"
	// CodeCoreAnswerInvalid reports an answer the client can't read.
	CodeCoreAnswerInvalid = "FIRST_RUN_CORE_ANSWER_INVALID"
	// CodeServerKeyChanged refuses a core whose server key changed
	// between two connections of one run.
	CodeServerKeyChanged = "FIRST_RUN_SERVER_KEY_CHANGED"
	// CodeTermsNotWaiting reports a core that waits for no acceptance.
	CodeTermsNotWaiting = "FIRST_RUN_TERMS_NOT_WAITING"
	// CodeTermsInvalid refuses terms that aren't an https link the
	// client will show.
	CodeTermsInvalid = "FIRST_RUN_TERMS_INVALID"
)

// TermsClient accepts the ACME directory's terms for one core with the
// bloc's first-run key. It dials only the core's address, verifies the
// core against its roots, and refuses a core whose server key changes
// between two of its connections.
type TermsClient struct {
	core *termsCore
}

// NewTermsClient builds the client for the core at address, which must
// be an https address with only a host and a port. roots verifies the
// core, and nil means the system roots.
func NewTermsClient(address string, roots *x509.CertPool) (*TermsClient, error) {
	base, err := normalizeCoreURL(address)
	if err != nil {
		return nil, refuse(CodeAddressInvalid, err.Error())
	}

	return &TermsClient{core: &termsCore{base: base, http: newTermsHTTPClient(base, roots)}}, nil
}

// CheckCoreAddress refuses, with CodeAddressInvalid, an address that
// NewTermsClient would refuse, before anything else is read for it.
func CheckCoreAddress(address string) error {
	_, err := normalizeCoreURL(address)
	if err != nil {
		return refuse(CodeAddressInvalid, err.Error())
	}

	return nil
}

// Address is the core's address in the one form the acceptance names.
func (c *TermsClient) Address() string { return c.core.base }

// Close drops the client's idle connections.
func (c *TermsClient) Close() { c.core.http.CloseIdleConnections() }

// WaitingTerms reads the terms the core waits for a person to accept. It
// refuses with CodeTermsNotWaiting when none wait.
func (c *TermsClient) WaitingTerms(ctx context.Context) (string, error) {
	return c.core.waitingTerms(ctx)
}

// Accept signs the acceptance of terms with priv, the bloc's first-run
// key, binds it to the core's address and the server key of the
// certificate the core presents, and sends it. It returns nil once the
// core reports that it took the acceptance of exactly terms.
func (c *TermsClient) Accept(ctx context.Context, priv ed25519.PrivateKey, terms string) error {
	challenge, mac, serverKey, err := c.core.challenge(ctx)
	if err != nil {
		return err
	}

	statement, err := termsStatement(challenge, terms, termsBinding{Audience: c.core.base, ServerKey: serverKey})
	if err != nil {
		return refuse(CodeCoreAnswerInvalid,
			"the core sent a challenge this client can't sign, so nothing was sent; check that the address is the core's")
	}

	return c.core.accept(ctx, acceptRequest{
		Statement: termsStatementLabel,
		Challenge: challenge,
		MAC:       mac,
		Audience:  c.core.base,
		ServerKey: serverKey,
		Terms:     terms,
		Signature: ed25519.Sign(priv, statement),
	})
}

// The wire format of a terms acceptance. The managing system checks the
// signature over exactly these bytes, so nothing here may change without
// the managing system changing too.
const (
	// termsPathStatus names the page that says whether terms are waiting.
	termsPathStatus = "/setup/status"
	// termsPathChallenge is where the core hands out a challenge.
	termsPathChallenge = "/setup/claim/challenge"
	// termsPathClaim is where the signed acceptance goes.
	termsPathClaim = "/setup/claim"

	// termsWaitingReason is the reason /setup/status gives while the
	// directory's terms wait for a person.
	termsWaitingReason = "TLS_TERMS_NOT_ACCEPTED"
	// termsAcceptedCode is the code of an accepted acceptance.
	termsAcceptedCode = "TLS_TERMS_ACCEPTED"
	// termsStatementLabel is the label the acceptance's statement and request
	// carry. The managing system compares it byte for byte.
	termsStatementLabel = "ocfp-setup-terms-v2"

	// serverKeySize is the size of a server key, a SHA-256 digest.
	serverKeySize = sha256.Size
	// macSize is the size of the MAC that comes with a challenge.
	macSize = sha256.Size
	// maxChallenge bounds the challenge bytes this client will sign. A real
	// challenge is a few dozen bytes.
	maxChallenge = 512
	// maxTermsURL is the longest terms URL the core takes.
	maxTermsURL = 2048
	// maxAudience bounds the address inside a statement.
	maxAudience = 512
	// maxTermsBody is the largest request body the core reads.
	maxTermsBody = 4 << 10
	// maxTermsAnswer bounds an answer this client reads from the core.
	maxTermsAnswer = 16 << 10
	// termsTimeout bounds each request to the core.
	termsTimeout = 60 * time.Second
	// maxTermsDetail bounds, in bytes, a piece of text this client shows
	// from a network error.
	maxTermsDetail = 300
)

// termsCodeShape is the shape of a refusal code the client will name when
// it hasn't a sentence for the code.
var termsCodeShape = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// Why a terms statement can't be built.
var (
	errTermsBinding   = errors.New("the address or the server key is not one a statement can bind")
	errTermsChallenge = errors.New("the challenge is empty or too long to sign")
	errTermsURL       = errors.New("the terms URL is not one the core takes")
)

// termsBinding is what an acceptance's signature names besides its
// challenge and its terms. Audience is the core's address in the form
// normalizeCoreURL gives, and ServerKey is the server key of the
// certificate the core presented there.
type termsBinding struct {
	Audience  string
	ServerKey []byte
}

// checkTermsURL refuses a terms URL that the core wouldn't take, which is
// also one this client shouldn't show an operator. It must be an https
// address of printable ASCII, at most maxTermsURL bytes, with a host and
// no credentials, opaque part, or fragment. A query is allowed, even an
// empty one.
func checkTermsURL(raw string) error {
	if raw == "" || len(raw) > maxTermsURL {
		return errTermsURL
	}

	for i := range len(raw) {
		if raw[i] <= ' ' || raw[i] > '~' {
			return errTermsURL
		}
	}

	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.Opaque != "" || parsed.Fragment != "" ||
		strings.Contains(raw, "#") {
		return errTermsURL
	}

	return nil
}

// termsStatement builds the bytes the acceptance signs. They are, in
// order, the label with its length in one byte, then the payload with its
// length in two bytes, then the address with its length in two bytes,
// then the 32-byte server key. The payload is the challenge whole, then
// the terms URL's length in two bytes, then the URL. Every length is big
// endian.
func termsStatement(challenge []byte, terms string, bind termsBinding) ([]byte, error) {
	if len(challenge) == 0 || len(challenge) > maxChallenge {
		return nil, errTermsChallenge
	}

	err := checkTermsURL(terms)
	if err != nil {
		return nil, err
	}

	if bind.Audience == "" || len(bind.Audience) > maxAudience || len(bind.ServerKey) != serverKeySize {
		return nil, errTermsBinding
	}

	for i := range len(bind.Audience) {
		if bind.Audience[i] <= ' ' || bind.Audience[i] > '~' {
			return nil, errTermsBinding
		}
	}

	label := termsStatementLabel
	payloadLen := len(challenge) + 2 + len(terms)

	out := make([]byte, 0, 1+len(label)+2+payloadLen+2+len(bind.Audience)+len(bind.ServerKey))
	out = append(out, byte(len(label))) // #nosec G115 -- the label is 21 bytes
	out = append(out, label...)
	out = binary.BigEndian.AppendUint16(out, uint16(payloadLen)) // #nosec G115 -- bounded by maxChallenge and maxTermsURL
	out = append(out, challenge...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(terms))) // #nosec G115 -- bounded by maxTermsURL
	out = append(out, terms...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(bind.Audience))) // #nosec G115 -- bounded by maxAudience
	out = append(out, bind.Audience...)
	out = append(out, bind.ServerKey...)

	return out, nil
}

// serverKeyOfConn is the server key of the leaf certificate the server of
// state presented, the SHA-256 of its DER SubjectPublicKeyInfo.
func serverKeyOfConn(state *tls.ConnectionState) ([]byte, error) {
	if state == nil || len(state.PeerCertificates) == 0 {
		return nil, errTermsNoPeer
	}

	sum := sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo)

	return sum[:], nil
}

var (
	errTermsNoPeer = errors.New("the server sent no certificate")
	// errTermsServerChanged refuses a connection whose server presents
	// another key than the first connection of the same run did.
	errTermsServerChanged = errors.New("the server presented another key than on the first connection")
	errTermsElsewhere     = errors.New("this command dials only the core's address")
)

// termsPin remembers the server key of a run's first connection and
// refuses any later connection whose server presents another.
type termsPin struct {
	mu  sync.Mutex
	key []byte
}

// verify is the VerifyConnection hook of the client. It runs after the
// ordinary chain and name checks, during the handshake, so a connection
// that fails it never carries a request.
func (p *termsPin) verify(state tls.ConnectionState) error {
	key, err := serverKeyOfConn(&state)
	if err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.key == nil {
		p.key = key

		return nil
	}

	if string(p.key) != string(key) {
		return errTermsServerChanged
	}

	return nil
}

// newTermsHTTPClient builds the client for the core at base, the address
// normalizeCoreURL gives. It verifies the server against roots, or the
// system roots when roots is nil, and it never turns
// verification off. Its transport dials only the core's address, uses no
// proxy, opens a fresh connection for each request so the key pin checks
// every one, and follows no redirect, which could carry the request
// elsewhere.
func newTermsHTTPClient(base string, roots *x509.CertPool) *http.Client {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, VerifyConnection: (&termsPin{}).verify}

	// base is the form normalizeCoreURL gives, which always parses. An
	// address that didn't would leave want empty, which dials nothing.
	want := ""

	if parsed, err := url.Parse(base); err == nil {
		port := parsed.Port()
		if port == "" {
			port = defaultHTTPSPort
		}

		want = net.JoinHostPort(parsed.Hostname(), port)
	}

	//nolint:exhaustruct // Using zero values for optional fields
	transport := &http.Transport{
		TLSClientConfig:   cfg,
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if addr != want {
				return nil, errTermsElsewhere
			}

			var dialer net.Dialer

			return dialer.DialContext(ctx, "tcp", want)
		},
	}

	//nolint:exhaustruct // Using zero values for optional fields
	return &http.Client{
		Transport:     transport,
		Timeout:       termsTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Why an address is refused. None repeats the address, which could carry
// a password.
var (
	errCoreNotURL    = errors.New("the address is not a URL; give it as https://HOST")
	errCoreNotHTTPS  = errors.New("the address must start with https://, because the acceptance travels only over a verified connection")
	errCoreUser      = errors.New("the address must not carry a user name or password")
	errCorePath      = errors.New("the address must name only the host, with no path, query, or fragment")
	errCoreNoHost    = errors.New("the address names no host")
	errCoreEmptyPort = errors.New("the address names an empty port")
	errCoreBadPort   = errors.New("the address names a port that is not between 1 and 65535")
	errCoreZeroPort  = errors.New("the address names its port with a leading zero; give the port without one")
	errCoreIPForm    = errors.New("the address's IP address must be in its shortest form, with no zone; give an IPv6 address as its shortest text, in lower case")
	errCoreHostForm  = errors.New("the address's host must be an IP address or a name in ASCII; give an internationalized name in its xn-- form")
	errCoreHostLong  = errors.New("the address's host is longer than a host name can be")
	errCoreHostParts = errors.New("the address's host has an empty part, a trailing dot, or a part longer than a host name allows")
	errCoreHostNum   = errors.New("the address's host ends in a number but is not an IPv4 address; give an IPv4 address as four decimal numbers with no leading zeros")
	errCoreHostColon = errors.New("the address's host is not an IP address")
)

// Limits on a host name, which DNS sets.
const (
	maxHostName  = 253
	maxHostLabel = 63
)

// normalizeCoreURL returns a core's address as scheme and host alone, in
// lower case, with the default port dropped and no trailing slash. The
// acceptance's signature names this form, and the core compares it byte
// for byte with its own public address. It refuses an address that isn't
// https, names no host, has a host that isn't ASCII or a bad port, or
// carries a user, a path, a query, or a fragment. It also refuses every
// address with another spelling of the same place, so one place has one
// form.
func normalizeCoreURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)

	switch {
	case err != nil || parsed.Opaque != "":
		return "", errCoreNotURL
	case !strings.EqualFold(parsed.Scheme, "https"):
		return "", errCoreNotHTTPS
	case parsed.User != nil:
		return "", errCoreUser
	case strings.Trim(parsed.Path, "/") != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "":
		return "", errCorePath
	}

	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", errCoreNoHost
	}

	err = checkCoreHost(host)
	if err != nil {
		return "", err
	}

	port, err := normalizeCorePort(parsed)
	if err != nil {
		return "", err
	}

	switch {
	case port != "":
		return "https://" + net.JoinHostPort(host, port), nil
	case strings.Contains(host, ":"):
		return "https://[" + host + "]", nil
	default:
		return "https://" + host, nil
	}
}

// normalizeCorePort returns the port parsed names, or the empty string
// when it names none or names the default, 443. It refuses an empty port,
// one outside 1 to 65535, and one with a leading zero.
func normalizeCorePort(parsed *url.URL) (string, error) {
	port := parsed.Port()
	if port == "" && strings.HasSuffix(parsed.Host, ":") {
		return "", errCoreEmptyPort
	}

	if port == "" {
		return "", nil
	}

	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return "", errCoreBadPort
	}

	if port != strconv.FormatUint(n, 10) {
		return "", errCoreZeroPort
	}

	if n == 443 {
		return "", nil
	}

	return port, nil
}

// checkCoreHost refuses a host, in lower case, that is not an IP address
// with no zone in its shortest text, or a name of ASCII letters, digits,
// and hyphens in labels that aren't empty, with no trailing dot and a last
// label that isn't a number.
func checkCoreHost(host string) error {
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" || addr.Is4In6() || addr.String() != host {
			return errCoreIPForm
		}

		return nil
	}

	if strings.Contains(host, ":") {
		return errCoreHostColon
	}

	for i := range len(host) {
		c := host[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return errCoreHostForm
		}
	}

	if len(host) > maxHostName {
		return errCoreHostLong
	}

	labels := strings.Split(host, ".")
	for _, label := range labels {
		if label == "" || len(label) > maxHostLabel {
			return errCoreHostParts
		}
	}

	if numericLabel(labels[len(labels)-1]) {
		return errCoreHostNum
	}

	return nil
}

// numericLabel reports whether label is a number in decimal, or in hex
// after 0x, which a resolver can read as part of an IPv4 address.
func numericLabel(label string) bool {
	digits := label
	hex := strings.HasPrefix(label, "0x")

	if hex {
		digits = label[2:]
	}

	for i := range len(digits) {
		c := digits[i]
		if (c < '0' || c > '9') && (!hex || c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// safeTermsText shows every control or other non-printing character of s,
// and every byte that isn't UTF-8, as an escape such as \x1b, so none
// reaches the terminal, and it cuts the result at maxTermsDetail bytes.
// Every error from the network goes through it, because such an error can
// hold text the server chose.
func safeTermsText(s string) string {
	var b strings.Builder

	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])

		var piece string

		switch {
		case r == utf8.RuneError && size == 1:
			piece = fmt.Sprintf(`\x%02x`, s[i])
		case unicode.IsPrint(r):
			piece = string(r)
		case r < utf8.RuneSelf:
			piece = fmt.Sprintf(`\x%02x`, r)
		case r <= 0xffff:
			piece = fmt.Sprintf(`\u%04x`, r)
		default:
			piece = fmt.Sprintf(`\U%08x`, r)
		}

		if b.Len()+len(piece) > maxTermsDetail {
			b.WriteString("...")

			break
		}

		b.WriteString(piece)

		i += size
	}

	return b.String()
}

// acceptRequest is the body of the acceptance. Each []byte travels as
// standard base64 with padding, which is how encoding/json writes it.
type acceptRequest struct {
	Statement string `json:"statement"`
	Challenge []byte `json:"challenge"`
	MAC       []byte `json:"mac"`
	Audience  string `json:"audience"`
	ServerKey []byte `json:"server_key"`
	Terms     string `json:"terms"`
	Signature []byte `json:"signature"`
}

// termsCore talks to one core.
type termsCore struct {
	base string
	http *http.Client
}

// termsAnswer is one answer from the core.
type termsAnswer struct {
	status int
	body   []byte
	tls    *tls.ConnectionState
}

// call makes one request and reads a bounded answer. A server key that
// changed since the run's first connection fails before any request is
// sent, and call says so.
func (c *termsCore) call(ctx context.Context, method, path string, payload []byte) (termsAnswer, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return termsAnswer{}, &root.Error{Code: CodeCoreUnreachable, Detail: safeTermsText(err.Error())}
	}

	req.Header.Set("Accept", "application/json")

	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return termsAnswer{}, termsTransportError(err)
	}

	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTermsAnswer))
	if err != nil {
		return termsAnswer{}, &root.Error{Code: CodeCoreAnswerInvalid, Detail: "the core's answer was cut off"}
	}

	return termsAnswer{status: resp.StatusCode, body: data, tls: resp.TLS}, nil
}

// termsTransportError describes a request that got no answer.
func termsTransportError(err error) error {
	if errors.Is(err, errTermsServerChanged) {
		return &root.Error{
			Code: CodeServerKeyChanged,
			Detail: "the address presented another server key than on its first connection, so nothing more was sent; " +
				"check that nothing between here and the core answers in its place",
		}
	}

	return &root.Error{
		Code:   CodeCoreUnreachable,
		Detail: "the core could not be reached or verified: " + safeTermsText(err.Error()),
	}
}

// waitingTerms reads the terms the core waits for a person to accept. It
// refuses when none wait, or when the link isn't one this command will
// show.
func (c *termsCore) waitingTerms(ctx context.Context) (string, error) {
	answer, err := c.call(ctx, http.MethodGet, termsPathStatus, nil)
	if err != nil {
		return "", err
	}

	if answer.status != http.StatusOK {
		return "", termsRefusal(answer, "reading the setup status")
	}

	var status struct {
		TLSReason string `json:"tlsReason"`
		TLSTerms  string `json:"tlsTerms"`
	}

	err = json.Unmarshal(answer.body, &status)
	if err != nil {
		return "", &root.Error{Code: CodeCoreAnswerInvalid, Detail: "the core's setup status can't be read"}
	}

	if status.TLSReason != termsWaitingReason {
		return "", &root.Error{
			Code:   CodeTermsNotWaiting,
			Detail: "the core isn't waiting for anyone to accept terms, so there is nothing to accept",
		}
	}

	if checkTermsURL(status.TLSTerms) != nil {
		return "", &root.Error{
			Code:   CodeTermsInvalid,
			Detail: "the core named terms that aren't an https link this command will show, so nothing was sent",
		}
	}

	return status.TLSTerms, nil
}

// challenge fetches a challenge, and the server key of the certificate the
// core presented on the connection that brought it.
func (c *termsCore) challenge(ctx context.Context) ([]byte, []byte, []byte, error) {
	answer, err := c.call(ctx, http.MethodGet, termsPathChallenge, nil)
	if err != nil {
		return nil, nil, nil, err
	}

	if answer.status != http.StatusOK {
		return nil, nil, nil, termsRefusal(answer, "asking for a challenge")
	}

	var reply struct {
		Challenge []byte `json:"challenge"`
		MAC       []byte `json:"mac"`
	}

	err = json.Unmarshal(answer.body, &reply)
	if err != nil || len(reply.Challenge) == 0 || len(reply.Challenge) > maxChallenge || len(reply.MAC) != macSize {
		return nil, nil, nil, &root.Error{
			Code:   CodeCoreAnswerInvalid,
			Detail: "the core's challenge can't be read, so nothing was sent",
		}
	}

	serverKey, err := serverKeyOfConn(answer.tls)
	if err != nil {
		return nil, nil, nil, &root.Error{
			Code:   CodeCoreAnswerInvalid,
			Detail: "the core's connection named no server certificate, so nothing was sent",
		}
	}

	return reply.Challenge, reply.MAC, serverKey, nil
}

// accept sends the acceptance and reports the core's answer. Once the
// request is sent, an answer that is neither an acceptance nor a refusal
// may hide an acceptance that landed, so the error says how to check.
func (c *termsCore) accept(ctx context.Context, req acceptRequest) error {
	payload, err := json.Marshal(req)
	if err != nil || len(payload) >= maxTermsBody {
		return &root.Error{Code: CodeCoreAnswerInvalid, Detail: "the acceptance is too large for the core to read, so nothing was sent"}
	}

	answer, err := c.call(ctx, http.MethodPost, termsPathClaim, payload)
	if err != nil {
		if root.CodeOf(err) == CodeServerKeyChanged {
			return err
		}

		return withLostAnswer(err)
	}

	if answer.status != http.StatusOK {
		return termsRefusal(answer, "sending the acceptance")
	}

	var reply struct {
		Code  string `json:"code"`
		Terms string `json:"terms"`
	}

	err = json.Unmarshal(answer.body, &reply)
	if err != nil || reply.Code != termsAcceptedCode || reply.Terms != req.Terms {
		return withLostAnswer(&root.Error{Code: CodeCoreAnswerInvalid, Detail: "the core's answer to the acceptance can't be read"})
	}

	return nil
}

// withLostAnswer adds to an error the advice for an acceptance whose
// answer never arrived.
func withLostAnswer(err error) error {
	var coded *root.Error
	if !errors.As(err, &coded) {
		return err
	}

	return &root.Error{
		Code: coded.Code,
		Detail: coded.Detail + "; the core may have taken the acceptance, so run 'ocfp first-run accept-terms' again, " +
			"and if it says no terms are waiting, the acceptance landed",
	}
}

// termsReasonSentences say, for each reason of SETUP_CLAIM_REFUSED, what
// it means for the operator. A reason that isn't here is never shown.
var termsReasonSentences = map[string]string{
	"mac": "the core did not recognize its own challenge, so run the command again, " +
		"and check that every core behind the address shares one secrets store",
	"time":       "the request reached the core more than a minute after its challenge, so run the command again",
	"server-key": "the core serves another certificate than the one the deployment names for its public address, so check that the deployment names the certificate that address presents",
	"signature":  "the core did not accept the signature, so check that the first-run code is this deployment's, as 'ocfp first-run show' prints it",
	"spent":      "another request already spent this challenge, so run the command again",
}

// termsRefusalSentences say what each refusal code the core sends means
// for the operator. The command never shows text the server sent along
// with a code.
var termsRefusalSentences = map[string]string{
	"REQUEST_INVALID":     "the core could not read the acceptance, so this ocfp and the managing system may not agree on its form; update whichever is older",
	"SETUP_CLAIM_REFUSED": "the core refused the acceptance",
	"TLS_TERMS_ACCEPTANCE_REFUSED": "the terms are not the directory's current ones, this challenge was already used, or no acceptance is waiting; " +
		"run the command again to read the current terms",
	"ALREADY_INITIALIZED": "setup is finished, so only an administrator who has signed in can accept terms; " +
		"sign in to the managing system and accept them there",
	"SETUP_CLAIM_WRONG_ADDRESS": "the address is not the core's public address",
	"RATE_LIMITED":              "too many attempts came from this address, so wait a few minutes and run the command again",
	"SETUP_CLAIM_NO_SERVER_KEY": "the core can't name the key of its own certificate, so it can't take an acceptance bound to it; " +
		"check that the deployment names the certificate its public address presents",
	"SETUP_CLAIM_UNAVAILABLE": "the core carries no first-run key, so it can't check the acceptance; redeploy the managing system with the bloc's first-run key",
	"SERVICE_UNAVAILABLE":     "the core can't keep the acceptance right now, so run the command again in a minute",
}

// termsRefusal turns a refusal the core sent into an error that names its
// code and says in a sentence what it means. It shows the core's reason
// only through termsReasonSentences, and its address only when the
// certificate it answered with covers that address. A body with no code
// reads as an unreadable answer, with the step that drew it.
func termsRefusal(answer termsAnswer, step string) error {
	var body struct {
		Code    string `json:"code"`
		Reason  string `json:"reason"`
		Address string `json:"address"`
	}

	if json.Unmarshal(answer.body, &body) != nil || body.Code == "" {
		return &root.Error{
			Code:   CodeCoreAnswerInvalid,
			Detail: fmt.Sprintf("the core answered HTTP %d with no refusal code while %s", answer.status, step),
		}
	}

	sentence, known := termsRefusalSentences[body.Code]

	switch {
	case !known && termsCodeShape.MatchString(body.Code):
		sentence = "the core refused with a code this ocfp doesn't know, so update ocfp"
	case !known:
		return &root.Error{Code: CodeCoreAnswerInvalid, Detail: "the core refused with a code this ocfp can't read"}
	}

	switch body.Code {
	case "SETUP_CLAIM_REFUSED":
		if hint, ok := termsReasonSentences[body.Reason]; ok {
			sentence = hint
		}
	case "SETUP_CLAIM_WRONG_ADDRESS":
		sentence += "; use " + termsWrongAddress(body.Address, answer.tls)
	}

	return &root.Error{Code: body.Code, Detail: sentence}
}

// termsWrongAddress names the address a SETUP_CLAIM_WRONG_ADDRESS refusal
// gives, when it is in the one form normalizeCoreURL gives, fits on a
// line, and names a host the certificate on the same answer covers. That
// is another name of the certificate the operator already trusts here, so
// a server can't steer the operator to an address of its choosing.
func termsWrongAddress(address string, state *tls.ConnectionState) string {
	const unnamed = "the core's public address"

	norm, err := normalizeCoreURL(address)
	if err != nil || norm != address || len(address) > maxTermsDetail || state == nil || len(state.PeerCertificates) == 0 {
		return unnamed
	}

	parsed, err := url.Parse(address)
	if err != nil || state.PeerCertificates[0].VerifyHostname(parsed.Hostname()) != nil {
		return unnamed
	}

	return address
}
