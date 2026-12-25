package vault

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// These tests replace HOME, stdin, and stderr, which are process-wide, so
// none of them may call t.Parallel().

const mgmtToken = "planted-mgmt-token-0003" //nolint:gosec // a planted token that no output may hold

// unpaired is a bloc with a management vault and no inception vault.
type unpaired struct {
	migration

	home     string
	requests atomic.Int64
	server   *httptest.Server
}

func newUnpaired(t *testing.T, data map[string]map[string]any) *unpaired {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", filepath.Join(home, "ocfp-home"))

	f := &unpaired{home: home} //nolint:exhaustruct // the rest is set below
	f.mgmt = &memVault{mu: sync.Mutex{}, data: data, refused: ""}

	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		f.mgmt.ServeHTTP(w, r)
	}))
	t.Cleanup(f.server.Close)

	f.saferc(t, f.server.URL, "")

	old := personAtTerminal
	personAtTerminal = func() bool { return f.interactive }

	t.Cleanup(func() { personAtTerminal = old })

	f.captureOutput(t)
	f.mgr = newTargetTestManager(migrateBloc)

	return f
}

func (f *unpaired) saferc(t *testing.T, url, more string) {
	t.Helper()

	body := "version: 1\nvaults:\n  mybloc-mgmt:\n    url: " + url + "\n    token: " + mgmtToken + "\n    skip_verify: true\n" + more
	require.NoError(t, os.WriteFile(filepath.Join(f.home, ".saferc"), []byte(body), 0o600))
}

func (f *unpaired) shown(t *testing.T) string {
	t.Helper()

	return readAll(t, f.stderr.Name()) + readAll(t, f.stdout.Name())
}

func (f *unpaired) notRecorded(t *testing.T) {
	t.Helper()

	recorded, err := ReadBlocVaultMigrated(migrateBloc)
	require.NoError(t, err)
	assert.False(t, recorded, "the marker was written")
}

func blocData() map[string]map[string]any {
	return map[string]map[string]any{
		"secret/config/mybloc/ocf/net": {"domain": "planted-value-0004"},
		"secret/mybloc/ocf/bosh":       {"password": "planted-value-0005"},
	}
}

func TestRecordOnlyRecordsAVaultAPersonConfirms(t *testing.T) {
	f := newUnpaired(t, blocData())
	f.typed(t, "yes\n")

	require.NoError(t, f.mgr.RecordOnly(t.Context(), false))

	recorded, err := ReadBlocVaultMigrated(migrateBloc)
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, blocData(), f.mgmt.data, "the vault was written to")

	shown := f.shown(t)
	assert.Contains(t, shown, f.server.URL)
	assert.Contains(t, shown, fingerprintText(sha256.Sum256(f.server.Certificate().Raw)))
	assert.Contains(t, shown, "does not check this certificate")
	assert.NotContains(t, shown, "planted-")
}

func TestRecordOnlySendsNoTokenBeforeAYes(t *testing.T) {
	for _, answer := range []string{"no\n", "\n", "", "y\n"} {
		f := newUnpaired(t, blocData())
		f.typed(t, answer)

		require.ErrorIs(t, f.mgr.RecordOnly(t.Context(), false), ErrRecordNotConfirmed, "answer %q", answer)
		assert.Zero(t, f.requests.Load(), "answer %q", answer)
		f.notRecorded(t)
	}
}

func TestRecordOnlyWithNothingToCompareNeedsAPerson(t *testing.T) {
	f := newUnpaired(t, blocData())
	f.typed(t, "yes\n")
	f.interactive = false

	require.ErrorIs(t, f.mgr.RecordOnly(t.Context(), false), ErrRecordNeedsPerson)
	assert.Zero(t, f.requests.Load())
	f.notRecorded(t)
}

// A file such as /dev/null is a character device but no terminal.
func TestDevNullIsNoPerson(t *testing.T) {
	null, err := os.Open(os.DevNull)
	require.NoError(t, err)

	old := os.Stdin
	os.Stdin = null

	t.Cleanup(func() {
		os.Stdin = old
		_ = null.Close()
	})

	assert.False(t, personAtTerminal())
}

func TestRecordOnlyLeavesNoMarkerForAWrongOrEmptyVault(t *testing.T) {
	for name, c := range map[string]struct {
		data   map[string]map[string]any
		denied string
		want   string
	}{
		"empty":            {data: map[string]map[string]any{}, want: ErrNoBlocConfig.Error()},
		"another bloc's":   {data: map[string]map[string]any{"secret/config/other/ocf/net": {"domain": "x"}}, want: ErrNoBlocConfig.Error()},
		"a denied token":   {data: blocData(), denied: "secret/config/mybloc", want: "cannot read the bloc's config"},
		"a denied subpath": {data: blocData(), denied: "secret/config/mybloc/ocf/net", want: "cannot read the bloc's config"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnpaired(t, c.data)
			f.typed(t, "yes\n")
			f.mgmt.refuse(c.denied)

			require.ErrorContains(t, f.mgr.RecordOnly(t.Context(), false), c.want)
			f.notRecorded(t)
		})
	}
}

func TestRecordOnlyComparesWhenThereIsAnInceptionTarget(t *testing.T) {
	f := newUnpaired(t, blocData())
	f.typed(t, "yes\n")
	f.saferc(t, f.server.URL, "  mybloc-inception:\n    url: "+f.server.URL+"\n")

	require.Error(t, f.mgr.RecordOnly(t.Context(), false))
	assert.NotContains(t, f.shown(t), "Type 'yes'")
	f.notRecorded(t)
}

// Retiring an inception vault leaves its safe target. Once the data is gone
// too there is nothing to compare, so a person confirms the vault as they do
// without a target.
func TestRecordOnlyTakesATargetWhoseVaultIsGoneAsNone(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()

	stale := "  mybloc-inception:\n    url: " + gone.URL + "\n    token: planted-old-token\n"

	for name, c := range map[string]struct {
		answer string
		person bool
		want   error
	}{
		"a yes":     {answer: "yes\n", person: true},
		"a no":      {answer: "no\n", person: true, want: ErrRecordNotConfirmed},
		"no person": {answer: "yes\n", want: ErrRecordNeedsPerson},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnpaired(t, blocData())
			f.typed(t, c.answer)
			f.interactive = c.person
			f.saferc(t, f.server.URL, stale)

			require.ErrorIs(t, f.mgr.RecordOnly(t.Context(), false), c.want)

			if c.want != nil {
				assert.Zero(t, f.requests.Load())
				f.notRecorded(t)

				return
			}

			recorded, err := ReadBlocVaultMigrated(migrateBloc)
			require.NoError(t, err)
			assert.True(t, recorded)

			shown := f.shown(t)
			assert.Contains(t, shown, "still names a vault at "+gone.URL)
			assert.NotContains(t, shown, "planted-")
		})
	}
}

// A target whose vault still has its data here is compared, even while the
// vault is down.
func TestRecordOnlyComparesWithAVaultThatIsOnlyDown(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()

	f := newUnpaired(t, blocData())
	f.typed(t, "yes\n")
	f.saferc(t, f.server.URL, "  mybloc-inception:\n    url: "+down.URL+"\n    token: planted-old-token\n")

	blocDir, err := config.OcfpBlocDir(migrateBloc)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(blocDir, "vault", "data"), 0o700))

	require.Error(t, f.mgr.RecordOnly(t.Context(), false))
	assert.NotContains(t, f.shown(t), "Type 'yes'")
	f.notRecorded(t)
}

// Only an address of this host can show that a vault is gone.
func TestInceptionVaultGoneLooksOnlyAtThisHost(t *testing.T) {
	f := newUnpaired(t, blocData())

	for _, address := range []string{"http://192.0.2.1:8200", "http://inception.example.com:8200", "http://127.0.0.1", "", "://", f.server.URL} {
		gone, err := inceptionVaultGone(t.Context(), migrateBloc, address)
		require.NoError(t, err)
		assert.False(t, gone, "address %q", address)
	}
}

func TestRecordOnlyRefusesWhileInceptionDataIsLeft(t *testing.T) {
	f := newUnpaired(t, blocData())
	f.typed(t, "yes\n")

	blocDir, err := config.OcfpBlocDir(migrateBloc)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(blocDir, "vault", "data"), 0o700))

	require.ErrorIs(t, f.mgr.RecordOnly(t.Context(), false), ErrInceptionDataLeft)
	assert.Zero(t, f.requests.Load())
	f.notRecorded(t)
}

func TestRecordOnlyDryRunOfAConfirmedVaultRecordsNothing(t *testing.T) {
	f := newUnpaired(t, blocData())
	f.typed(t, "yes\n")

	require.NoError(t, f.mgr.RecordOnly(t.Context(), true))
	assert.Contains(t, f.shown(t), "[DRY RUN]")
	f.notRecorded(t)
}

func TestRecordOnlyRefusesATargetWithNoCertificate(t *testing.T) {
	f := newUnpaired(t, blocData())
	f.typed(t, "yes\n")
	f.saferc(t, strings.Replace(f.server.URL, "https:", "http:", 1), "")

	require.ErrorIs(t, f.mgr.RecordOnly(t.Context(), false), ErrMgmtVaultNotTLS)
	f.notRecorded(t)
}

func TestRecordOnlyAsksNothingWhenAlreadyRecorded(t *testing.T) {
	f := newUnpaired(t, blocData())
	require.NoError(t, RecordBlocVaultMigrated(migrateBloc))

	require.NoError(t, f.mgr.RecordOnly(t.Context(), false))
	assert.Contains(t, f.shown(t), "nothing to do")
	assert.Zero(t, f.requests.Load())
}

// The token goes only to the vault whose certificate was confirmed.
func TestAPinnedClientRefusesAnotherCertificate(t *testing.T) {
	f := newUnpaired(t, blocData())

	other := sha256.Sum256([]byte("another certificate"))

	client, err := NewClient(&Config{Address: f.server.URL, Token: mgmtToken, TLSSkip: true, leaf: &other}) //nolint:exhaustruct // the rest keeps its zero value
	require.NoError(t, err)

	require.ErrorIs(t, client.ValidateConnection(), ErrVaultCertificateChanged)
	assert.Zero(t, f.requests.Load())
}
