package verify_test

import (
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/verify"
)

// Every form of api_endpoint the bloc config documents has to reach the same
// API address.
func TestAPIBase(t *testing.T) {
	t.Parallel()

	for endpoint, want := range map[string]string{
		"pve.example.test":                         "https://pve.example.test:8006/api2/json",
		"pve.example.test:8443":                    "https://pve.example.test:8443/api2/json",
		"https://pve.example.test":                 "https://pve.example.test:8006/api2/json",
		"https://pve.example.test:8006":            "https://pve.example.test:8006/api2/json",
		"https://pve.example.test:8006/":           "https://pve.example.test:8006/api2/json",
		"https://pve.example.test:8006/api2/json":  "https://pve.example.test:8006/api2/json",
		"https://pve.example.test:8006/api2/json/": "https://pve.example.test:8006/api2/json",
		"http://127.0.0.1:18006":                   "http://127.0.0.1:18006/api2/json",
		" https://[2001:db8::1]:8006 ":             "https://[2001:db8::1]:8006/api2/json",
		"https://[2001:db8::1]":                    "https://[2001:db8::1]:8006/api2/json",
	} {
		got, err := verify.APIBase(endpoint)
		if err != nil {
			t.Errorf("APIBase(%q): %v", endpoint, err)

			continue
		}

		if got != want {
			t.Errorf("APIBase(%q) = %q, want %q", endpoint, got, want)
		}
	}
}

func TestAPIBase_RefusesAnEndpointWithoutAHost(t *testing.T) {
	t.Parallel()

	for _, endpoint := range []string{"", "  ", "https://", "https://:8006", "ftp://pve.example.test"} {
		if got, err := verify.APIBase(endpoint); err == nil {
			t.Errorf("APIBase(%q) = %q, want an error", endpoint, got)
		}
	}
}
