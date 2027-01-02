package commands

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

func TestBootstrapTellsTheProviderOfTheCAFile(t *testing.T) {
	t.Parallel()

	got := map[string]interface{}{}
	addPVEProviderConfig(got, &config.Config{VerifySSL: true, APICAFile: "/etc/pve-ca.pem"})

	if got["ca_path"] != "/etc/pve-ca.pem" {
		t.Errorf("ca_path is %v", got["ca_path"])
	}

	got = map[string]interface{}{}
	addPVEProviderConfig(got, &config.Config{VerifySSL: true})

	if _, ok := got["ca_path"]; ok {
		t.Errorf("without the key, ca_path is set to %v", got["ca_path"])
	}
}

func TestTheTeardownCheckTrustsTheCAFile(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"node":"pve1","status":"online"}]}`))
	}))
	defer server.Close()

	file := filepath.Join(t.TempDir(), "pve-ca.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	if err := os.WriteFile(file, cert, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Name: "lab", Provider: "pve", Region: "pve1", APIEndpoint: server.URL,
		AuthToken: "ocfp@pve!check", TokenSecret: "s", VerifySSL: true,
	}

	if _, err := pveOnlineNodes(context.Background(), cfg); err == nil {
		t.Error("without the file, the certificate was accepted")
	}

	cfg.APICAFile = file
	if nodes, err := pveOnlineNodes(context.Background(), cfg); err != nil || len(nodes) != 1 {
		t.Errorf("with the file: %v, %v", nodes, err)
	}

	cfg.APICAFile = "pve-ca.pem"
	if _, err := pveOnlineNodes(context.Background(), cfg); !errors.Is(err, cafile.ErrUnusable) {
		t.Errorf("with a relative path: %v", err)
	}
}
