package vault

import (
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
)

// testHostKeyFingerprint returns the SHA256 fingerprint of an ed25519 key
// made from a fixed seed byte.
func testHostKeyFingerprint(t *testing.T, seed byte) string {
	t.Helper()

	priv := ed25519.NewKeyFromSeed([]byte(strings.Repeat(string(rune(seed)), ed25519.SeedSize)))

	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}

	return ssh.FingerprintSHA256(pub)
}

func TestBastionRecordPath(t *testing.T) {
	t.Parallel()

	if got, want := BastionRecordPath("lab"), "secret/config/lab/mgmt/bastion"; got != want {
		t.Fatalf("BastionRecordPath = %q, want %q", got, want)
	}
}

func TestCheckHostKeyFingerprint(t *testing.T) {
	t.Parallel()

	good := testHostKeyFingerprint(t, 'a')
	if err := CheckHostKeyFingerprint(good); err != nil {
		t.Fatalf("a real fingerprint was refused: %v", err)
	}

	for _, bad := range []string{
		"",
		"SHA256:",
		strings.TrimPrefix(good, "SHA256:"),
		"MD5:" + strings.TrimPrefix(good, "SHA256:"),
		"sha256:" + strings.TrimPrefix(good, "SHA256:"),
		good + "=",
		good[:len(good)-1],
		good + "A",
		"SHA256:" + strings.Repeat("!", 43),
		good + "\n",
	} {
		err := CheckHostKeyFingerprint(bad)
		if firstrun.CodeOf(err) != CodeBastionHostKeyFingerprintInvalid {
			t.Errorf("CheckHostKeyFingerprint(%q) = %v, want %s", bad, err, CodeBastionHostKeyFingerprintInvalid)
		}
	}
}

func TestRecordBastionHostKeyFingerprintWritesOnce(t *testing.T) {
	t.Parallel()

	store := newFirstRunFakeVault()
	fp := testHostKeyFingerprint(t, 'a')

	out, err := RecordBastionHostKeyFingerprint(store, "lab", fp)
	if err != nil {
		t.Fatal(err)
	}

	if !out.Wrote || out.Replaced {
		t.Fatalf("first record = %+v, want a write that replaced nothing", out)
	}

	if got := store.get(BastionRecordPath("lab"), BastionHostKeyFingerprintKey); got != fp {
		t.Fatalf("leaf holds %v, want %s", got, fp)
	}

	out, err = RecordBastionHostKeyFingerprint(store, "lab", fp)
	if err != nil {
		t.Fatal(err)
	}

	if out.Wrote {
		t.Fatal("a rerun with the same key wrote the leaf again")
	}

	if len(store.writes) != 1 {
		t.Fatalf("writes = %v, want one", store.writes)
	}

	read, err := ReadBastionHostKeyFingerprint(store, "lab")
	if err != nil || read != fp {
		t.Fatalf("ReadBastionHostKeyFingerprint = %q, %v; want %s", read, err, fp)
	}
}

func TestRecordBastionHostKeyFingerprintReplacesAChangedKey(t *testing.T) {
	t.Parallel()

	store := newFirstRunFakeVault()
	path := BastionRecordPath("lab")
	store.data[path] = map[string]interface{}{
		BastionHostKeyFingerprintKey: testHostKeyFingerprint(t, 'a'),
		"other":                      "kept",
	}

	fp := testHostKeyFingerprint(t, 'b')

	out, err := RecordBastionHostKeyFingerprint(store, "lab", fp)
	if err != nil {
		t.Fatal(err)
	}

	if !out.Wrote || !out.Replaced {
		t.Fatalf("record = %+v, want a write that replaced the old key", out)
	}

	if store.get(path, BastionHostKeyFingerprintKey) != fp || store.get(path, "other") != "kept" {
		t.Fatalf("leaf = %v, want the new key and the other key kept", store.data[path])
	}
}

func TestRecordBastionHostKeyFingerprintRefusals(t *testing.T) {
	t.Parallel()

	fp := testHostKeyFingerprint(t, 'a')

	if _, err := RecordBastionHostKeyFingerprint(nil, "lab", fp); !errors.Is(err, ErrFirstRunNoVault) {
		t.Errorf("no vault: %v", err)
	}

	store := newFirstRunFakeVault()

	for _, bloc := range []string{"", "..", "a/b", "a b"} {
		if _, err := RecordBastionHostKeyFingerprint(store, bloc, fp); !errors.Is(err, ErrFirstRunBlocInvalid) {
			t.Errorf("bloc %q: %v", bloc, err)
		}
	}

	if _, err := RecordBastionHostKeyFingerprint(store, "lab", "not a fingerprint"); firstrun.CodeOf(err) != CodeBastionHostKeyFingerprintInvalid {
		t.Errorf("bad fingerprint: %v", err)
	}

	store.readErr[BastionRecordPath("lab")] = errors.New("vault sealed")

	if _, err := RecordBastionHostKeyFingerprint(store, "lab", fp); err == nil {
		t.Error("an unreadable leaf was written over")
	}

	delete(store.readErr, BastionRecordPath("lab"))
	store.writeErr[BastionRecordPath("lab")] = errors.New("permission denied")

	if _, err := RecordBastionHostKeyFingerprint(store, "lab", fp); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("a failed write was not reported: %v", err)
	}

	if len(store.writes) != 0 {
		t.Fatalf("refusals wrote %v", store.writes)
	}
}

func TestReadBastionHostKeyFingerprintRefusesNonText(t *testing.T) {
	t.Parallel()

	store := newFirstRunFakeVault()
	store.data[BastionRecordPath("lab")] = map[string]interface{}{BastionHostKeyFingerprintKey: 42}

	if _, err := ReadBastionHostKeyFingerprint(store, "lab"); firstrun.CodeOf(err) != CodeBastionHostKeyFingerprintInvalid {
		t.Fatalf("non-text value: %v", err)
	}

	empty, err := ReadBastionHostKeyFingerprint(newFirstRunFakeVault(), "lab")
	if err != nil || empty != "" {
		t.Fatalf("empty vault = %q, %v", empty, err)
	}
}
