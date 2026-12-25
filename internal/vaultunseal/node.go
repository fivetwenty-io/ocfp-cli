// Package vaultunseal opens the nodes of a sealed management vault with the
// key shares that people type. It needs neither Genesis nor a vault that
// answers, because the vault it opens is the one that Genesis and ocfp keep
// their secrets in.
package vaultunseal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"time"
)

// APIPort is the port each node of a management vault serves its API on.
const APIPort = "443"

const (
	// nodeTimeout is how long one request to a node may take.
	nodeTimeout = 10 * time.Second

	// maxAnswer is the most bytes of a node's answer that are read.
	maxAnswer = 64 << 10
)

// These say how a node failed. None of them quotes what the node answered,
// because an answer to a share could hold it.
var (
	// ErrUntrusted is returned for a node whose certificate is not the
	// vault's. No share is ever sent to one.
	ErrUntrusted = errors.New("its certificate is not one that this vault's CA signed")

	// ErrTooEarly is returned for a node whose certificate the vault's CA did
	// sign and that this host's clock puts before its first day.
	ErrTooEarly = errors.New("its certificate or the CA certificate that signed it is not valid yet, so check this host's clock")

	// ErrUnreachable is returned for a node that does not answer.
	ErrUnreachable = errors.New("it does not answer")

	// ErrNotAVault is returned for a node that answers as something else.
	ErrNotAVault = errors.New("it does not answer as a vault")

	// ErrRefused is returned for a share that a node did not take.
	ErrRefused = errors.New("it refused the key")
)

// Seal is what a node says of its own seal.
type Seal struct {
	Initialized bool   `json:"initialized"`
	Sealed      bool   `json:"sealed"`
	Type        string `json:"type"`

	// Shares is how many shares the vault's key was split into, Threshold
	// how many of them open the node, and Progress how many it has taken
	// since it was last sealed.
	Shares    int `json:"n"`
	Threshold int `json:"t"`
	Progress  int `json:"progress"`
}

// Trust checks the certificates that a node presents, its own first.
type Trust func(certs []*x509.Certificate) error

// ExpiredError is returned for a node whose certificate the vault's CA did
// sign, when that certificate or the CA's has expired since. The node gets no
// share on the CA's word, and a person may still accept its certificate.
type ExpiredError struct {
	// Node is when the node's certificate expired, and CA is when one that
	// signed it did. The zero time stands for one that is still valid.
	Node, CA time.Time
}

func (e *ExpiredError) Error() string {
	switch {
	case e.CA.IsZero():
		return "its certificate expired on " + expiryDate(e.Node)
	case e.Node.IsZero():
		return "the CA certificate that signed it expired on " + expiryDate(e.CA)
	default:
		return "its certificate expired on " + expiryDate(e.Node) + ", and the CA certificate that signed it on " + expiryDate(e.CA)
	}
}

func expiryDate(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// TrustCA trusts a node whose certificate chains to a CA in caPEM. The names
// in the certificate are left unchecked, because they are the vault's domain
// and the loopback address, and never the node's own address.
//
// A chain that is right in all but its dates is an ExpiredError or
// ErrTooEarly, and any other failure is ErrUntrusted.
func TrustCA(caPEM []byte) (Trust, error) {
	cas := parseCerts(caPEM)
	if len(cas) == 0 {
		return nil, errors.New("the CA certificate is not PEM")
	}

	return func(certs []*x509.Certificate) error {
		if len(certs) == 0 {
			return ErrUntrusted
		}

		_, err := chainsTo(cas, certs)
		if err == nil {
			return nil
		}

		chains, err := chainsTo(undated(cas), undated(certs))
		if err != nil {
			return ErrUntrusted
		}

		return datesOf(chains, append(slices.Clone(cas), certs...))
	}, nil
}

// chainsTo returns the chains from the first of certs to one of cas.
func chainsTo(cas, certs []*x509.Certificate) ([][]*x509.Certificate, error) {
	roots, inter := x509.NewCertPool(), x509.NewCertPool()
	for _, c := range cas {
		roots.AddCert(c)
	}

	for _, c := range certs[1:] {
		inter.AddCert(c)
	}

	//nolint:exhaustruct // the time is now, and the names are left unchecked
	return certs[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
}

// undated returns copies of certs that are valid at any time. Verify then
// checks everything but the dates, since the signatures are over the raw
// certificates, which stay as they are.
func undated(certs []*x509.Certificate) []*x509.Certificate {
	out := make([]*x509.Certificate, 0, len(certs))

	for _, c := range certs {
		always := *c
		always.NotBefore, always.NotAfter = time.Time{}, time.Date(9999, time.December, 31, 0, 0, 0, 0, time.UTC)
		out = append(out, &always)
	}

	return out
}

// datesOf says which certificate keeps the best of chains, whose certificates
// are undated copies of ones in originals, from being valid now.
func datesOf(chains [][]*x509.Certificate, originals []*x509.Certificate) error {
	now := time.Now()

	var best *ExpiredError

	for _, chain := range chains {
		var (
			e     ExpiredError
			early bool
		)

		for i, c := range chain {
			at := slices.IndexFunc(originals, c.Equal)
			if at < 0 {
				return ErrUntrusted
			}

			dated := originals[at]
			early = early || now.Before(dated.NotBefore)

			switch {
			case !now.After(dated.NotAfter):
			case i == 0:
				e.Node = dated.NotAfter
			default:
				e.CA = dated.NotAfter
			}
		}

		// The CA's own expiry counts only when no other chain is without one.
		if !early && (best == nil || e.CA.IsZero()) {
			best = &e
		}
	}

	if best == nil {
		return ErrTooEarly
	}

	return best
}

// parseCerts returns the certificates in b.
func parseCerts(b []byte) []*x509.Certificate {
	var certs []*x509.Certificate

	for block, rest := pem.Decode(b); block != nil; block, rest = pem.Decode(rest) {
		if block.Type != "CERTIFICATE" {
			continue
		}

		c, err := x509.ParseCertificate(block.Bytes)
		if err == nil {
			certs = append(certs, c)
		}
	}

	return certs
}

// CurrentCAs returns the certificates in caPEM that have not expired. It is an
// error when none is left.
func CurrentCAs(caPEM []byte) ([]byte, error) {
	var (
		current []byte
		expired time.Time
	)

	for _, c := range parseCerts(caPEM) {
		if time.Now().After(c.NotAfter) {
			expired = c.NotAfter

			continue
		}

		current = append(current, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...) //nolint:exhaustruct // it has no headers
	}

	switch {
	case len(current) > 0:
		return current, nil
	case !expired.IsZero():
		return nil, fmt.Errorf("the CA certificate expired on %s", expiryDate(expired))
	default:
		return nil, errors.New("the CA certificate is not PEM")
	}
}

// TrustCertificate trusts only a node that presents the certificate whose
// SHA-256 fingerprint is fingerprint.
func TrustCertificate(fingerprint [sha256.Size]byte) Trust {
	return func(certs []*x509.Certificate) error {
		if len(certs) == 0 || sha256.Sum256(certs[0].Raw) != fingerprint {
			return ErrUntrusted
		}

		return nil
	}
}

// Certificates returns the certificates that the node at addr presents,
// without judging them. It sends the node nothing but the TLS handshake.
func Certificates(ctx context.Context, addr string) ([]*x509.Certificate, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()

	dialer := &tls.Dialer{Config: tlsConfig(func([]*x509.Certificate) error { return nil })}

	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, ErrUnreachable
	}

	defer func() { _ = conn.Close() }()

	tc, ok := conn.(*tls.Conn)
	if !ok {
		return nil, ErrUnreachable
	}

	return tc.ConnectionState().PeerCertificates, nil
}

// tlsConfig has trust judge the certificates of every connection.
func tlsConfig(trust Trust) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // VerifyConnection has trust check the certificates
		VerifyConnection:   func(cs tls.ConnectionState) error { return trust(cs.PeerCertificates) },
	}
}

// Client talks to the nodes of one vault. It sends no token, follows no
// redirect, and uses no proxy, so a share reaches a trusted node and nothing
// else.
type Client struct {
	http *http.Client
}

// NewClient returns a client for the nodes that trust accepts.
func NewClient(trust Trust) *Client {
	return &Client{http: &http.Client{
		Transport: &http.Transport{
			Proxy:             nil,
			DialContext:       (&net.Dialer{Timeout: nodeTimeout}).DialContext,
			TLSClientConfig:   tlsConfig(trust),
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Seal reads the seal of the node at addr.
func (c *Client) Seal(ctx context.Context, addr string) (Seal, error) {
	return c.do(ctx, http.MethodGet, addr, "/v1/sys/seal-status", nil)
}

// Unseal gives share to the node at addr, and returns the node's seal
// afterward. ErrRefused means that the node did not take the share, or that
// it had enough of them and they did not open it, in which case it threw
// away every share it held. Its seal says which.
func (c *Client) Unseal(ctx context.Context, addr string, share []byte) (Seal, error) {
	// LooksLikeShare lets through no character that JSON escapes.
	if !LooksLikeShare(share) {
		return Seal{}, ErrRefused
	}

	body := make([]byte, 0, len(share)+len(`{"key":""}`))
	body = append(body, `{"key":"`...)
	body = append(body, share...)
	body = append(body, `"}`...)

	defer clear(body)

	return c.do(ctx, http.MethodPost, addr, "/v1/sys/unseal", body)
}

// do sends one request and reads the seal in the answer.
func (c *Client) do(ctx context.Context, method, addr, path string, body []byte) (Seal, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, "https://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return Seal{}, ErrUnreachable
	}

	resp, err := c.http.Do(req)

	var expired *ExpiredError

	switch {
	case errors.As(err, &expired):
		return Seal{}, expired
	case errors.Is(err, ErrTooEarly):
		return Seal{}, ErrTooEarly
	case errors.Is(err, ErrUntrusted):
		return Seal{}, ErrUntrusted
	case err != nil:
		return Seal{}, ErrUnreachable
	}

	defer func() { _ = resp.Body.Close() }()

	// A node answers 400 to a share that is wrong and 500 to shares that
	// cannot be combined, such as two of different lengths.
	if method == http.MethodPost && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusInternalServerError) {
		return Seal{}, ErrRefused
	}

	if resp.StatusCode != http.StatusOK {
		return Seal{}, fmt.Errorf("%w (HTTP %d)", ErrNotAVault, resp.StatusCode)
	}

	var s Seal

	err = json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&s)
	if err != nil || s.Type == "" {
		return Seal{}, ErrNotAVault
	}

	return s, nil
}

// The shortest and longest text that can be a share. A 256-bit key gives
// shares of 44 characters in base64 and 66 in hex.
const (
	minShare = 16
	maxShare = 512
)

// LooksLikeShare reports whether b could be a key share, which is hex or
// base64.
func LooksLikeShare(b []byte) bool {
	if len(b) < minShare || len(b) > maxShare {
		return false
	}

	for _, c := range b {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case c == '+', c == '/', c == '=', c == '-', c == '_':
		default:
			return false
		}
	}

	return true
}
