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
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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

// TrustCA trusts a node whose certificate chains to a CA in caPEM. The names
// in the certificate are left unchecked, because they are the vault's domain
// and the loopback address, and never the node's own address.
func TrustCA(caPEM []byte) (Trust, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("the CA certificate is not PEM")
	}

	return func(certs []*x509.Certificate) error {
		if len(certs) == 0 {
			return ErrUntrusted
		}

		inter := x509.NewCertPool()
		for _, c := range certs[1:] {
			inter.AddCert(c)
		}

		_, err := certs[0].Verify(x509.VerifyOptions{
			Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
		})
		if err != nil {
			return ErrUntrusted
		}

		return nil
	}, nil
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

	switch {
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
