package pvepool

import (
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
)

func TestDialTrustsTheCAFile(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"version":"9.1"}}`))
	}))
	defer server.Close()

	file := filepath.Join(t.TempDir(), "pve-ca.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	if err := os.WriteFile(file, cert, 0o600); err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	conn := Conn{Host: u.Hostname(), Port: port, VerifySSL: true, APIToken: "ocfp@pve!check=s"}

	read := func(c Conn) error {
		client, err := Dial(c)
		if err != nil {
			return err
		}

		_, err = client.GetCtx(t.Context(), "/version", nil)

		return err //nolint:wrapcheck // a test
	}

	if err := read(conn); err == nil {
		t.Error("without the file, the certificate was accepted")
	}

	conn.CAFile = file
	if err := read(conn); err != nil {
		t.Errorf("with the file: %v", err)
	}

	if conn.Redacted().CAFile != file {
		t.Error("the redacted form drops the file")
	}

	conn.CAFile = "pve-ca.pem"
	if err := read(conn); !errors.Is(err, cafile.ErrUnusable) {
		t.Errorf("with a relative path: %v", err)
	}

	conn.VerifySSL = false
	if err := read(conn); err != nil {
		t.Errorf("without verifying: %v", err)
	}
}
