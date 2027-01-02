package cafile

import (
	"crypto/tls"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const keyBytes = "bm90LWEta2V5LWJ1dC1uZXZlci1wcmludGVk"

func write(t *testing.T, content string) string {
	t.Helper()

	file := filepath.Join(t.TempDir(), "pve-ca.pem")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return file
}

// certificate is the PEM form of the certificate that server shows.
func certificate(server *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
}

func TestPoolTrustsWhatTheFileHoldsAndNothingElse(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()

	file := write(t, "a comment above\n"+certificate(server))

	pool, err := Pool(file)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}

	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("a server that the file vouches for: %v", err)
	}

	_ = resp.Body.Close()

	if got := len(pool.Subjects()); got != 1 { //nolint:staticcheck // the pool isn't the system's
		t.Errorf("the pool holds %d certificates, want only the file's own", got)
	}
}

func TestPoolRefusesAFileItCantUse(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()

	good := certificate(server)
	key := "-----BEGIN PRIVATE KEY-----\n" + keyBytes + "\n-----END PRIVATE KEY-----\n"

	unreadable := write(t, good)
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct{ file, why string }{
		"missing":             {filepath.Join(t.TempDir(), "none.pem"), "doesn't exist"},
		"relative":            {"pve-ca.pem", "isn't absolute"},
		"a folder":            {t.TempDir(), "isn't a regular file"},
		"empty":               {write(t, ""), "is empty"},
		"no certificate":      {write(t, "not a certificate\n"), "holds no certificate"},
		"a broken one":        {write(t, good+"-----BEGIN CERTIFICATE-----\n"+keyBytes+"\n-----END CERTIFICATE-----\n"), "can't be read"},
		"a private key":       {write(t, good+key), "private key"},
		"a key that is cut":   {write(t, good+"-----BEGIN RSA PRIVATE KEY-----\n"+keyBytes), "private key"},
		"larger than allowed": {write(t, good+strings.Repeat("#", maxSize)), "too large"},
		"unreadable":          {unreadable, "can't be read"},
	} {
		if name == "unreadable" && os.Geteuid() == 0 {
			continue
		}

		err := Check(c.file)
		if !errors.Is(err, ErrUnusable) || !strings.Contains(err.Error(), c.why) || !strings.Contains(err.Error(), c.file) {
			t.Errorf("%s: the error is %v, want one that says %q and names the file", name, err, c.why)
		}

		if err != nil && strings.Contains(err.Error(), keyBytes) {
			t.Errorf("%s: the error repeats the file", name)
		}
	}
}

func TestNoFileMeansTheSystemsRoots(t *testing.T) {
	t.Parallel()

	if pool, err := Pool(""); pool != nil || err != nil {
		t.Errorf("Pool of no file = %v, %v", pool, err)
	}

	if got := Path(false, "/etc/pve-ca.pem"); got != "" {
		t.Errorf("without verifying, the file is %q, want none", got)
	}

	if got := Path(true, "/etc/pve-ca.pem"); got != "/etc/pve-ca.pem" {
		t.Errorf("with verifying, the file is %q", got)
	}
}
