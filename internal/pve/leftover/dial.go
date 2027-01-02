package leftover

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	pve "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/client"
	pveapierrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
)

// dialTimeout bounds each read of the Proxmox VE API.
const dialTimeout = 30 * time.Second

// ErrConfig is a bloc config that does not say how to reach Proxmox VE.
var ErrConfig = errors.New("the bloc config does not say how to reach Proxmox VE")

// Dial returns a reader of the Proxmox VE API that the bloc config names,
// with the credentials the config holds. It sends nothing until the first
// read.
func Dial(cfg *config.Config) (Getter, error) {
	if cfg == nil || !strings.EqualFold(cfg.Provider, "pve") {
		return nil, fmt.Errorf("%w: its provider is not pve", ErrConfig)
	}

	host, port, protocol := splitEndpoint(cfg.APIEndpoint)
	if host == "" {
		return nil, fmt.Errorf("%w: it sets no api_endpoint", ErrConfig)
	}

	opts := pve.Options{Host: host, Port: port, Protocol: protocol, Timeout: dialTimeout}

	token := cfg.AuthToken != "" && cfg.TokenSecret != ""
	userPass := cfg.Username != "" && cfg.Password != ""

	switch {
	case token && userPass:
		return nil, fmt.Errorf("%w: it sets both an API token and a username and password", ErrConfig)
	case token:
		opts.APIToken, opts.APITokenName = cfg.AuthToken+"="+cfg.TokenSecret, "PVEAPIToken"
	case userPass:
		opts.Username, opts.Password, opts.AutoLogin = cfg.Username, cfg.Password, true
		if !strings.Contains(opts.Username, "@") {
			opts.Username += "@pam"
		}
	default:
		return nil, fmt.Errorf("%w: it sets neither an API token nor a username and password", ErrConfig)
	}

	ca := cafile.Path(cfg.VerifySSL, cfg.APICAFile)

	err := cafile.Check(ca)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConfig, err)
	}

	switch {
	case !cfg.VerifySSL:
		opts.SSLOptions = &pve.SSLOptions{VerifyMode: pve.SSLVerifyNone}
	case ca != "":
		opts.SSLOptions = &pve.SSLOptions{VerifyMode: pve.SSLVerifyFull, VerifyHostname: true, CACert: ca}
	}

	client, err := pve.NewClient(opts)
	if err != nil {
		return nil, fmt.Errorf("%w: the Proxmox VE client cannot be built (%s)", ErrConfig, Describe(err))
	}

	return client, nil
}

// splitEndpoint splits an api_endpoint, given as a host, a host and port,
// or a URL, into its host, port, and scheme. A part it does not give is
// left empty, so the client's default applies.
func splitEndpoint(endpoint string) (string, int, string) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return "", 0, ""
	}

	if strings.Contains(endpoint, "://") {
		u, err := url.Parse(endpoint)
		if err != nil {
			return "", 0, ""
		}

		port, _ := strconv.Atoi(u.Port())

		return u.Hostname(), port, u.Scheme
	}

	host, p, err := net.SplitHostPort(endpoint)
	if err != nil {
		return endpoint, 0, ""
	}

	port, _ := strconv.Atoi(p)

	return host, port, ""
}

// Describe names the class of a failed read, and never its text, which can
// carry what the server said.
func Describe(err error) string {
	var (
		apiErr   *pveapierrors.APIError
		permErr  *pveapierrors.PermissionError
		paramErr *pveapierrors.ParameterError
		authErr  *pveapierrors.AuthenticationError
		netErr   net.Error
		certErr  *tls.CertificateVerificationError
	)

	switch {
	case errors.As(err, &permErr):
		return fmt.Sprintf("HTTP %d", permErr.HTTPCode)
	case errors.As(err, &paramErr):
		return fmt.Sprintf("HTTP %d", paramErr.HTTPCode)
	case errors.As(err, &authErr):
		return fmt.Sprintf("HTTP %d", authErr.HTTPCode)
	case errors.As(err, &apiErr):
		return fmt.Sprintf("HTTP %d", apiErr.HTTPCode)
	// Ahead of the net.Error cases, because net/http's url.Error is one.
	case errors.As(err, &certErr):
		return "certificate could not be verified"
	case errors.Is(err, context.DeadlineExceeded), pveapierrors.IsTimeoutError(err),
		errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case pveapierrors.IsConnectionError(err), pveapierrors.IsSSLError(err), errors.As(err, &netErr):
		return "connection error"
	default:
		return "unclassified error"
	}
}
