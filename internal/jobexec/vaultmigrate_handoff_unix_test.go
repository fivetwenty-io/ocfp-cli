//go:build unix

package jobexec

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// testHandoffPath is where the handoff of the test's vault goes.
const testHandoffPath = testVaultSecrets + "/vault/seal/handoff"

// testHolderKeys is the serialized private key of each of three holder
// keypairs for the package's tests, made once. An entity is mutable, and
// serializing or opening with it signs and decrypts in place, so each
// test reads its own copy from these bytes and never shares one entity.
//
//nolint:gochecknoglobals // three holder keypairs for the package's tests, made once
var testHolderKeys = sync.OnceValues(func() ([][]byte, error) {
	var out [][]byte

	for i := range 3 {
		n := strconv.Itoa(i + 1)

		e, err := openpgp.NewEntity("Holder "+n, "", "holder"+n+"@example.invalid", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
		if err != nil {
			return nil, err //nolint:wrapcheck // a test's keys
		}

		var buf bytes.Buffer

		if err := e.SerializePrivate(&buf, nil); err != nil {
			return nil, err //nolint:wrapcheck // a test's keys
		}

		out = append(out, buf.Bytes())
	}

	return out, nil
})

func testHolder(t *testing.T, i int) *openpgp.Entity {
	t.Helper()

	all, err := testHolderKeys()
	must(t, err)

	e, err := openpgp.ReadEntity(packet.NewReader(bytes.NewReader(all[i])))
	must(t, err)

	return e
}

// testHolderFiles writes the armored public keys of the test holders at
// idx, in that order, and returns their paths.
func testHolderFiles(t *testing.T, idx ...int) []string {
	t.Helper()

	dir := t.TempDir()

	out := make([]string, 0, len(idx))

	for n, i := range idx {
		var buf bytes.Buffer

		w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
		must(t, err)
		must(t, testHolder(t, i).Serialize(w))
		must(t, w.Close())

		p := filepath.Join(dir, "holder-"+strconv.Itoa(n+1)+".asc")
		must(t, os.WriteFile(p, buf.Bytes(), 0o600))

		out = append(out, p)
	}

	return out
}

// openShare opens a sealed share with the private key of holder i.
func openShare(t *testing.T, sealed any, i int) string {
	t.Helper()

	s, ok := sealed.(string)
	if !ok {
		t.Fatalf("the sealed share is %T", sealed)
	}

	raw, err := base64.StdEncoding.DecodeString(s)
	must(t, err)

	md, err := openpgp.ReadMessage(bytes.NewReader(raw), openpgp.EntityList{testHolder(t, i)}, nil, nil)
	must(t, err)

	out, err := io.ReadAll(md.UnverifiedBody)
	must(t, err)

	return string(out)
}

func fingerprintOf(t *testing.T, i int) string {
	t.Helper()

	return strings.ToUpper(hex.EncodeToString(testHolder(t, i).PrimaryKey.Fingerprint))
}

// handoffMarkerOf reads the handoff marker in the env's state directory,
// and reports whether there is one.
func handoffMarkerOf(t *testing.T, f *migrateFake) ([]byte, bool) {
	t.Helper()

	found, err := filepath.Glob(filepath.Join(f.state, "vault", "*", migrateHandoffMarkerName))
	must(t, err)

	if len(found) == 0 {
		return nil, false
	}

	data, err := os.ReadFile(found[0]) //nolint:gosec // the test's own state
	must(t, err)

	return data, true
}

func TestVaultMigrateHandsEachShareToItsHolder(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	f.threshold = 2 // the bloc config names the vault's own threshold

	code, recs, raw := runMigrate(t, f)
	if code != 0 || !slices.Equal(recs.steps(), migrateStepsAll) {
		t.Fatalf("migrate = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	h := f.to.data[testHandoffPath]

	for i, want := range []string{testShareOne, testShareTwo} {
		n := strconv.Itoa(i + 1)

		if openShare(t, h["share"+n], i) != want {
			t.Errorf("share%s does not open to its share with holder %s's key", n, n)
		}

		if h["fingerprint"+n] != fingerprintOf(t, i) || h["holder"+n] != "Holder "+n+" <holder"+n+"@example.invalid>" {
			t.Errorf("holder %s is recorded as %v %v", n, h["holder"+n], h["fingerprint"+n])
		}
	}

	if h["threshold"] != "2" || h["shares"] != "2" || h["handed_off_at"] == nil {
		t.Errorf("the handoff records %v", h)
	}

	for k, v := range h {
		s, _ := v.(string)
		if strings.Contains(s, testShareOne) || strings.Contains(s, testShareTwo) {
			t.Errorf("the handoff's %s holds a plain share", k)
		}
	}

	marker, ok := handoffMarkerOf(t, f)
	if !ok {
		t.Fatal("no handoff marker was recorded")
	}

	var m handoffMarker
	must(t, json.Unmarshal(marker, &m))

	if m.Path != testHandoffPath || m.Shares != 2 || m.Threshold != 2 ||
		!slices.Equal(m.Fingerprints, []string{fingerprintOf(t, 0), fingerprintOf(t, 1)}) {
		t.Errorf("the marker records %+v", m)
	}

	wantNoSecret(t, "the handoff marker", marker, true)
	wantProgress(t, recs, "seal-handoff", "holders=2")
	wantNoSecret(t, "the job's records", raw, false)

	if got := f.from.writes(); len(got) != 0 {
		t.Errorf("the inception vault was written: %v", got)
	}
}

func TestVaultMigrateHandoffRerunWritesNothing(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	runMigrate(t, f)

	before := f.to.writes()
	first := f.to.value(testHandoffPath, "share1")

	code, recs, _ := rerunMigrate(t, f)
	if code != 0 || !slices.Equal(recs.steps(), migrateStepsAll) {
		t.Fatalf("rerun = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	if got := f.to.writes(); !slices.Equal(got, before) {
		t.Errorf("the rerun wrote %v", got[len(before):])
	}

	if f.to.value(testHandoffPath, "share1") != first {
		t.Error("the rerun sealed the shares again")
	}
}

// afterPreflight makes change once the preflight has checked the holders, as
// the last step reads them again.
func (f *migrateFake) afterPreflight(change func()) {
	inner, calls := f.v.holders, 0

	f.v.holders = func(bloc string) ([]string, int, error) {
		calls++
		if calls == 2 {
			change()
		}

		return inner(bloc)
	}
}

func TestVaultMigrateHandoffResumesAfterTheMove(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	f.afterPreflight(func() { f.holders = testHolderFiles(t, 0) })

	code, recs, _ := runMigrate(t, f)
	if code == 0 || refusedWith(recs) != codeMigrateHoldersInvalid || !f.marker {
		t.Fatalf("migrate = %d, %s, marker %v", code, refusedWith(recs), f.marker)
	}

	// The bloc has moved, so a rerun without holders still checks the move
	// before it refuses the handoff.
	f.holders = nil

	code, recs, _ = rerunMigrate(t, f)
	if code == 0 || refusedWith(recs) != codeMigrateNoHolders || !slices.Equal(recs.steps(), failedAt("seal-handoff")) {
		t.Fatalf("rerun = %d, %s, steps %v", code, refusedWith(recs), recs.steps())
	}

	f.holders = testHolderFiles(t, 1, 2)

	code, recs, _ = rerunMigrate(t, f)
	if code != 0 || !slices.Equal(recs.steps(), migrateStepsAll) {
		t.Fatalf("rerun = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	if openShare(t, f.to.value(testHandoffPath, "share1"), 1) != testShareOne ||
		openShare(t, f.to.value(testHandoffPath, "share2"), 2) != testShareTwo {
		t.Error("the shares were not sealed to the holders named on the rerun")
	}
}

// A bloc with no recorded holders would copy every secret and only then find
// that nobody can get an unseal share, so it stops before it copies or writes
// anything.
func TestVaultMigrateNeedsHoldersBeforeItCopies(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		holders func(string) ([]string, int, error)
		code    string
		says    []string
	}{
		"none recorded": {
			func(string) ([]string, int, error) { return nil, 0, nil },
			"VAULT_MIGRATE_HOLDERS_NOT_SET", []string{"this run copied nothing", verbVaultHoldersSet, "run the migration again"},
		},
		"not readable": {
			func(string) ([]string, int, error) { return nil, 0, errors.New("seal_holders is not a list") },
			"VAULT_MIGRATE_HOLDERS_UNUSABLE", []string{"seal_holders is not a list", "this run copied nothing"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := migrateFakeWith(t)
			f.v.holders = c.holders

			code, recs, raw := runMigrate(t, f)
			if code == 0 || refusedWith(recs) != c.code || !slices.Equal(recs.steps(), failedAt("preflight")) {
				t.Fatalf("migrate = %d, %s, steps %v, logs %v", code, refusedWith(recs), recs.steps(), recs.logs)
			}

			for _, want := range c.says {
				if !bytes.Contains(raw, []byte(want)) {
					t.Errorf("the job's records lack %q", want)
				}
			}

			if got := append(f.from.writes(), f.to.writes()...); len(got) != 0 {
				t.Errorf("the refused run wrote %v", got)
			}

			if f.marker || f.alias(t, "openbao") != testInceptionTarget || len(f.commits) != 0 {
				t.Errorf("the refused run moved the bloc: marker %v, repository on %s, commits %v", f.marker, f.alias(t, "openbao"), f.commits)
			}

			wantNoSecret(t, "the job's records", raw, false)
		})
	}
}

func TestVaultMigrateHandoffRefusesNewHolders(t *testing.T) {
	t.Parallel()

	f := migrateFakeWith(t)
	runMigrate(t, f)

	first := f.to.value(testHandoffPath, "share1")
	f.holders = testHolderFiles(t, 1, 2)

	code, recs, _ := rerunMigrate(t, f)
	if code == 0 || refusedWith(recs) != codeMigrateHandoffChanged || !slices.Equal(recs.steps(), failedAt("seal-handoff")) {
		t.Fatalf("rerun = %d, %s, steps %v", code, refusedWith(recs), recs.steps())
	}

	if f.to.value(testHandoffPath, "share1") != first {
		t.Error("the handoff to the first holders was overwritten")
	}
}

// unusableHolders are the ways that recorded holders can be wrong.
func unusableHolders() map[string]func(t *testing.T, f *migrateFake) {
	return map[string]func(t *testing.T, f *migrateFake){
		"too few":      func(t *testing.T, f *migrateFake) { f.holders = testHolderFiles(t, 0) },       //nolint:thelper // a case's setup
		"too many":     func(t *testing.T, f *migrateFake) { f.holders = testHolderFiles(t, 0, 1, 2) }, //nolint:thelper // a case's setup
		"a threshold":  func(_ *testing.T, f *migrateFake) { f.threshold = 1 },                         //nolint:thelper // a case's setup
		"the same key": func(t *testing.T, f *migrateFake) { f.holders = testHolderFiles(t, 0, 0) },    //nolint:thelper // a case's setup
		"private key":  func(t *testing.T, f *migrateFake) { f.holders = privateHolderFiles(t) },       //nolint:thelper // a case's setup
		"no file": func(t *testing.T, f *migrateFake) { //nolint:thelper // a case's setup
			f.holders = []string{filepath.Join(t.TempDir(), "absent.asc"), testHolderFiles(t, 1)[0]}
		},
	}
}

// privateHolderFiles writes a private key where the first holder's public key
// belongs.
func privateHolderFiles(t *testing.T) []string {
	t.Helper()

	var buf bytes.Buffer

	w, err := armor.Encode(&buf, openpgp.PrivateKeyType, nil)
	must(t, err)
	must(t, testHolder(t, 0).SerializePrivateWithoutSigning(w, nil))
	must(t, w.Close())

	p := filepath.Join(t.TempDir(), "private.asc")
	must(t, os.WriteFile(p, buf.Bytes(), 0o600))

	return []string{p, testHolderFiles(t, 1)[0]}
}

// Holders that the last step would refuse stop the run before it copies or
// writes anything.
func TestVaultMigrateRefusesUnusableHoldersBeforeItCopies(t *testing.T) {
	t.Parallel()

	for name, setup := range unusableHolders() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := migrateFakeWith(t)
			setup(t, f)

			code, recs, raw := runMigrate(t, f)
			if code == 0 || refusedWith(recs) != "VAULT_MIGRATE_HOLDERS_UNUSABLE" || !slices.Equal(recs.steps(), failedAt("preflight")) {
				t.Fatalf("migrate = %d, %s, steps %v, logs %v", code, refusedWith(recs), recs.steps(), recs.logs)
			}

			if got := append(f.from.writes(), f.to.writes()...); len(got) != 0 || f.marker || f.alias(t, "openbao") != testInceptionTarget {
				t.Errorf("the refused run wrote %v, marker %v, repository on %s", got, f.marker, f.alias(t, "openbao"))
			}

			if !bytes.Contains(raw, []byte("this run copied nothing")) {
				t.Error("the refusal does not say that nothing was copied")
			}

			wantNoSecret(t, "the job's records", raw, false)

			if bytes.Contains(raw, []byte("PGP PRIVATE KEY")) {
				t.Error("the job's records carry key material")
			}
		})
	}
}

// The last step makes the same checks again, since the holders can change
// while the job copies.
func TestVaultMigrateHandoffRefusals(t *testing.T) {
	t.Parallel()

	type refusal struct {
		setup func(t *testing.T, f *migrateFake)
		code  string
	}

	cases := map[string]refusal{
		"no holders": {func(_ *testing.T, f *migrateFake) { f.holders = nil }, codeMigrateNoHolders},
		"a share missing": {func(_ *testing.T, f *migrateFake) {
			delete(f.from.data[testVaultSecrets+"/vault/seal/keys"], "key2")
		}, codeMigrateSharesMissing},
	}
	for name, setup := range unusableHolders() {
		cases[name] = refusal{setup, codeMigrateHoldersInvalid}
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := migrateFakeWith(t)
			f.afterPreflight(func() { c.setup(t, f) })

			code, recs, raw := runMigrate(t, f)
			if code == 0 || refusedWith(recs) != c.code || !slices.Equal(recs.steps(), failedAt("seal-handoff")) {
				t.Fatalf("migrate = %d, %s, steps %v, logs %v", code, refusedWith(recs), recs.steps(), recs.logs)
			}

			if _, ok := f.to.data[testHandoffPath]; ok {
				t.Error("a refused handoff wrote to the vault")
			}

			if _, ok := handoffMarkerOf(t, f); ok {
				t.Error("a refused handoff recorded its marker")
			}

			wantNoSecret(t, "the job's records", raw, false)

			if bytes.Contains(raw, []byte("PGP PRIVATE KEY")) {
				t.Error("the job's records carry key material")
			}
		})
	}
}

func TestSealThresholdOfReadsTheConfiguredThreshold(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		raw  any
		want int
		ok   bool
	}{
		{nil, 0, true},
		{uint64(3), 3, true},
		{int64(2), 2, true},
		{3, 3, true},
		{uint64(0), 0, false},
		{int64(-1), 0, false},
		{uint64(1) << 40, 0, false},
		{"3", 0, false},
		{2.5, 0, false},
	} {
		got, err := sealThresholdOf(c.raw)
		if got != c.want || (err == nil) != c.ok {
			t.Errorf("sealThresholdOf(%#v) = %d, %v", c.raw, got, err)
		}
	}
}

func TestSealHolderPathsReadsTheConfiguredList(t *testing.T) {
	t.Parallel()

	got, err := sealHolderPaths([]any{"~/holders/1.asc", "/etc/holders/2.asc"}, "/home/op")
	if err != nil || !slices.Equal(got, []string{"/home/op/holders/1.asc", "/etc/holders/2.asc"}) {
		t.Errorf("sealHolderPaths = %v, %v", got, err)
	}

	got, err = sealHolderPaths(nil, "/home/op")
	if err != nil || len(got) != 0 {
		t.Errorf("sealHolderPaths(nil) = %v, %v", got, err)
	}

	for _, bad := range []any{"one.asc", []any{"relative.asc"}, []any{3}, []any{""}} {
		_, err := sealHolderPaths(bad, "/home/op")
		if err == nil {
			t.Errorf("sealHolderPaths(%v) took it", bad)
		}
	}
}
