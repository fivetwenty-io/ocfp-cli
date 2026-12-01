package bastion

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	firstrunready "github.com/fivetwenty-io/ocfp-cli/internal/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// acmeFakeVault is a vault of leaves that also lists them, as Safe does:
// a folder's entries end in "/", and a leaf's don't.
type acmeFakeVault struct {
	mu      sync.Mutex
	data    map[string]map[string]interface{}
	listErr error
	readErr map[string]error
	writes  []string
}

func newACMEFakeVault() *acmeFakeVault {
	return &acmeFakeVault{data: map[string]map[string]interface{}{}, readErr: map[string]error{}}
}

func (f *acmeFakeVault) GetAll(path string) (map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.readErr[path]; err != nil {
		return nil, err
	}

	leaf, ok := f.data[path]
	if !ok {
		return nil, vault.ErrNoSecretFoundAtPath(path)
	}

	out := make(map[string]interface{}, len(leaf))
	for k, v := range leaf {
		out[k] = v
	}

	return out, nil
}

func (f *acmeFakeVault) SetMultiple(path string, values map[string]interface{}) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.data[path] == nil {
		f.data[path] = map[string]interface{}{}
	}

	for k, v := range values {
		f.data[path][k] = v
		f.writes = append(f.writes, path+":"+k)
	}

	return nil
}

func (f *acmeFakeVault) List(path string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listErr != nil {
		return nil, f.listErr
	}

	prefix := strings.TrimSuffix(path, "/") + "/"
	seen := map[string]bool{}

	for leaf := range f.data {
		rest, ok := strings.CutPrefix(leaf, prefix)
		if !ok {
			continue
		}

		if head, _, folder := strings.Cut(rest, "/"); folder {
			seen[head+"/"] = true
		} else {
			seen[rest] = true
		}
	}

	if len(seen) == 0 {
		return nil, vault.ErrNoSecretFoundAtPath(path)
	}

	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}

	sort.Strings(out)

	return out, nil
}

// noListVault reads leaves but can't list them.
type noListVault struct{ *acmeFakeVault }

func (noListVault) List() {}

// testCAPEM makes a self-signed CA certificate's PEM text.
func testCAPEM(t *testing.T) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "deployment CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func putExodus(store *acmeFakeVault, env, kit, address, ca string) {
	leaf := map[string]interface{}{"kit_name": kit}
	if address != "" {
		leaf[exodusKeyURL] = address
	}

	if ca != "" {
		leaf[ExodusKeyDeploymentCA] = ca
	}

	store.data["secret/exodus/"+env+"/"+kit] = leaf
}

func TestDeploymentCAFindsTheManagingSystemsDeployment(t *testing.T) {
	t.Parallel()

	ca := testCAPEM(t)
	store := newACMEFakeVault()
	putExodus(store, "lab-mgmt", "bosh", "", testCAPEM(t))
	putExodus(store, "lab-mgmt", "manager", "https://Setup.Lab.Example:443/", ca)
	putExodus(store, "lab-ocf", "cf", "https://api.lab.example", testCAPEM(t))
	putExodus(store, "lab-other", "manager", "https://setup.lab.example:8443", testCAPEM(t))
	store.data["secret/exodus/lab-mgmt/manager/extra"] = map[string]interface{}{}

	got, err := DeploymentCA(store, handoffLink)
	if err != nil {
		t.Fatal(err)
	}

	if got != ca {
		t.Fatal("found another deployment's CA")
	}
}

func TestDeploymentCARefusesNoneOrSeveral(t *testing.T) {
	t.Parallel()

	ca := testCAPEM(t)

	none := newACMEFakeVault()
	putExodus(none, "lab-mgmt", "manager", handoffURL, "")
	putExodus(none, "lab-ocf", "cf", "https://api.lab.example", ca)

	several := newACMEFakeVault()
	putExodus(several, "lab-mgmt", "manager", handoffURL, ca)
	putExodus(several, "lab-old", "manager", handoffURL+"/", testCAPEM(t))

	bad := newACMEFakeVault()
	putExodus(bad, "lab-mgmt", "manager", handoffURL, "not a certificate")

	for name, c := range map[string]struct {
		store vault.FirstRunVault
		want  string
		paths []string
	}{
		"an empty vault":     {newACMEFakeVault(), CodeDeploymentCANotFound, []string{"secret/exodus/"}},
		"no CA beside it":    {none, CodeDeploymentCANotFound, []string{"secret/exodus/"}},
		"several":            {several, CodeDeploymentCAAmbiguous, []string{"secret/exodus/lab-mgmt/manager", "secret/exodus/lab-old/manager"}},
		"not a certificate":  {bad, firstrunready.CodeCAInvalid, []string{"secret/exodus/lab-mgmt/manager", ExodusKeyDeploymentCA}},
		"a vault that can't": {noListVault{none}, CodeDeploymentCANotFound, []string{"secret/exodus/"}},
	} {
		_, err := DeploymentCA(c.store, handoffURL)
		if firstrun.CodeOf(err) != c.want {
			t.Errorf("%s: %v, want %s", name, err, c.want)

			continue
		}

		for _, path := range c.paths {
			if !strings.Contains(err.Error(), path) {
				t.Errorf("%s: %v doesn't name %s", name, err, path)
			}
		}

		if strings.Contains(err.Error(), "BEGIN CERTIFICATE") || strings.Contains(err.Error(), "not a certificate") ||
			strings.Contains(err.Error(), "setup.lab.example") {
			t.Errorf("%s: the refusal repeats a value: %v", name, err)
		}
	}
}

func TestDeploymentCARefusesABadAddressAndPassesVaultErrors(t *testing.T) {
	t.Parallel()

	store := newACMEFakeVault()
	putExodus(store, "lab-mgmt", "manager", handoffURL, testCAPEM(t))

	for _, address := range []string{"", "http://setup.lab.example", "https://", "https://user@setup.lab.example", "https://a b"} {
		_, err := DeploymentCA(store, address)
		if firstrun.CodeOf(err) != firstrunready.CodeAddressInvalid {
			t.Errorf("%q: %v, want %s", address, err, firstrunready.CodeAddressInvalid)
		}
	}

	sealed := errors.New("sealed")
	store.readErr["secret/exodus/lab-mgmt/manager"] = sealed

	_, err := DeploymentCA(store, handoffURL)
	if !errors.Is(err, sealed) || !strings.Contains(err.Error(), "secret/exodus/lab-mgmt/manager") {
		t.Errorf("a read failure came back as %v", err)
	}

	store.listErr = sealed

	_, err = DeploymentCA(store, handoffURL)
	if !errors.Is(err, sealed) {
		t.Errorf("a list failure came back as %v", err)
	}
}

// acmeHandoffClosedName is the closed product's name, spelled so this
// file doesn't hold it whole.
var acmeHandoffClosedName = strings.Join([]string{"cos", "mos"}, "")

func TestACMEHandoffFilesNeverNameTheManagingSystem(t *testing.T) {
	t.Parallel()

	paths, err := filepath.Glob("*_handoff*.go")
	if err != nil || len(paths) < 4 {
		t.Fatalf("found %v, %v; want the hand-off files and their tests", paths, err)
	}

	for _, path := range paths {
		text, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(strings.ToLower(string(text)), acmeHandoffClosedName) {
			t.Errorf("%s names the managing system's product", path)
		}
	}
}
