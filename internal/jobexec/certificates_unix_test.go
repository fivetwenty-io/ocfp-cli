//go:build unix

package jobexec

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

const (
	certsBase  = "secret/lab/ocf/cf/"
	certsVault = "https://vault.example:443"

	plantedCertPassword = "planted-password-of-the-kit"
	plantedCertKey      = "-----BEGIN PRIVATE KEY-----planted"
)

// issuedCert is a certificate with its key, as a vault holds the two.
type issuedCert struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newCertKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)

	return key
}

// issueCert signs a certificate for key by ca, or by itself without one.
func issueCert(t *testing.T, name string, key *ecdsa.PrivateKey, ca *issuedCert, isCA bool, notAfter time.Time) *issuedCert {
	t.Helper()

	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	must(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: name}, DNSNames: []string{name + ".example"},
		NotBefore: time.Now().Add(-24 * time.Hour * 400), NotAfter: notAfter, IsCA: isCA, BasicConstraintsValid: true,
	}
	if isCA {
		tmpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	}

	parent, signer := tmpl, key
	if ca != nil {
		parent, signer = ca.cert, ca.key
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	must(t, err)

	cert, err := x509.ParseCertificate(der)
	must(t, err)

	return &issuedCert{cert: cert, key: key}
}

// secret is the certificate as safe saves it.
func (c *issuedCert) secret(t *testing.T) map[string]string {
	t.Helper()

	der, err := x509.MarshalPKCS8PrivateKey(c.key)
	must(t, err)

	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Raw}))
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	return map[string]string{"certificate": cert, "key": key, "combined": cert + key}
}

// dirVault is a vault whose secrets are files under a directory, so that the
// fake genesis can change them.
type dirVault struct {
	dir  string
	deny string
}

var errVaultDenied = errors.New("403 with " + plantedCertPassword)

func (v dirVault) GetAll(p string) (map[string]any, error) {
	if p == v.deny {
		return nil, errVaultDenied
	}

	b, err := os.ReadFile(filepath.Join(v.dir, p+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, vault.ErrSecretNotFound
	}

	if err != nil {
		return nil, err
	}

	var out map[string]any

	return out, json.Unmarshal(b, &out)
}

// certFixture is one environment with a CA, two certificates under it, and a
// password, and a genesis that lists them and copies the files of after over
// the vault when it is asked to change secrets.
type certFixture struct {
	t     *testing.T
	dir   string
	vault dirVault
	work  certificateWork
	plan  []map[string]string

	ca, server, client *issuedCert
}

func x509Entry(path, features string) map[string]string {
	return map[string]string{"path": "/" + certsBase + path, "type": "x509", "description": "X.509 certificate - " + features, "source": "kit", "feature": "base"}
}

func newCertFixture(t *testing.T, paths string) *certFixture {
	t.Helper()

	f := &certFixture{t: t, dir: t.TempDir()}
	f.vault = dirVault{dir: filepath.Join(f.dir, "vault")}

	soon := time.Now().Add(20 * 24 * time.Hour)
	f.ca = issueCert(t, "ca", newCertKey(t), nil, true, time.Now().Add(9*365*24*time.Hour))
	f.server = issueCert(t, "server", newCertKey(t), f.ca, false, soon)
	f.client = issueCert(t, "client", newCertKey(t), f.ca, false, soon)

	f.put("vault", "certs/ca", f.ca.secret(t))
	f.put("vault", "certs/server", f.server.secret(t))
	f.put("vault", "certs/client", f.client.secret(t))
	f.put("vault", "admin", map[string]string{"password": plantedCertPassword})

	f.plan = []map[string]string{
		x509Entry("certs/ca", "CA, self-signed"),
		x509Entry("certs/server", "signed by 'certs/ca'"),
		x509Entry("certs/client", "signed by 'certs/ca'"),
		x509Entry("certs/alone", "self-signed"),
		{"path": "/" + certsBase + "admin:password", "type": "random", "description": "Random - 32 bytes", "source": "kit"},
		{"path": "/" + certsBase + "keys/host", "type": "ssh", "description": "SSH public/private keypair - 2048 bits", "source": "kit"},
	}

	g := genesisRunWith(t, verbCertificatesRenew, nil, "lab-ocf", map[string][]string{"cf": {"lab-ocf"}, "bosh": {"lab-ocf"}})
	g.r.kind = "cf"
	g.r.environ = append(g.r.environ, "GENESIS_RENEW_SUBJECT=1")

	f.provider(g.r.deployments, certsVault+"/")

	bin := filepath.Join(f.dir, "genesis")
	writeFake(t, bin, `#!/bin/sh
d='`+f.dir+`'
(IFS='|'; printf '%s\n' "$*") >> "$d/calls"
env >> "$d/env"
echo '`+plantedCertPassword+`' >&2
if [ "$2" = secrets ]; then
  cat "$d/plan.json"
  exit "$(cat "$d/list-code" 2>/dev/null || echo 0)"
fi
echo '`+plantedCertKey+`'
echo '`+plantedCertKey+`' >&2
if [ -d "$d/after" ]; then cp -R "$d/after/." "$d/vault/"; fi
if [ -e "$d/wait" ]; then touch "$d/waiting"; trap 'exit 130' INT; while :; do sleep 0.05; done; fi
exit "$(cat "$d/code" 2>/dev/null || echo 0)"
`)

	g.r.lookPath = func(string) (string, error) { return bin, nil }

	f.work = certificateWork{
		genesis: g.r, verb: certificatesRenew(), paths: paths,
		vault: func() (secretReader, string, error) { return f.vault, certsVault, nil },
		now:   time.Now,
	}

	return f
}

// provider points the cf repository's secrets provider at url.
func (f *certFixture) provider(deployments, url string) {
	f.t.Helper()
	must(f.t, os.WriteFile(filepath.Join(deployments, "cf", ".genesis", "config"),
		[]byte("deployment_type: cf\nsecrets_provider:\n  url: "+url+"\n  alias: lab\n"), 0o600))
}

// put writes a secret of the environment into the vault, or into what the
// fake genesis copies over it.
func (f *certFixture) put(where, path string, secret map[string]string) {
	f.t.Helper()

	b, err := json.Marshal(secret)
	must(f.t, err)

	file := filepath.Join(f.dir, where, certsBase+path+".json")
	must(f.t, os.MkdirAll(filepath.Dir(file), 0o700))
	must(f.t, os.WriteFile(file, b, 0o600))
}

func (f *certFixture) drop(path string) {
	f.t.Helper()
	must(f.t, os.Remove(filepath.Join(f.dir, "vault", certsBase+path+".json")))
}

func (f *certFixture) file(name, content string) {
	f.t.Helper()
	must(f.t, os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o600))
}

// renewed is c with its key kept and a later expiry.
func (f *certFixture) renewed(name string, c *issuedCert) *issuedCert {
	return issueCert(f.t, name, c.key, f.ca, false, time.Now().Add(3*365*24*time.Hour))
}

// calls are the command lines that genesis was run with.
func (f *certFixture) calls() []string {
	f.t.Helper()

	b, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	must(f.t, err)

	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// run runs the job and returns its exit code and its records. No record may
// hold a value.
func (f *certFixture) run() (int, []string, error) {
	f.t.Helper()

	j, buf := newTestJob(f.t)

	return f.runIn(j, buf)
}

func (f *certFixture) runIn(j *jobRuntime, buf *bytes.Buffer) (int, []string, error) {
	f.t.Helper()

	b, err := json.Marshal(f.plan)
	must(f.t, err)
	f.file("plan.json", string(b))

	code, err := f.work.run(f.t.Context(), j)

	out := buf.String()
	for _, v := range []string{plantedCertPassword, "planted", "PRIVATE KEY", "BEGIN"} {
		if strings.Contains(out, v) {
			f.t.Errorf("the job's records hold %q", v)
		}
	}

	for _, c := range []*issuedCert{f.ca, f.server, f.client} {
		sum := sha256.Sum256([]byte(c.secret(f.t)["key"]))
		if strings.Contains(out, hex.EncodeToString(sum[:])) {
			f.t.Error("the job's records hold a key's fingerprint")
		}
	}

	return code, checkRecords(f.t, buf), err
}

const (
	certsListCall   = "lab-ocf|secrets|-v|--json"
	certsRenewCall  = "lab-ocf|rotate-secrets|--no-prompt|"
	certsIssueCall  = "lab-ocf|add-secrets|"
	certsServerOnly = "certs/server"
)

// refusedWith checks that a run ended with code before genesis changed
// anything, after it ran genesis for calls. The log line that gives the reason
// must hold says, because several rules refuse with the same code.
func (f *certFixture) refusedWith(code, says string, calls ...string) []string {
	f.t.Helper()

	exit, lines, err := f.run()
	must(f.t, err)

	if exit != 1 || !slices.Contains(lines, "step_finished "+f.work.genesis.step+" failed "+code+": the job's log says why") {
		f.t.Errorf("exit %d with %q, want %s", exit, lines, code)
	}

	if says == "" || !hasLine(lines, "stderr: "+code+": ", says) {
		f.t.Errorf("no reason says %q: %q", says, lines)
	}

	if got := f.calls(); !slices.Equal(got, calls) {
		f.t.Errorf("genesis ran %q, want %q", got, calls)
	}

	return lines
}

func hasLine(lines []string, parts ...string) bool {
	return slices.ContainsFunc(lines, func(l string) bool {
		return !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(l, p) })
	})
}

func TestARenewalRenewsTheNamedCertificatesAndNothingElse(t *testing.T) {
	t.Parallel()

	f := newCertFixture(t, "certs/server,certs/client")
	f.put("after", "certs/server", f.renewed("server", f.server).secret(t))
	f.put("after", "certs/client", f.renewed("client", f.client).secret(t))

	code, lines, err := f.run()
	must(t, err)

	if code != 0 || !slices.Contains(lines, "step_finished genesis.certificates-renew succeeded Renewed 2 certificates.") {
		t.Errorf("exit %d with %q", code, lines)
	}

	if got, want := f.calls(), []string{certsListCall, certsRenewCall + "certs/server|certs/client"}; !slices.Equal(got, want) {
		t.Errorf("genesis ran %q, want %q", got, want)
	}

	env, err := os.ReadFile(filepath.Join(f.dir, "env"))
	must(t, err)

	if strings.Contains(string(env), "GENESIS_RENEW_SUBJECT") || !strings.Contains(string(env), "GENESIS_ACTIVE_LOG_0="+os.DevNull) {
		t.Error("genesis ran with GENESIS_RENEW_SUBJECT, or with its own logs on")
	}

	for _, want := range [][]string{
		{"stdout: certs/server is signed by certs/ca", "serial number and revocation list will change, and its certificate and key won't"},
		{"stdout: certs/server is renewed", "expires " + time.Now().Add(3*365*24*time.Hour).UTC().Format("2006-01-02")},
		{"stdout: certs/client is renewed"},
		{"isn't in service until the deployment is deployed again", "old certificate stays valid"},
	} {
		if !hasLine(lines, want...) {
			t.Errorf("no line holds %q in %q", want, lines)
		}
	}

	// Events reach more people than the log does, so they name no path.
	for _, l := range lines {
		if !strings.HasPrefix(l, "std") && strings.Contains(l, "certs/") {
			t.Errorf("the event %q names a path", l)
		}
	}
}

// manyPaths is a list of n paths that are all fit for a request.
func manyPaths(n int) string {
	paths := make([]string, n)
	for i := range paths {
		paths[i] = "certs/c" + strconv.Itoa(i)
	}

	return strings.Join(paths, ",")
}

func TestARenewalRefusesABadListBeforeGenesisStarts(t *testing.T) {
	t.Parallel()

	for name, paths := range map[string]string{
		"missing": "", "blank": " ", "blanks": ",", "one blank": "certs/server,,certs/client", "trailing": "certs/server,",
		"space": "certs/server, certs/client", "regex": "/certs/", "not regex": "!/certs/", "property": "type=x509", "property regex": "path=~certs",
		"or": "certs/server||certs/client", "dash": "--invalid", "short dash": "-y", "dash later": "certs/server,-I", "key": "certs/server:certificate",
		"absolute": "/secret/lab/ocf/cf/certs/server", "dots": "certs/../certs/server", "twice": "certs/server,certs/server", "newline": "certs/server\n",
		"long": strings.Repeat("a", 257), "many": manyPaths(51),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			says := map[string]string{
				"missing": "names no certificate", "blank": "names no certificate", "many": "names more than 50 certificates", "twice": "entry 2 of the list is there twice",
				"blanks": "entry 1 of the list is blank", "one blank": "entry 2 of the list is blank", "trailing": "entry 2 of the list is blank",
			}[name]
			if says == "" {
				says = "isn't the whole path of a certificate"
			}

			lines := newCertFixture(t, paths).refusedWith(codeCertsRequest, says)

			if v := strings.TrimSpace(paths); len(v) > 5 && hasLine(lines, v) {
				t.Errorf("the refusal repeats the list: %q", lines)
			}
		})
	}
}

func TestARenewalRefusesWhatThePlanDoesNotAllow(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		paths string
		entry map[string]string
		says  string
	}{
		"a password":                {"admin", nil, "isn't the path of a secret"},
		"an SSH key":                {"certs/server,keys/host", nil, "isn't a certificate that genesis can sign"},
		"a CA":                      {"certs/server,certs/ca", nil, "is a CA"},
		"an intermediate CA":        {"certs/x", x509Entry("certs/x", "CA, signed by 'certs/ca'"), "is a CA"},
		"outside the plan":          {"certs/other", nil, "isn't the path of a secret"},
		"another environment":       {"secret/lab/mgmt/bosh/certs/server", nil, "isn't the path of a secret"},
		"a partial path":            {"certs", nil, "isn't the path of a secret"},
		"self-signed":               {"certs/alone", nil, "signs itself"},
		"explicitly self-signed":    {"certs/x", x509Entry("certs/x", "explicitly self-signed"), "signs itself"},
		"a root CA of the vault":    {"certs/x", x509Entry("certs/x", "signed by '/secret/root/ca'"), "signed by a CA that isn't"},
		"a root CA with no slash":   {"certs/x", x509Entry("certs/x", "signed by 'secret/root/ca'"), "signed by a CA that isn't"},
		"another environment's CA":  {"certs/x", x509Entry("certs/x", "signed by '/secret/lab/mgmt/bosh/certs/ca'"), "signed by a CA that isn't"},
		"a signer that is no CA":    {"certs/x", x509Entry("certs/x", "signed by 'certs/server'"), "signed by a CA that isn't"},
		"a signer that is a value":  {"certs/x", x509Entry("certs/x", "signed by 'admin'"), "signed by a CA that isn't"},
		"no signer":                 {"certs/x", map[string]string{"path": "/" + certsBase + "certs/x", "type": "x509", "description": "X.509 certificate"}, "isn't a certificate that genesis can sign"},
		"a definition with a fault": {"certs/x", map[string]string{"path": "/" + certsBase + "certs/x", "type": "invalid", "description": "Invalid X.509 certificate"}, "isn't a certificate that genesis can sign"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCertFixture(t, c.paths)
			if c.entry != nil {
				f.plan = append(f.plan, c.entry)
			}

			f.refusedWith(codeCertsRefused, c.says, certsListCall)
		})
	}
}

func TestARenewalRefusesAPlanItCannotRead(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]refusalCase{
		"genesis failed":        {"genesis exited 3 while it listed", func(f *certFixture) { f.file("list-code", "3") }},
		"another secrets path":  {"keeps a secret outside", func(f *certFixture) { f.plan[5]["path"] = "/secret/elsewhere/certs/x" }},
		"the same path twice":   {"lists one secret of the deployment twice", func(f *certFixture) { f.plan[2] = f.plan[1] }},
		"nothing in the plan":   {"can't be read, or it is empty", func(f *certFixture) { f.plan = nil }},
		"a path with no folder": {"keeps a secret outside", func(f *certFixture) { f.plan[1]["path"] = "certs/server" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCertFixture(t, certsServerOnly)
			c.change(f)
			f.refusedWith(codeCertsPlan, c.says, certsListCall)
		})
	}
}

// refusalCase is one thing that is wrong with a run, and what the log says
// about it.
type refusalCase struct {
	says   string
	change func(*certFixture)
}

func TestARenewalRefusesASigningCAThatCannotSign(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]refusalCase{
		"missing": {"certs/ca can't sign: nothing is there", func(f *certFixture) { f.drop("certs/ca") }},
		"denied":  {"certs/ca can't sign: the vault didn't give it", func(f *certFixture) { f.vault.deny = certsBase + "certs/ca" }},
		"expired": {"certs/ca expired on", func(f *certFixture) {
			f.put("vault", "certs/ca", issueCert(f.t, "ca", f.ca.key, nil, true, time.Now().Add(-time.Hour)).secret(f.t))
		}},
		"not valid yet": {"certs/ca isn't valid yet", func(f *certFixture) { f.work.now = func() time.Time { return time.Now().Add(-500 * 24 * time.Hour) } }},
		"not a CA": {"certs/ca isn't a CA", func(f *certFixture) {
			f.put("vault", "certs/ca", issueCert(f.t, "ca", f.ca.key, nil, false, time.Now().Add(time.Hour)).secret(f.t))
		}},
		"no key": {"certs/ca can't sign: it holds no certificate with the key that belongs to it", func(f *certFixture) {
			s := f.ca.secret(f.t)
			delete(s, "key")
			f.put("vault", "certs/ca", s)
		}},
		"another key": {"certs/ca can't sign: it holds no certificate with the key that belongs to it", func(f *certFixture) {
			s := f.ca.secret(f.t)
			s["key"] = f.server.secret(f.t)["key"]
			f.put("vault", "certs/ca", s)
		}},
		"no certificate": {"certs/ca can't sign: it holds no certificate with the key that belongs to it", func(f *certFixture) { f.put("vault", "certs/ca", map[string]string{"key": plantedCertKey}) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCertFixture(t, "certs/client,certs/server")
			c.change(f)

			f.refusedWith(codeCertsCA, c.says, certsListCall)
		})
	}
}

func TestARenewalRefusesACertificateItWouldDamage(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]refusalCase{
		"missing": {"certs/server can't be renewed: nothing is there", func(f *certFixture) { f.drop("certs/server") }},
		"denied":  {"certs/server can't be renewed: the vault didn't give it", func(f *certFixture) { f.vault.deny = certsBase + "certs/server" }},
		"no key": {"certs/server can't be renewed: it holds no certificate with the key that belongs to it", func(f *certFixture) {
			s := f.server.secret(f.t)
			delete(s, "key")
			f.put("vault", "certs/server", s)
		}},
		"signed by another CA": {"certs/server wasn't signed by certs/ca", func(f *certFixture) {
			other := issueCert(f.t, "ca", newCertKey(f.t), nil, true, time.Now().Add(time.Hour))
			f.put("vault", "certs/server", issueCert(f.t, "server", f.server.key, other, false, time.Now().Add(time.Hour)).secret(f.t))
		}},
		"a CA in the vault": {"certs/server is a CA", func(f *certFixture) {
			f.put("vault", "certs/server", issueCert(f.t, "server", f.server.key, f.ca, true, time.Now().Add(time.Hour)).secret(f.t))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCertFixture(t, "certs/client,certs/server")
			c.change(f)
			f.refusedWith(codeCertsRefused, c.says, certsListCall)
		})
	}
}

func TestARenewalRefusesAnotherVaultThanTheBlocs(t *testing.T) {
	t.Parallel()

	f := newCertFixture(t, certsServerOnly)
	f.provider(f.work.genesis.deployments, "https://other.example")
	f.refusedWith(codeCertsVault, "a vault other than the one that holds the bloc's", certsListCall)

	// Without a provider, genesis uses safe's current target.
	f = newCertFixture(t, certsServerOnly)
	f.provider(f.work.genesis.deployments, `""`)
	f.work.safeCurrent = func() (string, error) { return "https://other.example", nil }
	f.refusedWith(codeCertsVault, "a vault other than the one that holds the bloc's", certsListCall)

	f = newCertFixture(t, certsServerOnly)
	f.provider(f.work.genesis.deployments, `""`)
	f.put("after", "certs/server", f.renewed("server", f.server).secret(t))
	f.work.safeCurrent = func() (string, error) { return certsVault, nil }

	code, lines, err := f.run()
	must(t, err)

	if code != 0 {
		t.Errorf("exit %d with %q", code, lines)
	}

	f = newCertFixture(t, certsServerOnly)
	f.work.vault = func() (secretReader, string, error) { return nil, "", errVaultDenied }
	f.refusedWith(codeCertsVault, "can't be opened from this host", certsListCall)
}

func TestARenewalReportsWhatGenesisDidNotDo(t *testing.T) {
	t.Parallel()

	later := func(f *certFixture) time.Time { return f.ca.cert.NotAfter.Add(365 * 24 * time.Hour) }

	for name, c := range map[string]struct {
		change func(*certFixture)
		code   string
		line   []string
	}{
		"nothing moved": {func(*certFixture) {}, codeCertsUnfinished, []string{"certs/server was not renewed"}},
		"a new key": {func(f *certFixture) {
			f.put("after", "certs/server", issueCert(f.t, "server", newCertKey(f.t), f.ca, false, time.Now().Add(9e15)).secret(f.t))
		}, codeCertsUnfinished, []string{"certs/server", "its key changed"}},
		"a key that isn't its own": {func(f *certFixture) {
			s := f.renewed("server", f.server).secret(f.t)
			s["key"] = f.client.secret(f.t)["key"]
			f.put("after", "certs/server", s)
		}, codeCertsUnfinished, []string{"certs/server", "can't be read back"}},
		"no later expiry": {func(f *certFixture) {
			f.put("after", "certs/server", issueCert(f.t, "server", f.server.key, f.ca, false, f.server.cert.NotAfter).secret(f.t))
		}, codeCertsUnfinished, []string{"certs/server", "doesn't expire any later"}},
		"signed by another": {func(f *certFixture) {
			other := issueCert(f.t, "ca", newCertKey(f.t), nil, true, later(f))
			f.put("after", "certs/server", issueCert(f.t, "server", f.server.key, other, false, time.Now().Add(9e15)).secret(f.t))
		}, codeCertsUnfinished, []string{"certs/server", "isn't signed by certs/ca"}},
		"a new CA certificate": {func(f *certFixture) {
			f.put("after", "certs/server", f.renewed("server", f.server).secret(f.t))
			f.put("after", "certs/ca", issueCert(f.t, "ca", f.ca.key, nil, true, later(f)).secret(f.t))
		}, codeCertsCAChanged, []string{"certs/ca", "changed"}},
		"a new CA key alone": {func(f *certFixture) {
			f.put("after", "certs/server", f.renewed("server", f.server).secret(f.t))
			s := f.ca.secret(f.t)
			s["key"] = f.client.secret(f.t)["key"]
			f.put("after", "certs/ca", s)
		}, codeCertsCAChanged, []string{"certs/ca", "changed"}},
		"a CA key stored another way": {func(f *certFixture) {
			f.put("after", "certs/server", f.renewed("server", f.server).secret(f.t))
			s := f.ca.secret(f.t)
			s["key"] += "\n"
			f.put("after", "certs/ca", s)
		}, codeCertsCAChanged, []string{"certs/ca", "changed"}},
		"genesis failed at the end": {func(f *certFixture) {
			f.put("after", "certs/server", f.renewed("server", f.server).secret(f.t))
			f.put("after", "certs/client", f.renewed("client", f.client).secret(f.t))
			f.file("code", "4")
		}, codeCertsUnfinished, []string{"genesis exited 4"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCertFixture(t, "certs/server,certs/client")
			f.put("after", "certs/client", f.renewed("client", f.client).secret(t))
			c.change(f)

			code, lines, err := f.run()
			must(t, err)

			if code != 1 || !hasLine(lines, "step_finished", "failed "+c.code+": ") || !hasLine(lines, append(c.line, "stderr: ")...) {
				t.Errorf("exit %d with %q, want %s and a line with %q", code, lines, c.code, c.line)
			}

			if !hasLine(lines, "certs/client is renewed") {
				t.Errorf("the certificate that was renewed isn't named: %q", lines)
			}
		})
	}
}

func TestARenewalSaysWhenTheCAEndsFirst(t *testing.T) {
	t.Parallel()

	f := newCertFixture(t, certsServerOnly)
	f.put("after", "certs/server", issueCert(t, "server", f.server.key, f.ca, false, f.ca.cert.NotAfter.Add(time.Hour)).secret(t))

	code, lines, err := f.run()
	must(t, err)

	if code != 0 || !hasLine(lines, "certs/ca expires before certs/server") {
		t.Errorf("exit %d with %q", code, lines)
	}
}

// A cancel and a signal stop a renewal the same way, and the log names the one
// that did.
func TestAStoppedRenewalNamesWhatStoppedItAndWhatMoved(t *testing.T) {
	t.Parallel()

	for cause, stop := range map[string]func(*jobRuntime, time.Duration){
		"cancel": (*jobRuntime).cancelWithin,
		"signal": (*jobRuntime).signalWithin,
	} {
		t.Run(cause, func(t *testing.T) {
			t.Parallel()

			f := newCertFixture(t, "certs/server,certs/client")
			f.put("after", "certs/client", f.renewed("client", f.client).secret(t))
			f.file("wait", "")

			j, buf := newTestJob(t)

			go func() {
				for range 1000 {
					if _, err := os.Stat(filepath.Join(f.dir, "waiting")); err == nil {
						break
					}

					time.Sleep(5 * time.Millisecond)
				}

				stop(j, f.work.genesis.budget)
			}()

			_, lines, err := f.runIn(j, buf)
			if !errors.Is(err, ErrCanceled) {
				t.Fatalf("run = %v, want ErrCanceled", err)
			}

			if !hasLine(lines, "the "+cause+" interrupted genesis, and the lines after this one say what it had changed by then") {
				t.Errorf("the log doesn't name the %s: %q", cause, lines)
			}

			if !hasLine(lines, "certs/client is renewed") || !hasLine(lines, "certs/server was not renewed") || hasLine(lines, "BOSH task") || hasLine(lines, "had changed nothing") {
				t.Errorf("a stopped renewal wrote %q", lines)
			}
		})
	}
}

// A cancel that arrives while the run still checks its request stops it before
// genesis changes anything.
func TestACancelBeforeTheChangeChangesNothing(t *testing.T) {
	t.Parallel()

	f := newCertFixture(t, certsServerOnly)
	j, buf := newTestJob(t)

	f.work.vault = func() (secretReader, string, error) {
		j.cancelWithin(f.work.genesis.budget)

		return f.vault, certsVault, nil
	}

	_, _, err := f.runIn(j, buf)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("run = %v, want ErrCanceled", err)
	}

	if got := f.calls(); !slices.Equal(got, []string{certsListCall}) {
		t.Errorf("genesis ran %q after the cancel", got)
	}
}

func TestARenewalRefusesAnEnvironmentThatIsNoName(t *testing.T) {
	t.Parallel()

	f := newCertFixture(t, certsServerOnly)
	f.work.genesis.env = "lab ocf"

	f.refusedWith(codeCertsRequest, "names no Genesis environment")
}

func newIssueFixture(t *testing.T, paths string) *certFixture {
	t.Helper()

	f := newCertFixture(t, paths)
	f.work.verb = certificatesIssue()
	f.work.genesis.step = verbCertificatesIssue

	return f
}

func TestAMissingCertificateIsIssued(t *testing.T) {
	t.Parallel()

	f := newIssueFixture(t, certsServerOnly)
	f.drop("certs/server")
	f.put("after", "certs/server", f.renewed("server", f.server).secret(t))

	code, lines, err := f.run()
	must(t, err)

	if code != 0 || !hasLine(lines, "certs/server is issued") || !slices.Contains(lines, "step_finished genesis.certificates-issue succeeded Issued 1 certificate.") {
		t.Errorf("exit %d with %q", code, lines)
	}

	if got, want := f.calls(), []string{certsListCall, certsIssueCall + "certs/server"}; !slices.Equal(got, want) {
		t.Errorf("genesis ran %q, want %q", got, want)
	}
}

func TestAnIssueRefusesWhatItWouldReplaceOrCannotSign(t *testing.T) {
	t.Parallel()

	f := newIssueFixture(t, "certs/server,certs/client")
	f.drop("certs/server")
	f.refusedWith(codeCertsRefused, "certs/client can't be issued, because the vault already holds something", certsListCall)

	f = newIssueFixture(t, certsServerOnly)
	f.put("vault", "certs/server", map[string]string{"note": "kept by hand"})
	f.refusedWith(codeCertsRefused, "certs/server can't be issued, because the vault already holds something", certsListCall)

	f = newIssueFixture(t, certsServerOnly)
	f.vault.deny = certsBase + "certs/server"

	f.refusedWith(codeCertsRefused, "didn't say whether anything is there", certsListCall)

	f = newIssueFixture(t, certsServerOnly)
	f.drop("certs/server")
	f.drop("certs/ca")
	f.refusedWith(codeCertsCA, "certs/ca can't sign: nothing is there", certsListCall)

	f = newIssueFixture(t, "certs/ca")
	f.drop("certs/ca")
	f.refusedWith(codeCertsRefused, "certs/ca is a CA", certsListCall)

	newIssueFixture(t, "").refusedWith(codeCertsRequest, "names no certificate")
}

func TestAnIssueReportsACertificateThatIsStillMissing(t *testing.T) {
	t.Parallel()

	f := newIssueFixture(t, certsServerOnly)
	f.drop("certs/server")

	code, lines, err := f.run()
	must(t, err)

	if code != 1 || !hasLine(lines, "failed "+codeCertsUnfinished) || !hasLine(lines, "stderr: ", "certs/server was not issued") {
		t.Errorf("exit %d with %q", code, lines)
	}
}

func TestAVerbProcessGetsTheCertificatePaths(t *testing.T) {
	t.Parallel()

	if got := passedEnv(map[string]string{envCertificatePaths: "certs/a"}); !slices.Equal(got, []string{envCertificatePaths + "=certs/a"}) {
		t.Errorf("passed %q", got)
	}
}

// A KV v2 vault answers for a deleted secret with its metadata and no data.
func TestADeletedCertificateIsMissing(t *testing.T) {
	t.Parallel()

	f := newCertFixture(t, "certs/client")
	deleted := []byte(`{"data": null, "metadata": {"version": 2, "deletion_time": "2026-12-25T00:00:00Z"}}`)
	must(t, os.WriteFile(filepath.Join(f.dir, "vault", certsBase+"certs/client.json"), deleted, 0o600))

	_, err := readCertificate(f.vault, certsBase+"certs/client")
	if !errors.Is(err, vault.ErrSecretNotFound) {
		t.Fatalf("a deleted certificate reads as %v", err)
	}
}
