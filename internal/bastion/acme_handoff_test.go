package bastion

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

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

func (f *acmeFakeVault) Delete(path, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.data[path], key)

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

const acmeTestTerms = "https://acme.example/terms-2026.pdf"

// acmeHandoffRun is one close of an ACME bloc's build, with the terms
// accepter, the wait, and the browser faked.
type acmeHandoffRun struct {
	store   *acmeFakeVault
	out     bytes.Buffer
	logs    *observer.ObservedLogs
	accepts []string
	roots   []*x509.CertPool
	waits   []firstrunready.Options
	opened  []string

	acceptErr error
	waitErr   error
}

func newACMEHandoffRun(t *testing.T, consent bool, exodusCA bool) *acmeHandoffRun {
	t.Helper()

	store := newACMEFakeVault()
	store.data[vault.FirstRunCodePath(summaryBloc)] = map[string]interface{}{
		vault.FirstRunCodeKey: summaryCode, vault.FirstRunShownKey: "false",
	}
	store.data[vault.FirstRunPublicPath(summaryBloc)] = map[string]interface{}{
		vault.FirstRunURLKey: handoffURL, vault.FirstRunLinkKey: handoffLink,
	}

	_, err := vault.WriteACMERecord(store, summaryBloc, vault.ACMERecord{Zone: "lab.example", ZoneID: "zone-1", AcceptTerms: consent})
	if err != nil {
		t.Fatal(err)
	}

	if exodusCA {
		putExodus(store, "lab-mgmt", "manager", handoffURL, testCAPEM(t))
	}

	store.writes = nil

	return &acmeHandoffRun{store: store}
}

func (r *acmeHandoffRun) handoff(terminal, askable bool, input string) firstRunHandoff {
	core, logs := observer.New(zapcore.DebugLevel)
	r.logs = logs

	var opens, closes int

	return firstRunHandoff{
		w:        &r.out,
		log:      zap.New(core).Sugar(),
		bloc:     summaryBloc,
		terminal: terminal,
		in:       strings.NewReader(input),
		askable:  askable,
		open:     opener(r.store, nil, &opens, &closes),
		ca:       func() string { return "" },
		options:  firstrunready.Options{},
		wait: func(ctx context.Context, _ firstrunready.Target, opts firstrunready.Options) error {
			r.waits = append(r.waits, opts)

			if opts.Terms != nil {
				err := opts.Terms(ctx, acmeTestTerms)
				if err != nil {
					return err
				}
			}

			return r.waitErr
		},
		browse: func(_ context.Context, link string) error {
			r.opened = append(r.opened, link)

			return nil
		},
		accept: func(_ context.Context, address string, roots *x509.CertPool, code, terms string) error {
			if code != summaryCode {
				return errors.New("signed with another code")
			}

			r.accepts = append(r.accepts, address+" "+terms)
			r.roots = append(r.roots, roots)

			return r.acceptErr
		},
		operator: func() string { return "ops@bastion" },
		now:      func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) },
	}
}

func (r *acmeHandoffRun) leaf(key string) interface{} {
	return r.store.data[vault.ACMEConfigPath(summaryBloc)][key]
}

func (r *acmeHandoffRun) logged() string {
	var b strings.Builder

	for _, entry := range r.logs.All() {
		b.WriteString(entry.Message)

		for k, v := range entry.ContextMap() {
			fmt.Fprintf(&b, " %s=%v", k, v)
		}

		b.WriteString("\n")
	}

	return b.String()
}

func (r *acmeHandoffRun) assertNoCode(t *testing.T) {
	t.Helper()

	assertNoCodeIn(t, "output", r.out.String())
	assertNoCodeIn(t, "log", r.logged())
}

func (r *acmeHandoffRun) assertRecorded(t *testing.T) {
	t.Helper()

	if r.leaf(vault.ACMEKeyTermsAccepted) != acmeTestTerms || r.leaf(vault.ACMEKeyTermsAcceptedBy) != "ops@bastion" ||
		r.leaf(vault.ACMEKeyTermsAcceptedAt) != "2026-11-30T12:00:00Z" {
		t.Fatalf("the acme leaf records %v, %v, %v", r.leaf(vault.ACMEKeyTermsAccepted),
			r.leaf(vault.ACMEKeyTermsAcceptedBy), r.leaf(vault.ACMEKeyTermsAcceptedAt))
	}
}

func TestACMEHandoffAcceptsOnConsentAndOpensOnceTrusted(t *testing.T) {
	t.Parallel()

	r := newACMEHandoffRun(t, true, true)
	r.handoff(true, false, "").run(context.Background())

	if len(r.accepts) != 1 || r.accepts[0] != handoffURL+" "+acmeTestTerms || r.roots[0] == nil {
		t.Fatalf("accepted %v, want the terms once at the managing system with the deployment CA", r.accepts)
	}

	if len(r.waits) != 1 || r.waits[0].StatusRoots == nil || r.waits[0].Terms == nil {
		t.Fatal("the wait didn't get the deployment CA for the status and the terms step")
	}

	r.assertRecorded(t)

	out := r.out.String()
	if !strings.Contains(out, "Accepted the ACME directory's terms at "+acmeTestTerms+" on the bloc config's acme.accept_terms") ||
		!strings.Contains(out, "Opened the managing system's first sign-in") || strings.Contains(out, "[y/N]") {
		t.Fatalf("printed %q", out)
	}

	if len(r.opened) != 1 || r.store.data[vault.FirstRunCodePath(summaryBloc)][vault.FirstRunShownKey] != "true" {
		t.Fatalf("opened %d links, want one and the code marked shown", len(r.opened))
	}

	r.assertNoCode(t)
}

func TestACMEHandoffAsksWithoutConsent(t *testing.T) {
	t.Parallel()

	r := newACMEHandoffRun(t, false, true)
	r.handoff(true, true, "yes\n").run(context.Background())

	out := r.out.String()
	if !strings.Contains(out, acmeTestTerms) || !strings.Contains(out, "[y/N]") || !strings.Contains(out, "on your answer") {
		t.Fatalf("printed %q, want the link, the question, and the answer recorded", out)
	}

	if len(r.accepts) != 1 || len(r.opened) != 1 {
		t.Fatalf("accepted %d times and opened %d links, want one each", len(r.accepts), len(r.opened))
	}

	r.assertRecorded(t)
	r.assertNoCode(t)
}

func TestACMEHandoffLeavesTheCodeUnshownWhenTheTermsArentAccepted(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		terminal, askable bool
		input             string
		wantWait          bool
	}{
		"declined at the prompt":    {terminal: true, askable: true, input: "n\n", wantWait: true},
		"no answer":                 {terminal: true, askable: true, input: "", wantWait: true},
		"no terminal to ask on":     {terminal: true, askable: false},
		"no terminal at all":        {terminal: false, askable: false},
		"output only, input a pipe": {terminal: false, askable: true},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newACMEHandoffRun(t, false, true)
			r.handoff(c.terminal, c.askable, c.input).run(context.Background())

			if len(r.accepts) != 0 || len(r.opened) != 0 || (len(r.waits) != 0) != c.wantWait {
				t.Fatalf("accepted %d, opened %d, waited %d", len(r.accepts), len(r.opened), len(r.waits))
			}

			out := r.out.String()
			if !strings.Contains(out, "\n  ocfp first-run accept-terms --bloc lab\n") || !strings.Contains(out, "stays unshown") {
				t.Fatalf("printed %q, want the one command and the code left unshown", out)
			}

			if r.store.data[vault.FirstRunCodePath(summaryBloc)][vault.FirstRunShownKey] != "false" {
				t.Fatal("the code was marked shown")
			}

			if r.leaf(vault.ACMEKeyTermsAccepted) != nil {
				t.Fatal("an acceptance was recorded")
			}

			r.assertNoCode(t)
		})
	}
}

func TestACMEHandoffAcceptsWithoutATerminalOnConsent(t *testing.T) {
	t.Parallel()

	r := newACMEHandoffRun(t, true, true)
	r.handoff(false, false, "").run(context.Background())

	if len(r.accepts) != 1 || len(r.opened) != 0 {
		t.Fatalf("accepted %d times and opened %d links, want one acceptance and nothing opened", len(r.accepts), len(r.opened))
	}

	r.assertRecorded(t)

	if r.store.data[vault.FirstRunCodePath(summaryBloc)][vault.FirstRunShownKey] != "false" {
		t.Fatal("the code was marked shown without a terminal")
	}

	if strings.Contains(r.out.String(), "accept-terms") {
		t.Fatalf("printed %q, want no command after an acceptance", r.out.String())
	}

	r.assertNoCode(t)
}

func TestACMEHandoffFallsBackWhenTheAcceptanceFails(t *testing.T) {
	t.Parallel()

	r := newACMEHandoffRun(t, true, true)
	r.acceptErr = &firstrun.Error{Code: firstrunready.CodeServerKeyChanged, Detail: "the core's key changed"}
	r.handoff(true, false, "").run(context.Background())

	out := r.out.String()
	if len(r.opened) != 0 || strings.Count(out, summaryCode) != 1 {
		t.Fatalf("opened %d links and printed %q, want the code shown once and nothing opened", len(r.opened), out)
	}

	if !strings.Contains(out, "the core's key changed") || !strings.Contains(out, "ocfp first-run accept-terms --bloc lab") {
		t.Fatalf("printed %q, want the refusal and the command", out)
	}

	if r.leaf(vault.ACMEKeyTermsAccepted) != nil {
		t.Fatal("a failed acceptance was recorded")
	}

	assertNoCodeIn(t, "log", r.logged())
}

func TestACMEHandoffSaysWhyWithoutTheDeploymentCA(t *testing.T) {
	t.Parallel()

	r := newACMEHandoffRun(t, true, false)
	r.waitErr = &firstrun.Error{Code: firstrunready.CodeLinkUntrusted, Detail: "the certificate does not verify"}
	r.handoff(true, false, "").run(context.Background())

	out := r.out.String()
	if len(r.accepts) != 0 || !strings.Contains(out, "secret/exodus/") || !strings.Contains(out, "ocfp first-run accept-terms --bloc lab") {
		t.Fatalf("accepted %d times and printed %q, want the missing CA named and the command", len(r.accepts), out)
	}

	if len(r.waits) != 1 || r.waits[0].Terms != nil {
		t.Fatal("the wait ran a terms step that can't verify the managing system")
	}

	if strings.Count(out, summaryCode) != 1 {
		t.Fatal("the code wasn't shown once as the fallback")
	}
}

func TestACMEHandoffPrintsTheWaitsCodesOnce(t *testing.T) {
	t.Parallel()

	r := newACMEHandoffRun(t, true, true)
	h := r.handoff(true, false, "")
	h.wait = func(_ context.Context, _ firstrunready.Target, opts firstrunready.Options) error {
		for range 3 {
			opts.Waiting("pending (TLS_CERTIFICATE_PENDING, TLS_DNS_CREDENTIAL_REFUSED)")
		}

		return &firstrun.Error{Code: firstrunready.CodeWaitTimedOut, Detail: "the wait ran out"}
	}
	h.run(context.Background())

	if strings.Count(r.out.String(), "TLS_DNS_CREDENTIAL_REFUSED") != 1 {
		t.Fatalf("printed %q, want the codes once", r.out.String())
	}
}
