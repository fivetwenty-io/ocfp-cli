package vault

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/vault/api"
)

// ErrChainCANotPEM is returned when the CA a client is pinned to is not a
// PEM certificate.
var ErrChainCANotPEM = errors.New("the CA certificate to pin is not PEM")

// errNoPeerCertificate is a server that sent no certificate.
var errNoPeerCertificate = errors.New("the vault sent no certificate")

// errPinTransport is a client whose transport takes no certificate check.
var errPinTransport = errors.New("pin the vault's certificate: unsupported transport")

// SafeTargetURL returns the URL of the safe target name in ~/.saferc. A
// target with no token is not one.
func SafeTargetURL(name string) (string, error) {
	url, _, _, err := readSafeConfigTarget(name)
	if err != nil {
		return "", err
	}

	return url, nil
}

// NewClientForSafeTarget makes a client for the safe target name in
// ~/.saferc, with the target's URL and token. With chainCA set, every
// certificate the vault presents must chain to that CA, whatever the
// target's skip_verify says, and its names are left unchecked, since a
// vault's certificate names its domain rather than the address a target
// may use. Without chainCA, the target's skip_verify holds.
func NewClientForSafeTarget(name string, chainCA []byte) (*Client, error) {
	url, token, skipVerify, err := readSafeConfigTarget(name)
	if err != nil {
		return nil, err
	}

	return NewClient(&Config{Address: url, Token: token, TLSSkip: skipVerify, chainCA: chainCA})
}

// pinChain has the client of c accept only a server certificate that
// chains to the CA in caPEM.
func pinChain(c *api.Config, caPEM []byte) error {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return ErrChainCANotPEM
	}

	transport, ok := c.HttpClient.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		return fmt.Errorf("pin the vault's CA: unsupported transport %T", c.HttpClient.Transport)
	}

	transport.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // VerifyConnection checks the chain against the pinned CA
	transport.TLSClientConfig.VerifyConnection = func(cs tls.ConnectionState) error { return chainTo(roots, cs) }

	return nil
}

// chainTo checks that the peer's certificate chains to roots.
func chainTo(roots *x509.CertPool, cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errNoPeerCertificate
	}

	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}

	_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return fmt.Errorf("the vault's certificate does not chain to the pinned CA: %w", err)
	}

	return nil
}
