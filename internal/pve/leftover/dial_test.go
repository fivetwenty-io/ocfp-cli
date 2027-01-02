package leftover

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pveapierrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
)

const dialSecret = "s3cr3t-token-value-never-printed"

func TestDialBuildsAClientFromATokenOrAPassword(t *testing.T) {
	for name, cfg := range map[string]*config.Config{
		"token":    {Provider: "pve", APIEndpoint: "https://pve.example.test:8006", AuthToken: "ocfp@pve!check", TokenSecret: dialSecret},
		"password": {Provider: "pve", APIEndpoint: "pve.example.test", Username: "ocfp", Password: dialSecret, VerifySSL: true},
	} {
		t.Run(name, func(t *testing.T) {
			g, err := Dial(cfg)
			if err != nil || g == nil {
				t.Fatalf("Dial = %v, %v", g, err)
			}
		})
	}
}

func TestDialRefusesAConfigThatCannotReachProxmox(t *testing.T) {
	for name, cfg := range map[string]*config.Config{
		"nil":          nil,
		"not pve":      {Provider: "aws", APIEndpoint: "pve.example.test", AuthToken: "a", TokenSecret: dialSecret},
		"no endpoint":  {Provider: "pve", AuthToken: "a", TokenSecret: dialSecret},
		"no auth":      {Provider: "pve", APIEndpoint: "pve.example.test"},
		"token no key": {Provider: "pve", APIEndpoint: "pve.example.test", AuthToken: "a"},
		"both":         {Provider: "pve", APIEndpoint: "pve.example.test", AuthToken: "a", TokenSecret: dialSecret, Username: "u", Password: dialSecret},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Dial(cfg)
			if !errors.Is(err, ErrConfig) {
				t.Fatalf("err = %v, want ErrConfig", err)
			}

			if strings.Contains(err.Error(), dialSecret) {
				t.Fatalf("the error repeats a secret: %v", err)
			}
		})
	}
}

func TestDialTrustsTheCAFileThatTheConfigNames(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"version":"9.1"}}`))
	}))
	defer server.Close()

	file := filepath.Join(t.TempDir(), "pve-ca.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	if err := os.WriteFile(file, cert, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{Provider: "pve", APIEndpoint: server.URL, AuthToken: "ocfp@pve!check", TokenSecret: dialSecret, VerifySSL: true}
	read := func(cfg config.Config) error {
		g, err := Dial(&cfg)
		if err != nil {
			return err
		}

		_, err = g.GetCtx(context.Background(), "/version", nil)

		return err //nolint:wrapcheck // a test
	}

	if err := read(cfg); err == nil || Describe(err) != "certificate could not be verified" {
		t.Errorf("without the file: %v", err)
	}

	cfg.APICAFile = file
	if err := read(cfg); err != nil {
		t.Errorf("with the file: %v", err)
	}

	// Another CA took the place of the first, so the next client refuses the
	// server that the first one vouched for.
	if err := os.WriteFile(file, otherCA(t), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := read(cfg); err == nil || Describe(err) != "certificate could not be verified" {
		t.Errorf("with another CA in the file: %v", err)
	}

	cfg.APICAFile = filepath.Join(t.TempDir(), "none.pem")

	_, err := Dial(&cfg)
	if !errors.Is(err, ErrConfig) || !errors.Is(err, cafile.ErrUnusable) {
		t.Errorf("with a file that is missing: %v", err)
	}

	// Without verifying, the file counts for nothing, not even a missing one.
	cfg.VerifySSL = false
	if err := read(cfg); err != nil {
		t.Errorf("without verifying: %v", err)
	}
}

// otherCA is a certificate that no server here has.
func otherCA(t *testing.T) []byte {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another CA"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestSplitEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"https://pve.example.test:8006/api2/json": "pve.example.test 8006 https",
		"http://10.0.0.5":                         "10.0.0.5 0 http",
		"10.0.0.5:8443":                           "10.0.0.5 8443 ",
		"pve.example.test":                        "pve.example.test 0 ",
		"  ":                                      " 0 ",
	} {
		h, p, s := splitEndpoint(in)
		if got := fmt.Sprintf("%s %d %s", h, p, s); got != want {
			t.Errorf("splitEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDescribeNamesOnlyTheClassOfAFailure(t *testing.T) {
	api := pveapierrors.APIError{Message: dialSecret, HTTPCode: 500}

	for want, err := range map[string]error{
		"HTTP 403": &pveapierrors.PermissionError{APIError: pveapierrors.APIError{Message: dialSecret, HTTPCode: 403}},
		"HTTP 401": &pveapierrors.AuthenticationError{APIError: pveapierrors.APIError{Message: dialSecret, HTTPCode: 401}},
		"HTTP 500": fmt.Errorf("wrapped: %w", &api),
		"timeout":  fmt.Errorf("%s: %w", dialSecret, context.DeadlineExceeded),
		"canceled": context.Canceled,
		// net/http gives it inside a url.Error, which is also a net.Error.
		"certificate could not be verified": &url.Error{Op: "Get", URL: dialSecret, Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}},
		"unclassified error":                errors.New(dialSecret), //nolint:err113 // a test error
	} {
		if got := Describe(err); got != want {
			t.Errorf("Describe(%T) = %q, want %q", err, got, want)
		}
	}
}
