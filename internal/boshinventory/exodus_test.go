package boshinventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeExodusReader is a fakeReader that also answers each environment's
// exodus, from a table keyed by the repository's base name and the
// environment, and records whom it asked. Read asks for the exodus of
// several environments at once, so the record is guarded.
type fakeExodusReader struct {
	fakeReader

	exodus map[string]map[string]any

	mu   sync.Mutex
	read []string
}

func (f *fakeExodusReader) Exodus(_ context.Context, dir, env string) (map[string]any, error) {
	key := filepath.Base(dir) + "/" + env

	f.mu.Lock()
	f.read = append(f.read, key)
	f.mu.Unlock()

	e, ok := f.exodus[key]
	if !ok {
		return nil, errFake
	}

	return e, nil
}

// keysOf names the fields of m in order, so a failure names fields and
// never prints a value.
func keysOf(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

// TestFilterExodusKeepsOnlyTheAllowedFields checks that the filter keeps
// the standard fields and the address fields, writes every kept value as
// text, and drops every field whose name or value could hold a credential.
func TestFilterExodusKeepsOnlyTheAllowedFields(t *testing.T) {
	t.Parallel()

	raw := map[string]any{
		"kit_name":            "vault",
		"kit_version":         "2.1.0",
		"kit_is_dev":          false,
		"features":            "ocfp,openbao",
		"dated":               "2026-12-03 23:50:01 +0000",
		"deployer":            "ubuntu",
		"version":             "3.2.4",
		"is_director":         true,
		"scale":               json.Number("3"),
		"manifest_sha1":       "0123abcd",
		"url":                 "https://10.0.0.6:8200",
		"credhub_url":         "https://10.0.0.6:8844",
		"system_domain":       "sys.lab.example.com",
		"tsa_host":            "10.0.0.9",
		"blacksmith_ip":       "10.0.0.10",
		"api_port":            json.Number("443"),
		"admin_password":      "x-not-shown",
		"admin_username":      "admin",
		"ca_cert":             "x-not-shown",
		"doomsday_client_id":  "x-not-shown",
		"secret_url":          "https://10.0.0.6/s",
		"tsa_host_public_key": "x-not-shown",
		"ca_url":              "https://10.0.0.6/ca",
		"auth_url":            "https://10.0.0.6/auth",
		"db_url":              "postgres://u:p@10.0.0.7/db",
		"signed_url":          "https://10.0.0.6/f?sig=abc",
		"anchor_url":          "https://10.0.0.6/f#frag",
		"key_url":             "https://10.0.0.6/k",
		"cert_host":           "10.0.0.6",
		"Kit_Name":            "vault",
		"ips":                 []any{"10.0.0.1"},
		"nested_url":          map[string]any{"a": "b"},
		"cf.api_url":          "https://api",
		"notes":               "free text",
		"bosh":                "lab-mgmt",
	}

	got := FilterExodus(raw)

	want := []string{
		"api_port", "blacksmith_ip", "bosh", "credhub_url", "dated", "deployer", "features",
		"is_director", "kit_is_dev", "kit_name", "kit_version", "manifest_sha1", "scale",
		"system_domain", "tsa_host", "url", "version",
	}
	if !slices.Equal(keysOf(got), want) {
		t.Fatalf("the filter kept %v\nwant %v", keysOf(got), want)
	}

	for name, v := range map[string]string{"kit_is_dev": "false", "is_director": "true", "scale": "3", "api_port": "443", "url": "https://10.0.0.6:8200"} {
		if got[name] != v {
			t.Errorf("the field %s was not written as its plain text", name)
		}
	}
}

// TestFilterExodusDropsValuesOutOfShape checks that a value too long, on
// more than one line, holding a control character, holding a private key
// block, or holding a URL with a password anywhere in it is dropped,
// whatever its field's name.
func TestFilterExodusDropsValuesOutOfShape(t *testing.T) {
	t.Parallel()

	raw := map[string]any{
		"kit_name":    strings.Repeat("v", maxExodusValue+1),
		"kit_version": "1.0\n2.0",
		"features":    "a\x07b",
		"deployer":    "-----BEGIN RSA PRIVATE KEY-----",
		"dated":       "from postgres://u:p@h/db",
		"url":         "not a url ://",
		"version":     "3.2.4",
		"iaas":        json.Number("1e400"),
	}

	got := FilterExodus(raw)
	if !slices.Equal(keysOf(got), []string{"version"}) {
		t.Fatalf("the filter kept %v, want only version", keysOf(got))
	}
}

// TestFilterExodusHoldsItsBounds checks that a deployment keeps at most
// maxExodusFields fields and maxExodusBytes bytes of them, that the
// standard fields are kept ahead of the address fields, and that the
// address fields are kept in name order.
func TestFilterExodusHoldsItsBounds(t *testing.T) {
	t.Parallel()

	raw := map[string]any{"kit_name": "cf", "kit_version": "5.0.0"}
	for i := range 40 {
		raw[fmt.Sprintf("z%02d_url", i)] = "https://" + strings.Repeat("h", 60) + ".example.com"
	}

	got := FilterExodus(raw)

	if len(got) > maxExodusFields {
		t.Fatalf("the filter kept %d fields, more than %d", len(got), maxExodusFields)
	}

	size := 0
	for k, v := range got {
		size += len(k) + len(v)
	}

	if size > maxExodusBytes {
		t.Fatalf("the filter kept %d bytes, more than %d", size, maxExodusBytes)
	}

	if got["kit_name"] != "cf" || got["kit_version"] != "5.0.0" {
		t.Fatal("the filter dropped a standard field ahead of an address field")
	}

	if _, ok := got["z00_url"]; !ok {
		t.Fatal("the filter did not keep the address fields in name order")
	}
}

// TestFilterExodusOfNothingIsNil checks that an exodus with no field the
// filter keeps gives nil, so a deployment writes no exodus member at all.
func TestFilterExodusOfNothingIsNil(t *testing.T) {
	t.Parallel()

	if got := FilterExodus(map[string]any{"admin_password": "x-not-shown"}); got != nil {
		t.Fatalf("the filter kept %v", keysOf(got))
	}

	if got := FilterExodus(nil); got != nil {
		t.Fatal("the filter of no exodus is not nil")
	}
}

// TestReadAddsEachEnvironmentsExodus checks that a deployment a Genesis
// environment made carries the filtered exodus of that environment, read
// in the repository of the deployment's type, that a deployment no
// environment made carries none and is never asked about, and that an
// exodus read that fails leaves only that deployment without one.
func TestReadAddsEachEnvironmentsExodus(t *testing.T) {
	t.Parallel()

	r := &fakeExodusReader{
		fakeReader: fakeReader{
			versions: map[string]string{"lab-mgmt": "282.0.1", "lab-ocf": "282.0.1"},
			deployments: map[string][]string{
				"lab-mgmt": {"lab-mgmt-vault", "lab-ocf-bosh", "hand-made"},
				"lab-ocf":  {"lab-ocf-cf"},
			},
		},
		exodus: map[string]map[string]any{
			"vault/lab-mgmt": {"kit_name": "vault", "kit_version": "2.1.0", "admin_password": "x-not-shown"},
			"cf/lab-ocf":     {"kit_name": "cf", "system_domain": "sys.example.com", "admin_password": "x-not-shown"},
		},
	}

	inv, err := Read(context.Background(), Options{DeploymentsDir: labDeployments(t), Reader: r})
	if err != nil {
		t.Fatal(err)
	}

	got, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}

	want := `{"directors":[` +
		`{"name":"lab-mgmt","version":"282.0.1","deployments":[` +
		`{"name":"hand-made","environment":""},` +
		`{"name":"lab-mgmt-vault","environment":"lab-mgmt","exodus":{"kit_name":"vault","kit_version":"2.1.0"}},` +
		`{"name":"lab-ocf-bosh","environment":"lab-ocf"}]},` +
		`{"name":"lab-ocf","version":"282.0.1","deployments":[` +
		`{"name":"lab-ocf-cf","environment":"lab-ocf","exodus":{"kit_name":"cf","system_domain":"sys.example.com"}}]}]}`

	if string(got) != want {
		t.Fatalf("the inventory's exodus fields differ from what the filter keeps")
	}

	slices.Sort(r.read)

	if !slices.Equal(r.read, []string{"bosh/lab-ocf", "cf/lab-ocf", "vault/lab-mgmt"}) {
		t.Fatalf("the exodus was read for %v", r.read)
	}

	if strings.Contains(string(got), "x-not-shown") {
		t.Fatal("the inventory holds a value the filter drops")
	}
}

// TestGenesisReaderReadsTheExodus checks the exact command the reader runs
// for an environment's exodus, in the environment's repository, that it
// reads the object after a line Genesis wrote first, and that a run that
// fails or writes no object gives ErrExodusUnread with nothing Genesis
// wrote in it.
func TestGenesisReaderReadsTheExodus(t *testing.T) {
	t.Parallel()

	path, calls := fakeGenesis(t, `echo 'notice: a line ahead'
echo '{"kit_name":"vault","scale":3,"admin_password":"s3cr3t"}'
`)

	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	got, err := GenesisReader{Path: path}.Exodus(context.Background(), repo, "lab-mgmt")
	if err != nil {
		t.Fatal(err)
	}

	if got["kit_name"] != "vault" || got["scale"] != json.Number("3") {
		t.Fatalf("the exodus read holds the fields %v", slices.Sorted(maps.Keys(got)))
	}

	b, err := os.ReadFile(calls) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	if string(b) != repo+"|lab-mgmt lookup --exodus .\n" {
		t.Fatalf("genesis ran as %s", b)
	}

	for name, body := range map[string]string{
		"failed":   "echo '{\"kit_name\":\"vault\"}'; exit 1\n",
		"empty":    "true\n",
		"not json": "echo 'admin_password s3cr3t'\n",
		"list":     "echo '[\"s3cr3t\"]'\n",
	} {
		p, _ := fakeGenesis(t, body)

		_, err := GenesisReader{Path: p}.Exodus(context.Background(), t.TempDir(), "lab-mgmt")
		if !errors.Is(err, ErrExodusUnread) {
			t.Errorf("%s: Exodus = %v, want ErrExodusUnread", name, err)

			continue
		}

		if strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "10.0.0.6") {
			t.Errorf("%s: the error holds what genesis wrote", name)
		}
	}
}
