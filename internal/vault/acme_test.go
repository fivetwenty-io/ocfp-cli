package vault

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// acmeFakeVault adds Delete to the first-run fake, so the acme leaf's
// writes and removals can both be counted.
type acmeFakeVault struct {
	*firstRunFakeVault

	deletes []string
}

func newACMEFakeVault() *acmeFakeVault {
	return &acmeFakeVault{firstRunFakeVault: newFirstRunFakeVault()}
}

func (f *acmeFakeVault) Delete(path, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.data[path], key)
	f.deletes = append(f.deletes, path+":"+key)

	return nil
}

const acmeTestLeaf = "secret/config/lab/mgmt/acme"

func TestACMEPaths(t *testing.T) {
	t.Parallel()

	for got, want := range map[string]string{
		ACMEConfigPath("lab"):         acmeTestLeaf,
		DNSChallengeTokenPath("lab"):  "secret/lab-operator/dns-challenge",
		DNSChallengeCredential("lab"): "secret/lab-operator/dns-challenge:token",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}

	if !strings.HasPrefix(ACMEConfigPath("lab"), strings.TrimSuffix(FirstRunPublicPath("lab"), FirstRunLeaf)) {
		t.Errorf("the acme leaf must sit beside the first-run public leaf")
	}
}

// TestWriteACMERecordWritesEveryKey checks a first write, and that the
// leaf names the token's location but never holds a token.
func TestWriteACMERecordWritesEveryKey(t *testing.T) {
	t.Parallel()

	store := newACMEFakeVault()

	changed, err := WriteACMERecord(store, "lab", ACMERecord{
		Zone: "example.test", ZoneID: "0123456789abcdef0123456789abcdef",
		Directory: "https://acme-staging-v02.api.letsencrypt.org/directory", AcceptTerms: true,
	})
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}

	want := map[string]string{
		ACMEKeySource:       "acme",
		ACMEKeyProvider:     "cloudflare",
		ACMEKeyZone:         "example.test",
		ACMEKeyZoneID:       "0123456789abcdef0123456789abcdef",
		ACMEKeyCredential:   "secret/lab-operator/dns-challenge:token",
		ACMEKeyDirectory:    "https://acme-staging-v02.api.letsencrypt.org/directory",
		ACMEKeyTermsConsent: "accept",
	}

	for key, value := range want {
		if got := store.get(acmeTestLeaf, key); got != value {
			t.Errorf("%s = %v, want %q", key, got, value)
		}
	}

	if n := len(store.data[acmeTestLeaf]); n != len(want) {
		t.Errorf("the leaf holds %d keys, want %d", n, len(want))
	}
}

// TestWriteACMERecordRerunWritesNothing checks that a second run with the
// same record leaves the leaf alone.
func TestWriteACMERecordRerunWritesNothing(t *testing.T) {
	t.Parallel()

	store := newACMEFakeVault()
	rec := ACMERecord{Zone: "example.test", ZoneID: "zone-abc", AcceptTerms: true}

	if _, err := WriteACMERecord(store, "lab", rec); err != nil {
		t.Fatal(err)
	}

	before := store.writeCount()

	changed, err := WriteACMERecord(store, "lab", rec)
	if err != nil || changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}

	if store.writeCount() != before || len(store.deletes) != 0 {
		t.Errorf("a rerun with the same record wrote to the vault")
	}
}

// TestWriteACMERecordKeepsTheTermsAcceptance checks that populate keeps
// the keys the bloc build records, and removes the consent and the
// directory once the config drops them.
func TestWriteACMERecordKeepsTheTermsAcceptance(t *testing.T) {
	t.Parallel()

	store := newACMEFakeVault()

	_, err := WriteACMERecord(store, "lab", ACMERecord{
		Zone: "example.test", ZoneID: "zone-abc", Directory: "https://acme.test/directory", AcceptTerms: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	store.put(acmeTestLeaf, ACMEKeyTermsAccepted, "https://acme.test/terms")
	store.put(acmeTestLeaf, ACMEKeyTermsAcceptedBy, "operator")
	store.put(acmeTestLeaf, ACMEKeyTermsAcceptedAt, "2026-11-30T12:00:00Z")

	changed, err := WriteACMERecord(store, "lab", ACMERecord{Zone: "example.test", ZoneID: "zone-new"})
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}

	if got := store.get(acmeTestLeaf, ACMEKeyZoneID); got != "zone-new" {
		t.Errorf("zone_id = %v", got)
	}

	for _, key := range []string{ACMEKeyTermsConsent, ACMEKeyDirectory} {
		if _, ok := store.data[acmeTestLeaf][key]; ok {
			t.Errorf("%s should be gone", key)
		}
	}

	for _, key := range []string{ACMEKeyTermsAccepted, ACMEKeyTermsAcceptedBy, ACMEKeyTermsAcceptedAt} {
		if store.get(acmeTestLeaf, key) == nil {
			t.Errorf("%s was removed, but populate doesn't own it", key)
		}
	}
}

func TestWriteACMERecordRefusals(t *testing.T) {
	t.Parallel()

	good := ACMERecord{Zone: "example.test", ZoneID: "zone-abc"}

	if _, err := WriteACMERecord(nil, "lab", good); !errors.Is(err, ErrFirstRunNoVault) {
		t.Errorf("nil vault: %v", err)
	}

	if _, err := WriteACMERecord(newACMEFakeVault(), "a/b", good); !errors.Is(err, ErrFirstRunBlocInvalid) {
		t.Errorf("bad bloc: %v", err)
	}

	for _, rec := range []ACMERecord{
		{Zone: "", ZoneID: "zone-abc"},
		{Zone: "example.test", ZoneID: ""},
		{Zone: "example.test", ZoneID: "zone abc"},
		{Zone: "example.test", ZoneID: "zone/abc"},
		{Zone: "example.test", ZoneID: strings.Repeat("a", 65)},
	} {
		store := newACMEFakeVault()
		if _, err := WriteACMERecord(store, "lab", rec); !errors.Is(err, ErrACMERecordInvalid) {
			t.Errorf("%+v: %v", rec, err)
		}

		if store.writeCount() != 0 {
			t.Errorf("%+v: a refused record was written", rec)
		}
	}
}

func TestWriteACMERecordReportsAWriteFailure(t *testing.T) {
	t.Parallel()

	store := newACMEFakeVault()
	store.writeErr[acmeTestLeaf] = errors.New("sealed")

	_, err := WriteACMERecord(store, "lab", ACMERecord{Zone: "example.test", ZoneID: "zone-abc"})
	if err == nil || !strings.Contains(err.Error(), acmeTestLeaf) {
		t.Errorf("err = %v", err)
	}
}

// TestACMEFilesNeverNameTheManagingSystem searches the leaf's files for
// the managing system's name, which the open CLI never uses. The name is
// spelled from code points so that this file never holds it.
func TestACMEFilesNeverNameTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})

	for _, path := range []string{"acme.go", "acme_test.go"} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(strings.ToLower(string(b)), name) {
			t.Errorf("%s holds the managing system's name", path)
		}
	}
}

func TestReadACMEStateReadsTheLeaf(t *testing.T) {
	t.Parallel()

	store := newACMEFakeVault()

	state, err := ReadACMEState(store, "lab")
	if err != nil || state.Source != "" || state.Consent || state.TermsAccepted != "" {
		t.Fatalf("an absent leaf read as %+v, %v; want the zero state", state, err)
	}

	_, err = WriteACMERecord(store, "lab", ACMERecord{
		Zone: "example.test", ZoneID: "zone-abc", Directory: "https://acme.test/directory", AcceptTerms: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	store.put(acmeTestLeaf, ACMEKeyTermsAccepted, "https://acme.test/terms")

	state, err = ReadACMEState(store, "lab")
	if err != nil {
		t.Fatal(err)
	}

	want := ACMEState{
		Source: ACMESourceACME, Directory: "https://acme.test/directory", Consent: true,
		TermsAccepted: "https://acme.test/terms",
	}
	if state != want {
		t.Fatalf("state = %+v, want %+v", state, want)
	}
}

func TestReadACMEStateNamesAKeyOfTheWrongType(t *testing.T) {
	t.Parallel()

	store := newACMEFakeVault()
	store.put(acmeTestLeaf, ACMEKeySource, 42)

	_, err := ReadACMEState(store, "lab")
	if !errors.Is(err, ErrACMELeafInvalid) || !strings.Contains(err.Error(), ACMEKeySource) {
		t.Fatalf("err = %v, want %v naming %s", err, ErrACMELeafInvalid, ACMEKeySource)
	}

	if strings.Contains(err.Error(), "42") {
		t.Fatalf("the refusal repeats the value: %v", err)
	}
}

func TestRecordACMETermsWritesTheAcceptanceAndKeepsTheRest(t *testing.T) {
	t.Parallel()

	store := newACMEFakeVault()

	_, err := WriteACMERecord(store, "lab", ACMERecord{Zone: "example.test", ZoneID: "zone-abc", AcceptTerms: true})
	if err != nil {
		t.Fatal(err)
	}

	at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.FixedZone("x", 3600))

	err = RecordACMETerms(store, "lab", ACMETermsRecord{Terms: " https://acme.test/terms ", By: "ops@bastion", At: at})
	if err != nil {
		t.Fatal(err)
	}

	for key, want := range map[string]string{
		ACMEKeyTermsAccepted:   "https://acme.test/terms",
		ACMEKeyTermsAcceptedBy: "ops@bastion",
		ACMEKeyTermsAcceptedAt: "2026-11-30T11:00:00Z",
		ACMEKeyZoneID:          "zone-abc",
		ACMEKeyTermsConsent:    ACMETermsConsentAccept,
	} {
		if got := store.get(acmeTestLeaf, key); got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}

	// A rerun with no new terms writes nothing.
	writes := store.writeCount()

	err = RecordACMETerms(store, "lab", ACMETermsRecord{Terms: "https://acme.test/terms", By: "ops@bastion", At: at})
	if err != nil || store.writeCount() != writes {
		t.Fatalf("a rerun wrote again: err=%v writes %d then %d", err, writes, store.writeCount())
	}
}

func TestRecordACMETermsRefusals(t *testing.T) {
	t.Parallel()

	at := time.Now()

	for name, c := range map[string]struct {
		bloc string
		rec  ACMETermsRecord
		want error
	}{
		"no terms":       {"lab", ACMETermsRecord{By: "ops", At: at}, ErrACMETermsRecordInvalid},
		"no operator":    {"lab", ACMETermsRecord{Terms: "https://acme.test/terms", At: at}, ErrACMETermsRecordInvalid},
		"no time":        {"lab", ACMETermsRecord{Terms: "https://acme.test/terms", By: "ops"}, ErrACMETermsRecordInvalid},
		"a bad bloc":     {"a/b", ACMETermsRecord{Terms: "https://acme.test/terms", By: "ops", At: at}, ErrFirstRunBlocInvalid},
		"a control byte": {"lab", ACMETermsRecord{Terms: "https://acme.test/\nterms", By: "ops", At: at}, ErrACMETermsRecordInvalid},
	} {
		store := newACMEFakeVault()

		err := RecordACMETerms(store, c.bloc, c.rec)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}

		if store.writeCount() != 0 {
			t.Errorf("%s: wrote though it refused", name)
		}
	}
}
