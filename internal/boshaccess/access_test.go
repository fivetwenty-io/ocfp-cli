package boshaccess

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// The secrets of the fixture directors. A test that checks what is logged
// or printed looks for each one.
const (
	mgmtSecret = "sentinel-mgmt-secret-6c1f"
	ocfSecret  = "sentinel-ocf-secret-93ad"

	// testClientID is the fixture's client id, a value no key name holds.
	testClientID = "sentinel-client-5d0a"
)

// testCA returns a fresh self-signed CA certificate in PEM form.
func testCA(t *testing.T) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "bosh-access-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// fakeExodus answers each environment's exodus from memory and records
// whom it asked.
type fakeExodus struct {
	exodus map[string]map[string]any
	asked  []string
}

var errFakeUnread = errors.New("genesis failed")

func (f *fakeExodus) Exodus(_ context.Context, dir, env string) (map[string]any, error) {
	f.asked = append(f.asked, filepath.Base(dir)+"/"+env)

	e, ok := f.exodus[env]
	if !ok {
		return nil, errFakeUnread
	}

	return e, nil
}

// directorExodus is a complete exodus of a director whose client secret is
// secret.
func directorExodus(ca, ip, secret string) map[string]any {
	return map[string]any{
		"url":                       "https://" + ip + ":25555",
		"ca_cert":                   ca,
		"uaa_url":                   "https://" + ip + ":8443",
		"uaa_ca_cert":               ca,
		"bloc_worker_client_id":     testClientID,
		"bloc_worker_client_secret": secret,
		"admin_username":            "sentinel-admin-user-31c4",
		"admin_password":            "sentinel-admin-password-0b77",
		"kit_name":                  "bosh",
	}
}

// writeFile writes body to path under root, making its directories.
func writeFile(t *testing.T, root, path, body string) {
	t.Helper()

	full := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// envFile is an environment file that declares name.
func envFile(name string) string {
	return "---\nkit:\n  name: bosh\ngenesis:\n  env: " + name + "\n"
}

// labDeployments lays out a bosh repository with the directors lab-mgmt
// and lab-ocf, and a vault repository beside it.
func labDeployments(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	writeFile(t, root, "bosh/.genesis/config", "---\ndeployment_type: bosh\n")
	writeFile(t, root, "bosh/lab-mgmt.yml", envFile("lab-mgmt"))
	writeFile(t, root, "bosh/lab-ocf.yml", envFile("lab-ocf"))
	writeFile(t, root, "vault/.genesis/config", "---\ndeployment_type: vault\n")
	writeFile(t, root, "vault/lab-mgmt.yml", envFile("lab-mgmt"))

	return root
}

// labExodus is the fixture exodus of both lab directors.
func labExodus(t *testing.T) *fakeExodus {
	t.Helper()

	ca := testCA(t)

	return &fakeExodus{exodus: map[string]map[string]any{
		"lab-mgmt": directorExodus(ca, "10.0.0.6", mgmtSecret),
		"lab-ocf":  directorExodus(ca, "10.0.1.6", ocfSecret),
	}}
}

func TestReadAnswersEachDirectorsAccessInNameOrder(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	r := labExodus(t)

	got, err := Read(context.Background(), Options{DeploymentsDir: root, Reader: r})
	if err != nil {
		t.Fatal(err)
	}

	if len(got.Directors) != 2 {
		t.Fatalf("got %d directors, want 2", len(got.Directors))
	}

	m, o := got.Directors[0], got.Directors[1]
	if m.Name != "lab-mgmt" || o.Name != "lab-ocf" {
		t.Fatalf("directors are %s and %s, want lab-mgmt and lab-ocf", m.Name, o.Name)
	}

	if m.URL != "https://10.0.0.6:25555" || m.UAAURL != "https://10.0.0.6:8443" {
		t.Errorf("lab-mgmt answers the addresses %s and %s", m.URL, m.UAAURL)
	}

	if m.ClientID != testClientID || m.ClientSecret != mgmtSecret || o.ClientSecret != ocfSecret {
		t.Error("the directors do not answer their own read-only client")
	}

	if !strings.Contains(m.CACert, "BEGIN CERTIFICATE") || m.UAACACert != m.CACert {
		t.Error("lab-mgmt does not answer its CA certificates")
	}

	if !slices.Equal(r.asked, []string{"bosh/lab-mgmt", "bosh/lab-ocf"}) {
		t.Errorf("asked %v, want only the two directors of the bosh repository", r.asked)
	}
}

func TestReadAnswersNoDirectorAsAnEmptyList(t *testing.T) {
	t.Parallel()

	got, err := Read(context.Background(), Options{DeploymentsDir: t.TempDir(), Reader: &fakeExodus{}})
	if err != nil {
		t.Fatal(err)
	}

	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}

	if string(b) != `{"directors":[]}` {
		t.Errorf("an empty access record writes %s", b)
	}
}

func TestReadKeepsOnlyTheDirectorsKeepAllows(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	r := labExodus(t)

	got, err := Read(context.Background(), Options{
		DeploymentsDir: root,
		Reader:         r,
		Keep:           func(env string) bool { return env == "lab-ocf" },
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(got.Directors) != 1 || got.Directors[0].Name != "lab-ocf" {
		t.Errorf("directors = %v, want lab-ocf alone", got)
	}

	if !slices.Equal(r.asked, []string{"bosh/lab-ocf"}) {
		t.Errorf("asked %v, want lab-ocf alone", r.asked)
	}
}

func TestReadLeavesOutAPendingDirectorUnasked(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	r := labExodus(t)
	delete(r.exodus, "lab-mgmt")

	got, err := Read(context.Background(), Options{
		DeploymentsDir: root,
		Reader:         r,
		Pending:        func(_, env string) bool { return env == "lab-mgmt" },
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(got.Directors) != 1 || got.Directors[0].Name != "lab-ocf" {
		t.Errorf("directors = %v, want lab-ocf alone", got)
	}

	if slices.Contains(r.asked, "bosh/lab-mgmt") {
		t.Error("Read asked the pending director")
	}
}

func TestReadFailsWhenAnExodusCannotBeRead(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	r := labExodus(t)
	delete(r.exodus, "lab-ocf")

	got, err := Read(context.Background(), Options{DeploymentsDir: root, Reader: r})
	if !errors.Is(err, ErrUnread) {
		t.Fatalf("err = %v, want ErrUnread", err)
	}

	if got.Directors != nil {
		t.Error("a failed read answers directors")
	}

	if !strings.Contains(err.Error(), "lab-ocf") || strings.Contains(err.Error(), "lab-mgmt") {
		t.Errorf("the error %q does not name lab-ocf alone", err)
	}

	if _, ok := progress.AsRefusal(err); ok {
		t.Error("an exodus that cannot be read is a refusal")
	}
}

func TestReadFailsWhenTheDeploymentsCannotBeListed(t *testing.T) {
	t.Parallel()

	_, err := Read(context.Background(), Options{DeploymentsDir: filepath.Join(t.TempDir(), "absent"), Reader: &fakeExodus{}})
	if err == nil {
		t.Fatal("Read listed a deployments directory that is absent")
	}
}

// TestReadRefusesADirectorWithoutItsClient checks each key the access
// record needs: a director whose exodus lacks it, or holds a value that
// cannot be used, is refused with the code, and the refusal names the
// director and the key and none of the values.
func TestReadRefusesADirectorWithoutItsClient(t *testing.T) {
	t.Parallel()

	ca := testCA(t)
	keyPEM := "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIA==\n-----END EC PRIVATE KEY-----\n"

	cases := []struct {
		name  string
		key   string
		value any
	}{
		{"no url", KeyURL, nil},
		{"an http url", KeyURL, "http://10.0.1.6:25555"},
		{"a url with a user", KeyURL, "https://admin:" + ocfSecret + "@10.0.1.6:25555"},
		{"a url with a query", KeyURL, "https://10.0.1.6:25555/?token=" + ocfSecret},
		{"no ca", KeyCACert, nil},
		{"a ca that is a key", KeyCACert, keyPEM},
		{"a ca with a key beside it", KeyCACert, ca + keyPEM},
		{"a ca that is not pem", KeyCACert, ocfSecret},
		{"no uaa url", KeyUAAURL, nil},
		{"an empty uaa url", KeyUAAURL, ""},
		{"no uaa ca", KeyUAACACert, nil},
		{"no client id", KeyClientID, nil},
		{"a client id with a space", KeyClientID, "bloc worker"},
		{"no client secret", KeyClientSecret, nil},
		{"an empty client secret", KeyClientSecret, ""},
		{"a client secret that is a number", KeyClientSecret, json.Number("42")},
		{"a client secret with a newline", KeyClientSecret, ocfSecret + "\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := labDeployments(t)
			r := &fakeExodus{exodus: map[string]map[string]any{
				"lab-mgmt": directorExodus(ca, "10.0.0.6", mgmtSecret),
				"lab-ocf":  directorExodus(ca, "10.0.1.6", ocfSecret),
			}}

			if tc.value == nil {
				delete(r.exodus["lab-ocf"], tc.key)
			} else {
				r.exodus["lab-ocf"][tc.key] = tc.value
			}

			got, err := Read(context.Background(), Options{DeploymentsDir: root, Reader: r})
			if !errors.Is(err, ErrMissing) {
				t.Fatalf("err = %v, want ErrMissing", err)
			}

			if got.Directors != nil {
				t.Error("a refused read answers directors")
			}

			ref, ok := progress.AsRefusal(err)
			if !ok || ref.Code != CodeAccessMissing {
				t.Fatalf("the refusal is %v, want the code %s", err, CodeAccessMissing)
			}

			var missing *MissingError
			if !errors.As(err, &missing) || len(missing.Directors) != 1 {
				t.Fatalf("err = %v, want a MissingError naming one director", err)
			}

			d := missing.Directors[0]
			if d.Name != "lab-ocf" || !slices.Equal(d.Keys, []string{tc.key}) {
				t.Errorf("the refusal names %s %v, want lab-ocf %s", d.Name, d.Keys, tc.key)
			}

			msg := err.Error()
			if !strings.HasPrefix(msg, string(CodeAccessMissing)+": ") || !strings.Contains(msg, tc.key) {
				t.Errorf("the message %q does not carry the code and the key", msg)
			}

			for _, v := range []string{ocfSecret, mgmtSecret, "10.0.1.6", "BEGIN"} {
				if strings.Contains(msg, v) {
					t.Errorf("the message %q holds a value", msg)
				}
			}
		})
	}
}

func TestReadRefusalNamesEveryDirectorAndKey(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	r := labExodus(t)
	delete(r.exodus["lab-mgmt"], KeyClientSecret)
	delete(r.exodus["lab-mgmt"], KeyClientID)
	delete(r.exodus["lab-ocf"], KeyUAAURL)

	_, err := Read(context.Background(), Options{DeploymentsDir: root, Reader: r})

	var missing *MissingError
	if !errors.As(err, &missing) {
		t.Fatalf("err = %v, want a MissingError", err)
	}

	want := []DirectorKeys{
		{Name: "lab-mgmt", Keys: []string{KeyClientID, KeyClientSecret}},
		{Name: "lab-ocf", Keys: []string{KeyUAAURL}},
	}

	if len(missing.Directors) != len(want) {
		t.Fatalf("the refusal names %v, want %v", missing.Directors, want)
	}

	for i := range want {
		if missing.Directors[i].Name != want[i].Name || !slices.Equal(missing.Directors[i].Keys, want[i].Keys) {
			t.Errorf("the refusal names %v, want %v", missing.Directors[i], want[i])
		}
	}
}

func TestReadPrefersAnUnreadExodusOverAMissingKey(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	r := labExodus(t)
	delete(r.exodus["lab-mgmt"], KeyClientSecret)
	delete(r.exodus, "lab-ocf")

	_, err := Read(context.Background(), Options{DeploymentsDir: root, Reader: r})
	if !errors.Is(err, ErrUnread) || errors.Is(err, ErrMissing) {
		t.Fatalf("err = %v, want ErrUnread alone", err)
	}
}

// TestNoValueReachesTheLogOrAFormat checks that what Read logs names the
// directors and keys and holds no value of any director's exodus, and that
// formatting or logging a director or a record shows no credential.
func TestNoValueReachesTheLogOrAFormat(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	r := labExodus(t)
	values := exodusValues(r)

	core, logs := observer.New(zapcore.DebugLevel)

	got, err := Read(context.Background(), Options{DeploymentsDir: root, Reader: r, Log: zap.New(core).Sugar()})
	if err != nil {
		t.Fatal(err)
	}

	if logs.Len() == 0 {
		t.Fatal("Read logged nothing, so the check below would prove nothing")
	}

	// Log the record and a director the way a careless caller would.
	log := zap.New(core).Sugar()
	log.Infow("access", "record", got, "director", got.Directors[0])
	log.Infof("access %v %+v %#v", got, got.Directors[0], got.Directors[0])

	for _, e := range logs.All() {
		text := e.Message
		for k, v := range e.ContextMap() {
			text += " " + k + "=" + fmt.Sprint(v)
		}

		for _, v := range values {
			if strings.Contains(text, v) {
				t.Errorf("a log entry holds an exodus value: %q", e.Message)
			}
		}
	}

	formatted := fmt.Sprintf("%v %+v %#v %s %v %+v %#v", got, got, got, got.Directors[0], got.Directors[0], got.Directors[0], got.Directors[0])
	for _, v := range []string{mgmtSecret, ocfSecret, "BEGIN CERTIFICATE"} {
		if strings.Contains(formatted, v) {
			t.Errorf("formatting the record shows %q", v)
		}
	}

	if !strings.Contains(formatted, "lab-mgmt") {
		t.Error("formatting the record does not name its directors")
	}

	// The refusal path logs too, and it holds no value either.
	delete(r.exodus["lab-ocf"], KeyClientSecret)

	_, err = Read(context.Background(), Options{DeploymentsDir: root, Reader: r, Log: zap.New(core).Sugar()})
	if !errors.Is(err, ErrMissing) {
		t.Fatalf("err = %v, want ErrMissing", err)
	}

	for _, e := range logs.All() {
		for _, v := range values {
			if strings.Contains(e.Message, v) || strings.Contains(fmt.Sprint(e.ContextMap()), v) {
				t.Errorf("a log entry of the refusal holds an exodus value: %q", e.Message)
			}
		}
	}
}

// exodusValues lists every string value of r's exodus that is not a plain
// word, such as a kit's name, which a log may name as a key.
func exodusValues(r *fakeExodus) []string {
	var out []string

	for _, e := range r.exodus {
		for k, v := range e {
			s, ok := v.(string)
			if !ok || k == "kit_name" {
				continue
			}

			out = append(out, s)
		}
	}

	return out
}
