package workerunit_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// testAddress returns the enrollment package's address vector, and a
// second address that differs from it in its org only.
func testAddresses(t *testing.T) (string, string) {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("..", "..", "enroll", "testdata", "address.txt"))
	require.NoError(t, err)

	first := strings.TrimSpace(string(b))

	a, err := enroll.ParseAddress(first)
	require.NoError(t, err)

	a.Org = "other"
	second, err := a.Encode()
	require.NoError(t, err)

	return first, second
}

func peers(cs ...workerunit.Candidate) func(context.Context) []workerunit.Candidate {
	return func(context.Context) []workerunit.Candidate { return cs }
}

func record(bloc, raw string) workerunit.Candidate {
	return workerunit.Candidate{Source: workerunit.SourceRecords, Bloc: bloc, Raw: raw}
}

func peer(bloc, raw string) workerunit.Candidate {
	return workerunit.Candidate{Source: workerunit.SourcePeer, Bloc: bloc, Raw: raw}
}

func TestLocate_SettingWins(t *testing.T) {
	t.Parallel()

	first, second := testAddresses(t)

	got, err := workerunit.Locate(context.Background(), workerunit.Sources{
		Setting:       first,
		SettingSource: "OCFP_WORKER_ENROLLMENT",
		UserSettings:  second,
		Records:       []workerunit.Candidate{record("ocfp-a", second)},
		Peers: func(context.Context) []workerunit.Candidate {
			t.Error("a setting must settle the address before any bastion is asked")

			return nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, first, got.Raw)
	assert.Equal(t, "OCFP_WORKER_ENROLLMENT", got.Source)
	assert.False(t, got.Record)
}

func TestLocate_UserSettingsBeforeRecords(t *testing.T) {
	t.Parallel()

	first, second := testAddresses(t)

	got, err := workerunit.Locate(context.Background(), workerunit.Sources{
		UserSettings: second,
		Records:      []workerunit.Candidate{record("ocfp-a", first)},
	})
	require.NoError(t, err)
	assert.Equal(t, second, got.Raw)
	assert.Equal(t, workerunit.SourceUserSettings, got.Source)
}

func TestLocate_BadSettingRefuses(t *testing.T) {
	t.Parallel()

	first, _ := testAddresses(t)

	_, err := workerunit.Locate(context.Background(), workerunit.Sources{
		Setting:       "http://not-an-address",
		SettingSource: "bastion.worker.enrollment",
		Records:       []workerunit.Candidate{record("ocfp-a", first)},
	})
	require.Error(t, err, "a setting that doesn't parse must not fall through to the records")
	assert.Contains(t, err.Error(), "bastion.worker.enrollment")
}

func TestLocate_OneRecordAgreeingPeers(t *testing.T) {
	t.Parallel()

	first, _ := testAddresses(t)

	got, err := workerunit.Locate(context.Background(), workerunit.Sources{
		Records: []workerunit.Candidate{record("ocfp-a", first), record("ocfp-b", first)},
		Peers:   peers(peer("ocfp-a", first), peer("ocfp-c", first)),
	})
	require.NoError(t, err)
	assert.Equal(t, first, got.Raw)
	assert.Equal(t, workerunit.SourceRecords, got.Source)
	assert.False(t, got.Record, "an address that came from the records is already recorded")
}

func TestLocate_RecordDisagreesWithPeer(t *testing.T) {
	t.Parallel()

	first, second := testAddresses(t)

	_, err := workerunit.Locate(context.Background(), workerunit.Sources{
		Records: []workerunit.Candidate{record("ocfp-a", first)},
		Peers:   peers(peer("ocfp-b", second)),
	})
	require.ErrorIs(t, err, workerunit.ErrEnrollmentAmbiguous)
	assert.Contains(t, err.Error(), "ocfp-b")
	assert.NotContains(t, err.Error(), first, "the refusal names an address by its org and host, never in full")
	assert.Contains(t, err.Error(), "Workers tab")
	assert.NotContains(t, err.Error(), "registration")
	assert.Contains(t, err.Error(), "bastion.worker.enrollment")
	assert.Contains(t, err.Error(), "OCFP_WORKER_ENROLLMENT")
}

func TestLocate_TwoRecordsRefuse(t *testing.T) {
	t.Parallel()

	first, second := testAddresses(t)

	_, err := workerunit.Locate(context.Background(), workerunit.Sources{
		Records: []workerunit.Candidate{record("ocfp-a", first), record("ocfp-b", second)},
	})
	require.ErrorIs(t, err, workerunit.ErrEnrollmentAmbiguous)
	assert.Contains(t, err.Error(), "org acme")
	assert.Contains(t, err.Error(), "org other")
}

func TestLocate_OnePeerIsRecorded(t *testing.T) {
	t.Parallel()

	first, _ := testAddresses(t)

	got, err := workerunit.Locate(context.Background(), workerunit.Sources{
		Peers: peers(peer("ocfp-b", first), peer("ocfp-c", first)),
	})
	require.NoError(t, err)
	assert.Equal(t, first, got.Raw)
	assert.Equal(t, workerunit.SourcePeer, got.Source)
	assert.Equal(t, "ocfp-b", got.Peer)
	assert.True(t, got.Record)
}

func TestLocate_PeersDisagree(t *testing.T) {
	t.Parallel()

	first, second := testAddresses(t)

	_, err := workerunit.Locate(context.Background(), workerunit.Sources{
		Peers: peers(peer("ocfp-b", first), peer("ocfp-c", second)),
	})
	require.ErrorIs(t, err, workerunit.ErrEnrollmentAmbiguous)
}

func TestLocate_NothingFound(t *testing.T) {
	t.Parallel()

	_, err := workerunit.Locate(context.Background(), workerunit.Sources{
		Records: []workerunit.Candidate{record("ocfp-a", "  ")},
		Peers:   peers(peer("ocfp-b", "garbage")),
	})
	require.ErrorIs(t, err, workerunit.ErrNoEnrollmentAddress)
}

func TestLocate_SkipsMalformedCandidates(t *testing.T) {
	t.Parallel()

	first, _ := testAddresses(t)

	got, err := workerunit.Locate(context.Background(), workerunit.Sources{
		Records: []workerunit.Candidate{record("ocfp-a", first), record("ocfp-b", "https://x/")},
	})
	require.NoError(t, err)
	assert.Equal(t, first, got.Raw)
	require.Len(t, got.Skipped, 1)
	assert.Equal(t, "ocfp-b", got.Skipped[0].Bloc)
}

func TestRecords_RoundTrip(t *testing.T) {
	t.Parallel()

	first, _ := testAddresses(t)
	home := t.TempDir()

	require.NoError(t, workerunit.WriteRecord(home, "ocfp-lab-a", first))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "not a bloc"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, "not a bloc", workerunit.RecordFile), []byte(first), 0o600))

	got := workerunit.ReadRecords(home)
	require.Len(t, got, 1)
	assert.Equal(t, "ocfp-lab-a", got[0].Bloc)
	assert.Equal(t, first, got[0].Raw)

	fi, err := os.Stat(filepath.Join(home, "ocfp-lab-a", workerunit.RecordFile))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
}

func TestWriteRecord_Refuses(t *testing.T) {
	t.Parallel()

	first, _ := testAddresses(t)
	home := t.TempDir()

	require.ErrorIs(t, workerunit.WriteRecord(home, "../x", first), workerunit.ErrInvalidBloc)
	require.Error(t, workerunit.WriteRecord(home, "ocfp-lab-a", "https://nope"))
	require.Error(t, workerunit.WriteRecord("", "ocfp-lab-a", first))
	assert.Empty(t, workerunit.ReadRecords(home))
}

func TestReadUserSetting(t *testing.T) {
	t.Parallel()

	first, _ := testAddresses(t)
	dir := t.TempDir()

	missing, err := workerunit.ReadUserSetting(filepath.Join(dir, "none.yml"))
	require.NoError(t, err)
	assert.Empty(t, missing)

	path := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(path, []byte("bastion:\n  worker:\n    enrollment: "+first+"\n"), 0o600))

	got, err := workerunit.ReadUserSetting(path)
	require.NoError(t, err)
	assert.Equal(t, first, got)

	require.NoError(t, os.WriteFile(path, []byte("bastion: [unclosed\n"), 0o600))
	_, err = workerunit.ReadUserSetting(path)
	require.Error(t, err)

	// The settings file is the CLI's whole config, which holds every
	// bloc and can be far larger than the enrollment's own small files.
	var big strings.Builder

	big.WriteString("bastion:\n  worker:\n    enrollment: " + first + "\nblocs:\n")

	for i := 0; big.Len() < 256<<10; i++ {
		fmt.Fprintf(&big, "  bloc-%d:\n    name: bloc-%d\n    provider: pve\n", i, i)
	}

	require.NoError(t, os.WriteFile(path, []byte(big.String()), 0o600))

	got, err = workerunit.ReadUserSetting(path)
	require.NoError(t, err)
	assert.Equal(t, first, got)
}

func own(raw string) func(context.Context) []workerunit.Candidate {
	return func(context.Context) []workerunit.Candidate {
		return []workerunit.Candidate{{Source: workerunit.SourceOwnBastion, Bloc: "ocfp-a", Raw: raw}}
	}
}

func TestLocate_OwnBastionIsLastResort(t *testing.T) {
	t.Parallel()

	first, second := testAddresses(t)

	got, err := workerunit.Locate(context.Background(), workerunit.Sources{Own: own(first)})
	require.NoError(t, err)
	assert.Equal(t, first, got.Raw)
	assert.Equal(t, workerunit.SourceOwnBastion, got.Source)
	assert.True(t, got.Record)

	got, err = workerunit.Locate(context.Background(), workerunit.Sources{
		Peers: peers(peer("ocfp-b", second)),
		Own:   own(first),
	})
	require.NoError(t, err)
	assert.Equal(t, second, got.Raw, "another bastion beats this bastion's own file")

	got, err = workerunit.Locate(context.Background(), workerunit.Sources{
		Setting: second, SettingSource: "OCFP_WORKER_ENROLLMENT", Own: own(first),
	})
	require.NoError(t, err)
	assert.Equal(t, second, got.Raw)
}

func TestLocate_OwnBastionMalformedIsNothing(t *testing.T) {
	t.Parallel()

	_, err := workerunit.Locate(context.Background(), workerunit.Sources{Own: own("garbage")})
	require.ErrorIs(t, err, workerunit.ErrNoEnrollmentAddress)
}
