package vaultinspect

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
	"net"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/vault/api"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// sentinel is part of every secret value of the fixture vault.
const sentinel = "fixture-value-b7e1"

var now = time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)

// fakeVault is a vault in memory. A path in fail fails to read with that
// error, and one in failList fails to list. It records the paths asked.
type fakeVault struct {
	data     map[string]map[string]any
	fail     map[string]error
	failList map[string]error
	asked    []string
}

func (f *fakeVault) GetAll(p string) (map[string]any, error) {
	f.asked = append(f.asked, p)

	if err := f.fail[p]; err != nil {
		return nil, err
	}

	d, ok := f.data[p]
	if !ok {
		return nil, vault.ErrNoSecretFoundAtPath(p)
	}

	return d, nil
}

func (f *fakeVault) List(p string) ([]string, error) {
	f.asked = append(f.asked, p)

	if err := f.failList[p]; err != nil {
		return nil, err
	}

	var out []string

	for k := range f.data {
		rest, ok := strings.CutPrefix(k, p+"/")
		if !ok {
			continue
		}

		if head, _, deeper := strings.Cut(rest, "/"); deeper {
			rest = head + "/"
		}

		if !slices.Contains(out, rest) {
			out = append(out, rest)
		}
	}

	return out, nil
}

func (f *fakeVault) Version(p string) (vault.SecretVersion, error) {
	f.asked = append(f.asked, p)

	return vault.SecretVersion{Number: 4, UpdatedAt: now}, nil
}

// issued is a certificate and its key, each as PEM.
type issued struct {
	cert, key string
	parsed    *x509.Certificate
	signer    *ecdsa.PrivateKey
}

// issue makes a certificate named cn that ends at notAfter, signed by
// parent, or by itself when parent is nil.
func issue(t *testing.T, cn string, notAfter time.Time, parent *issued) issued {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(255),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             now.AddDate(-1, 0, 0),
		NotAfter:              notAfter,
		DNSNames:              []string{cn + ".example.com"},
		IPAddresses:           []net.IP{net.ParseIP("10.0.0.6")},
		BasicConstraintsValid: true,
		IsCA:                  parent == nil,
	}

	signCert, signKey := tmpl, key
	if parent != nil {
		signCert, signKey = parent.parsed, parent.signer
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, signCert, &key.PublicKey, signKey)
	if err != nil {
		t.Fatal(err)
	}

	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	return issued{
		cert:   string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		key:    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})),
		parsed: parsed,
		signer: key,
	}
}

// labVault is the vault of the bloc lab, with paths of other blocs and of
// the kits beside the bloc's own.
func labVault(t *testing.T) (*fakeVault, issued, issued) {
	t.Helper()

	ca := issue(t, "lab-ca", now.AddDate(5, 0, 0), nil)
	leaf := issue(t, "director", now.AddDate(0, 0, 10), &ca)
	kit := issue(t, "kit", now.AddDate(1, 0, 0), &ca)
	other := issue(t, "other", now.AddDate(1, 0, 0), nil)

	return &fakeVault{
		fail:     map[string]error{},
		failList: map[string]error{},
		data: map[string]map[string]any{
			"secret/config/lab/cpi/pve":         {"token": sentinel, "node": sentinel, "ca": ca.cert},
			"secret/config/lab/mgmt":            {"password": sentinel},
			"secret/config/lab/mgmt/fqdns":      {"shield": sentinel},
			"secret/config/labx/cpi":            {"token": sentinel, "cert": other.cert},
			"secret/ocfp/lab/ca":                {"certificate": ca.cert, "key": ca.key},
			"secret/ocfp/lab/artifacts":         {"key": sentinel, "cert": other.cert},
			"secret/exodus/lab-mgmt/bosh":       {"admin_password": sentinel, "ca_cert": ca.cert, "chain": leaf.cert + leaf.key + ca.cert},
			"secret/exodus/lab-dbell-mgmt/bosh": {"admin_password": sentinel, "ca_cert": other.cert},
			"secret/lab/mgmt/bosh/ssl":          {"key": kit.key, "certificate": kit.cert},
			"secret/lab/ocf/dbell/cf/admin":     {"password": sentinel},
			"secret/lab/dbell/mgmt/bosh/ssl":    {"key": other.key, "certificate": other.cert},

			"secret/lab/mgmt/openbao/vault/seal/keys":    {"key1": sentinel, "cert": other.cert},
			"secret/lab/mgmt/openbao/vault/seal/handoff": {"share1": sentinel},
			"secret/lab/mgmt/openbao/ca":                 {"key": sentinel},
		},
	}, ca, leaf
}

func denied() error { return fmt.Errorf("list: %w", &api.ResponseError{StatusCode: 403}) }
func sealed() error { return fmt.Errorf("read: %w", &api.ResponseError{StatusCode: 503}) }
func offline() error {
	return &url.Error{Op: "Get", URL: "https://10.0.0.9", Err: &net.OpError{Op: "dial", Err: errors.New(sentinel)}}
}

// assertNoValue fails when b holds a value of the fixture vault.
func assertNoValue(t *testing.T, v any) {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range []string{sentinel, "PRIVATE KEY", "BEGIN"} {
		if strings.Contains(string(b)+fmt.Sprintf("%+v", v), s) {
			t.Errorf("the answer holds %q", s)
		}
	}
}

func TestCertificatesListsTheBlocsOwn(t *testing.T) {
	t.Parallel()

	v, ca, leaf := labVault(t)

	got, err := Certificates(context.Background(), v, "lab", now)
	if err != nil {
		t.Fatal(err)
	}

	assertNoValue(t, got)

	if len(got.Certificates) != 3 || len(got.Unread) != 0 || got.Truncated {
		t.Fatalf("the report is %+v, want the leaf, the kit's, and the CA", got)
	}

	first, kit, second := got.Certificates[0], got.Certificates[1], got.Certificates[2]

	if kit.Subject != "CN=kit" || !slices.Equal(kit.Locations, []Location{{Path: "secret/lab/mgmt/bosh/ssl", Key: "certificate", Env: "lab-mgmt", Kit: "bosh"}}) {
		t.Errorf("the kit's certificate is %+v", kit)
	}

	if first.Subject != "CN=director" || first.Issuer != "CN=lab-ca" || first.Serial != "ff" || first.CA || first.SelfSigned ||
		first.Key != "ECDSA P-256" || first.NotAfter != leaf.parsed.NotAfter.UTC().Format(time.RFC3339) ||
		!slices.Equal(first.Names, []string{"director.example.com", "10.0.0.6"}) ||
		!slices.Equal(first.Locations, []Location{{Path: "secret/exodus/lab-mgmt/bosh", Key: "chain", Env: "lab-mgmt", Kit: "bosh"}}) {
		t.Errorf("the leaf is %+v", first)
	}

	want := []Location{
		{Path: "secret/config/lab/cpi/pve", Key: "ca"},
		{Path: "secret/exodus/lab-mgmt/bosh", Key: "ca_cert", Env: "lab-mgmt", Kit: "bosh"},
		{Path: "secret/exodus/lab-mgmt/bosh", Key: "chain", Env: "lab-mgmt", Kit: "bosh", Chain: true},
		{Path: "secret/ocfp/lab/ca", Key: "certificate"},
	}

	if second.Subject != ca.parsed.Subject.String() || !second.CA || !second.SelfSigned || !slices.Equal(second.Locations, want) {
		t.Errorf("the CA is %+v, want it at %v", second, want)
	}
}

// A kit's path has slashes for the dashes of its environment, so only the
// exodus of what is deployed says where the environment ends.
func TestCertificatesNamesTheDeploymentOfEachPlace(t *testing.T) {
	t.Parallel()

	c := issue(t, "kit", now.AddDate(1, 0, 0), nil)
	holds := map[string]any{"certificate": c.cert}
	exodus := map[string]any{"version": sentinel}

	v := &fakeVault{data: map[string]map[string]any{
		"secret/lab/ocf/dbell/cf/ssl":   holds,
		"secret/lab/ocf/cf/ssl":         holds,
		"secret/lab/ocf/both/cf/ssl":    holds,
		"secret/lab/ocf/new/shield/ssl": holds,

		"secret/exodus/lab-ocf-dbell/cf": exodus,
		"secret/exodus/lab-ocf/cf":       exodus,
		"secret/exodus/lab-ocf/both":     exodus,
		"secret/exodus/lab-ocf-both/cf":  exodus,
	}}

	got, err := Certificates(context.Background(), v, "lab", now)
	if err != nil || len(got.Certificates) != 1 {
		t.Fatalf("the report is %+v, %v", got, err)
	}

	want := []Location{
		{Path: "secret/lab/ocf/both/cf/ssl", Key: "certificate"},
		{Path: "secret/lab/ocf/cf/ssl", Key: "certificate", Env: "lab-ocf", Kit: "cf"},
		{Path: "secret/lab/ocf/dbell/cf/ssl", Key: "certificate", Env: "lab-ocf-dbell", Kit: "cf"},
		{Path: "secret/lab/ocf/new/shield/ssl", Key: "certificate"},
	}
	if !slices.Equal(got.Certificates[0].Locations, want) {
		t.Errorf("the places are %+v, want %+v", got.Certificates[0].Locations, want)
	}
}

// SignedBy goes by the signature and not by the name, and of two
// certificates of one CA key it names the one that ends last.
func TestCertificatesNamesTheCAThatSigned(t *testing.T) {
	t.Parallel()

	ca := issue(t, "lab-ca", now.AddDate(5, 0, 0), nil)
	namesake := issue(t, "lab-ca", now.AddDate(6, 0, 0), nil)
	absent := issue(t, "gone-ca", now.AddDate(5, 0, 0), nil)
	leaf := issue(t, "leaf", now.AddDate(1, 0, 0), &ca)
	orphan := issue(t, "orphan", now.AddDate(2, 0, 0), &absent)
	notCA := issue(t, "child", now.AddDate(3, 0, 0), &leaf)

	longer := *ca.parsed
	longer.NotAfter = now.AddDate(9, 0, 0)

	der, err := x509.CreateCertificate(rand.Reader, &longer, &longer, &ca.signer.PublicKey, ca.signer)
	if err != nil {
		t.Fatal(err)
	}

	renewed := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	v := &fakeVault{data: map[string]map[string]any{"secret/config/lab/x": {
		"a": ca.cert, "b": namesake.cert, "c": leaf.cert, "d": orphan.cert, "e": notCA.cert, "f": renewed,
	}}}

	got, err := Certificates(context.Background(), v, "lab", now)
	if err != nil || len(got.Certificates) != 6 {
		t.Fatalf("the report is %+v, %v", got, err)
	}

	last := got.Certificates[5]

	for _, c := range got.Certificates {
		want := ""
		if c.Subject == "CN=leaf" {
			want = last.Fingerprint
		}

		if c.SignedBy != want {
			t.Errorf("%s until %s is signed by %q, want %q", c.Subject, c.NotAfter, c.SignedBy, want)
		}
	}
}

// Neither read asks the vault for anything but the bloc's config tree, its
// CA, and the exodus and kit secrets of its own environments. Neither asks
// for the unseal keys, which a vault kit keeps among its secrets.
func TestReadsStayInsideTheBlocsPaths(t *testing.T) {
	t.Parallel()

	v, _, _ := labVault(t)

	if _, err := Certificates(context.Background(), v, "lab", now); err != nil {
		t.Fatal(err)
	}

	if _, err := Tree(context.Background(), v, "lab", ""); err != nil {
		t.Fatal(err)
	}

	for _, p := range v.asked {
		if p != "secret/exodus" && !own("lab", p) || strings.Contains(p, "seal") {
			t.Errorf("asked for %s", p)
		}
	}

	v.asked = nil

	for path, code := range map[string]Code{
		"secret/config/labx/cpi":         CodePathOutside,
		"secret/ocfp/lab/artifacts":      CodePathOutside,
		"secret/ocfp/lab":                CodePathOutside,
		"secret/lab":                     CodePathOutside,
		"secret/lab/mgmtx":               CodePathOutside,
		"secret/lab/dbell/mgmt/bosh/ssl": CodePathOutside,

		"secret/lab/mgmt/openbao/vault/seal":         CodePathOutside,
		"secret/lab/mgmt/openbao/vault/seal/keys":    CodePathOutside,
		"secret/lab/mgmt/openbao/vault/seal/handoff": CodePathOutside,

		"secret/exodus":                     CodePathOutside,
		"secret/exodus/lab-dbell-mgmt/bosh": CodePathOutside,
		"sys/mounts":                        CodePathOutside,
		"secret/config/lab/../labx/cpi":     CodePathInvalid,
		"secret/config/lab//cpi":            CodePathInvalid,
		"secret/config/lab/":                CodePathInvalid,
		"/secret/config/lab":                CodePathInvalid,
		"secret/config/lab?x=1":             CodePathInvalid,
		"secret/config/lab/%2e%2e":          CodePathInvalid,
		"secret/config/lab/a\nb":            CodePathInvalid,
	} {
		var e *Error
		if _, err := Tree(context.Background(), v, "lab", path); !errors.As(err, &e) || e.Code != code {
			t.Errorf("%q: err = %v, want %s", path, err, code)
		}
	}

	if len(v.asked) != 0 {
		t.Errorf("a refused path asked the vault for %v", v.asked)
	}
}

func TestTreeListsNamesOnly(t *testing.T) {
	t.Parallel()

	v, _, _ := labVault(t)

	cases := map[string]Listing{
		"": {
			Folders: []string{"secret/config/lab", "secret/exodus/lab-mgmt", "secret/lab/mgmt", "secret/lab/ocf"},
			Secrets: []string{"secret/ocfp/lab/ca"}, Keys: []string{},
		},
		"secret/config/lab": {
			Path: "secret/config/lab", Folders: []string{"secret/config/lab/cpi", "secret/config/lab/mgmt"},
			Secrets: []string{"secret/config/lab/mgmt"}, Keys: []string{},
		},
		"secret/config/lab/mgmt": {
			Path: "secret/config/lab/mgmt", Folders: []string{}, Secrets: []string{"secret/config/lab/mgmt/fqdns"},
			Keys: []string{"password"}, Version: 4, UpdatedAt: "2026-12-24T00:00:00Z",
		},
		"secret/lab/mgmt/bosh/ssl": {
			Path: "secret/lab/mgmt/bosh/ssl", Folders: []string{}, Secrets: []string{},
			Keys: []string{"certificate", "key"}, Version: 4, UpdatedAt: "2026-12-24T00:00:00Z",
		},
		"secret/lab/mgmt/openbao/vault": {
			Path: "secret/lab/mgmt/openbao/vault", Folders: []string{}, Secrets: []string{}, Keys: []string{},
		},
		"secret/ocfp/lab/ca": {
			Path: "secret/ocfp/lab/ca", Folders: []string{}, Secrets: []string{},
			Keys: []string{"certificate", "key"}, Version: 4, UpdatedAt: "2026-12-24T00:00:00Z",
		},
	}

	for path, want := range cases {
		got, err := Tree(context.Background(), v, "lab", path)
		if err != nil {
			t.Errorf("%q: %v", path, err)

			continue
		}

		assertNoValue(t, got)

		if a, b := fmt.Sprintf("%+v", got), fmt.Sprintf("%+v", want); a != b {
			t.Errorf("%q is\n%s\nwant\n%s", path, a, b)
		}
	}

	var e *Error
	if _, err := Tree(context.Background(), v, "lab", "secret/config/lab/none"); !errors.As(err, &e) || e.Code != CodePathUnknown {
		t.Errorf("a path that holds nothing: %v", err)
	}
}

// A token that may not read the kits' secrets still gets the rest, and is
// told which path it was refused.
func TestReadsGoOnPastADeniedRoot(t *testing.T) {
	t.Parallel()

	v, _, _ := labVault(t)
	v.fail["secret/lab/mgmt"], v.failList["secret/lab/mgmt"] = denied(), denied()

	got, err := Tree(context.Background(), v, "lab", "")
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"secret/config/lab", "secret/exodus/lab-mgmt", "secret/lab/mgmt", "secret/lab/ocf"}; !slices.Equal(got.Folders, want) {
		t.Errorf("the folders are %v, want %v", got.Folders, want)
	}

	var e *Error
	if _, err := Tree(context.Background(), v, "lab", "secret/lab/mgmt"); !errors.As(err, &e) || e.Code != CodeDenied {
		t.Errorf("err = %v, want %s", err, CodeDenied)
	}

	report, err := Certificates(context.Background(), v, "lab", now)
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Certificates) != 2 || !slices.Equal(report.Unread, []Unread{{Path: "secret/lab/mgmt", Code: CodeDenied}}) {
		t.Errorf("the report is %+v", report)
	}
}

// Genesis turns each dash of an environment's name into a slash, so some
// bloc names would put a kit's secrets among another bloc's paths. Those
// blocs get no kit secrets.
func TestKitRootsStayOutOfTheSharedPrefixes(t *testing.T) {
	t.Parallel()

	for bloc, want := range map[string][]string{
		"lab":        {"secret/lab/mgmt", "secret/lab/ocf"},
		"us-east-1":  {"secret/us/east/1/mgmt", "secret/us/east/1/ocf"},
		"configs":    {"secret/configs/mgmt", "secret/configs/ocf"},
		"config":     nil,
		"config-lab": nil,
		"exodus-lab": nil,
		"exodus":     nil,

		// Only some names put a kit among what others keep under ocfp.
		"ocfp-lab":           {"secret/ocfp/lab/mgmt", "secret/ocfp/lab/ocf"},
		"ocfp-us-east-1":     {"secret/ocfp/us/east/1/mgmt", "secret/ocfp/us/east/1/ocf"},
		"ocfp-aws-lab":       {"secret/ocfp/aws/lab/mgmt", "secret/ocfp/aws/lab/ocf"},
		"ocfp-mgmt":          {"secret/ocfp/mgmt/mgmt", "secret/ocfp/mgmt/ocf"},
		"ocfp":               nil,
		"ocfp-aws":           nil,
		"ocfp-aws-mgmt-us-1": nil,
	} {
		if got := kitRoots(bloc); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", bloc, got, want)
		}
	}

	if own("config-lab", "secret/config/lab/mgmt") {
		t.Error("the bloc config-lab owns the config of the bloc lab")
	}
}

// The kits of a bloc named ocfp-lab keep their secrets beside the CA and the
// artifacts of a bloc named lab. Both reads show the first and never ask for
// the second.
func TestReadsShowTheKitSecretsOfABlocNamedUnderOcfp(t *testing.T) {
	t.Parallel()

	v, _, _ := labVault(t)
	kit := issue(t, "ocfp-kit", now.AddDate(1, 0, 0), nil)
	v.data["secret/exodus/ocfp-lab-mgmt/bosh"] = map[string]any{"admin_password": sentinel}
	v.data["secret/ocfp/lab/mgmt/bosh/ssl"] = map[string]any{"key": kit.key, "certificate": kit.cert}
	v.data["secret/ocfp/lab/mgmt/openbao/vault/seal/keys"] = map[string]any{"key1": sentinel}

	report, err := Certificates(context.Background(), v, "ocfp-lab", now)
	if err != nil {
		t.Fatal(err)
	}

	want := Location{Path: "secret/ocfp/lab/mgmt/bosh/ssl", Key: "certificate", Env: "ocfp-lab-mgmt", Kit: "bosh"}
	if len(report.Certificates) != 1 || !slices.Equal(report.Certificates[0].Locations, []Location{want}) {
		t.Errorf("the report is %+v, want one certificate at %+v", report, want)
	}

	top, err := Tree(context.Background(), v, "ocfp-lab", "")
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(top.Folders, "secret/ocfp/lab/mgmt") {
		t.Errorf("the roots are %v, want the kits' secrets among them", top.Folders)
	}

	ssl, err := Tree(context.Background(), v, "ocfp-lab", want.Path)
	if err != nil || !slices.Equal(ssl.Keys, []string{"certificate", "key"}) {
		t.Errorf("the listing of %s is %+v, err = %v", want.Path, ssl, err)
	}

	assertNoValue(t, []any{report, top, ssl})

	for _, p := range v.asked {
		if strings.HasPrefix(p, "secret/ocfp/lab/") && !strings.HasPrefix(p, "secret/ocfp/lab/mgmt") && p != "secret/ocfp/lab/ocf" ||
			strings.Contains(p, "seal") {
			t.Errorf("asked for %s", p)
		}
	}

	for _, p := range []string{"secret/ocfp/lab/ca", "secret/ocfp/lab/artifacts", "secret/ocfp/lab", "secret/ocfp/lab/mgmt/openbao/vault/seal/keys"} {
		var e *Error
		if _, err := Tree(context.Background(), v, "ocfp-lab", p); !errors.As(err, &e) || e.Code != CodePathOutside {
			t.Errorf("%q: err = %v, want %s", p, err, CodePathOutside)
		}
	}
}

// A secret whose latest version was deleted has no keys to show.
func TestTreeOfADeletedSecret(t *testing.T) {
	t.Parallel()

	v, _, _ := labVault(t)
	v.data["secret/config/lab/gone"] = map[string]any{"data": nil, "metadata": map[string]any{"version": 2}}

	var e *Error
	if _, err := Tree(context.Background(), v, "lab", "secret/config/lab/gone"); !errors.As(err, &e) || e.Code != CodePathUnknown {
		t.Errorf("err = %v, want %s", err, CodePathUnknown)
	}
}

func TestReadFailuresAreCodedWithoutTheirText(t *testing.T) {
	t.Parallel()

	for code, fail := range map[Code]error{
		CodeSealed: sealed(), CodeUnreachable: offline(), CodeReadFailed: errors.New(sentinel),
	} {
		v, _, _ := labVault(t)
		v.fail["secret/config/lab/cpi/pve"] = fail

		var e *Error

		_, err := Certificates(context.Background(), v, "lab", now)
		if !errors.As(err, &e) || e.Code != code || strings.Contains(err.Error(), sentinel) {
			t.Errorf("certificates: err = %v, want %s", err, code)
		}

		_, err = Tree(context.Background(), v, "lab", "secret/config/lab/cpi/pve")
		if !errors.As(err, &e) || e.Code != code || strings.Contains(err.Error(), sentinel) {
			t.Errorf("tree: err = %v, want %s", err, code)
		}
	}
}

// A path the token may not read, and a certificate that does not parse,
// leave the rest of the report whole and are named in it.
func TestCertificatesNamesWhatItCouldNotRead(t *testing.T) {
	t.Parallel()

	v, _, _ := labVault(t)
	v.fail["secret/ocfp/lab/ca"] = denied()
	v.failList["secret/ocfp/lab/ca"] = denied()
	v.data["secret/config/lab/bad"] = map[string]any{
		"cut":   "-----BEGIN CERTIFICATE-----\n" + sentinel,
		"wrong": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte(sentinel)})),
	}

	got, err := Certificates(context.Background(), v, "lab", now)
	if err != nil {
		t.Fatal(err)
	}

	assertNoValue(t, got)

	want := []Unread{
		{"secret/config/lab/bad", "cut", CodeCertificateMalformed},
		{"secret/config/lab/bad", "wrong", CodeCertificateMalformed},
		{"secret/ocfp/lab/ca", "", CodeDenied},
	}

	if !slices.Equal(got.Unread, want) || len(got.Certificates) != 3 {
		t.Errorf("unread %v with %d certificates, want %v with 3", got.Unread, len(got.Certificates), want)
	}
}

func TestCertificatesStopsWithItsContext(t *testing.T) {
	t.Parallel()

	v, _, _ := labVault(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := Certificates(ctx, v, "lab", now); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the context's", err)
	}
}

// A listing that would hold more names than its bound says that it is cut.
func TestTreeIsBounded(t *testing.T) {
	t.Parallel()

	v, _, _ := labVault(t)

	keys := map[string]any{}
	for i := range maxNames + 1 {
		keys[fmt.Sprintf("k%05d", i)] = sentinel
	}

	v.data["secret/config/lab/wide"] = keys

	got, err := Tree(context.Background(), v, "lab", "secret/config/lab/wide")
	if err != nil || len(got.Keys) != maxNames || !got.Truncated {
		t.Errorf("%d keys, truncated %t, %v; want %d and true", len(got.Keys), got.Truncated, err, maxNames)
	}
}

// slowVault answers as fakeVault does until it has been asked after times,
// and then not until release closes.
type slowVault struct {
	*fakeVault

	after   int
	release chan struct{}
}

func (s *slowVault) wait() {
	if s.after--; s.after < 0 {
		<-s.release
	}
}

func (s *slowVault) GetAll(p string) (map[string]any, error) {
	s.wait()

	return s.fakeVault.GetAll(p)
}

func (s *slowVault) List(p string) ([]string, error) {
	s.wait()

	return s.fakeVault.List(p)
}

// A vault that stops answering cannot hold a read past its deadline. The
// report says that it was cut short, and the listing fails.
func TestReadsEndAtTheirDeadline(t *testing.T) {
	t.Parallel()

	slow := func(after int) (*slowVault, context.Context) {
		v, _, _ := labVault(t)
		s := &slowVault{fakeVault: v, after: after, release: make(chan struct{})}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)

		t.Cleanup(cancel)
		t.Cleanup(func() { close(s.release) })

		return s, ctx
	}

	for _, after := range []int{1, 8, 9} {
		s, ctx := slow(after)

		got, err := Certificates(ctx, s, "lab", now)
		if err != nil || !got.Truncated {
			t.Errorf("after %d reads: truncated %t, %v; want a report that says it was cut", after, got.Truncated, err)
		}

		assertNoValue(t, got)
	}

	var e *Error

	s, ctx := slow(0)
	if _, err := Certificates(ctx, s, "lab", now); !errors.As(err, &e) || e.Code != CodeUnreachable {
		t.Errorf("a vault that never answers: err = %v, want %s", err, CodeUnreachable)
	}

	for after, path := range []string{"", "secret/config/lab/mgmt"} {
		s, ctx := slow(after)
		if _, err := Tree(ctx, s, "lab", path); !errors.As(err, &e) || e.Code != CodeUnreachable {
			t.Errorf("tree of %q: err = %v, want %s", path, err, CodeUnreachable)
		}
	}
}
