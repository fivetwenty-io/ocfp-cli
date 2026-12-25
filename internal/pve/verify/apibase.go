package verify

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

const (
	apiPath     = "/api2/json"
	defaultPort = "8006"
)

// ErrEndpoint reports an api_endpoint that names no Proxmox host. It leaves
// the endpoint's text out, since an operator can write credentials into it.
var ErrEndpoint = errors.New(`api_endpoint isn't a Proxmox address, such as "pve.example.com" or "https://pve.example.com:8006"`)

// APIBase turns a bloc's api_endpoint into the base URL a PVEVerifier needs.
// It accepts the forms the Proxmox provider accepts, which are a bare host, a
// host and port, or a URL. The scheme defaults to https and the port to 8006,
// and any path in the endpoint gives way to /api2/json.
func APIBase(endpoint string) (string, error) {
	endpoint = strings.TrimSpace(endpoint)
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}

	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", ErrEndpoint
	}

	port := parsed.Port()
	if port == "" {
		port = defaultPort
	}

	base := url.URL{Scheme: parsed.Scheme, Host: net.JoinHostPort(parsed.Hostname(), port), Path: apiPath}

	return base.String(), nil
}
