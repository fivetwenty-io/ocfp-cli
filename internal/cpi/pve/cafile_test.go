package pve

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
)

// caServer is a Proxmox VE whose certificate only file vouches for.
func caServer(t *testing.T) (string, string) {
	t.Helper()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"version":"9.1","ticket":"t","port":"5900"}}`))
	}))
	t.Cleanup(server.Close)

	file := filepath.Join(t.TempDir(), "pve-ca.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	if err := os.WriteFile(file, cert, 0o600); err != nil {
		t.Fatal(err)
	}

	return server.URL, file
}

func TestTheProviderAndItsConsoleTrustTheCAFile(t *testing.T) {
	t.Parallel()

	url, file := caServer(t)
	missing := filepath.Join(t.TempDir(), "none.pem")

	for name, c := range map[string]struct {
		verify   bool
		file     string
		ok       bool
		unusable bool
	}{
		"the CA file":                     {true, file, true, false},
		"no CA file":                      {true, "", false, false},
		"a missing CA file":               {true, missing, false, true},
		"a missing CA file, not verified": {false, missing, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := &Client{config: &Config{Host: url, TokenID: "ocfp@pve!cpi", TokenSecret: "s", VerifySSL: c.verify, CAPath: c.file}}

			err := client.Authenticate(context.Background())
			if (err == nil) != c.ok || errors.Is(err, cafile.ErrUnusable) != c.unusable {
				t.Errorf("the provider: %v", err)
			}

			tlsConfig, err := client.consoleTLS()
			if err == nil {
				_, _, err = requestTermproxyTicket(context.Background(), url, "PVEAPIToken=x", "pve1", 100, tlsConfig)
			}

			if (err == nil) != c.ok || errors.Is(err, cafile.ErrUnusable) != c.unusable {
				t.Errorf("the console: %v", err)
			}
		})
	}
}

func TestParseConfigTakesTheCAFileOfTheBloc(t *testing.T) {
	t.Parallel()

	got, err := (&Client{}).parsePVEConfig(&config.Config{Provider: "pve", APIEndpoint: "https://pve.example.test:8006", VerifySSL: true, APICAFile: "/etc/pve-ca.pem"})
	if err != nil || got.CAPath != "/etc/pve-ca.pem" {
		t.Errorf("the config is %+v, %v", got, err)
	}
}
