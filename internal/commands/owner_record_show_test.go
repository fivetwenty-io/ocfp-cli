package commands

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// showRecord runs owner-record show with args after the subcommand.
func showRecord(t *testing.T, args ...string) cmdResult {
	t.Helper()

	return runCmd(t, NewOwnerRecordCmd(), bytes.NewReader(nil), append([]string{"show"}, args...)...)
}

// TestShownRecordReleasesItself covers the whole way an owner gives up a
// bastion it holds: read the record, sign a release for it, and release it.
func TestShownRecordReleasesItself(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "owner")
	stored := sealedOwner(t, testOwnerRecord())

	if res := writeRecord(t, stored, "--dir", dir); res.code != 0 {
		t.Fatalf("write = %d, stderr %q", res.code, res.stderr)
	}

	res := showRecord(t, "--dir", dir)
	if res.code != 0 || res.stderr != "" {
		t.Fatalf("show = %d, %v, stderr %q", res.code, res.err, res.stderr)
	}

	sf, err := ownerrecord.Parse([]byte(res.stdout))
	if err != nil {
		t.Fatalf("show printed no signed form: %v", err)
	}

	rec, err := ownerrecord.Open(sf)
	if err != nil {
		t.Fatalf("the shown record does not open: %v", err)
	}

	if res := releaseRecord(t, releaseProof(t, rec), "--dir", dir, "--expect-generation", "1"); res.code != 0 {
		t.Fatalf("release of the shown record = %d, stderr %q", res.code, res.stderr)
	}

	wantRefused(t, showRecord(t, "--dir", dir), progress.CodeOwnerRecordMissing)
}

func TestShowRefusals(t *testing.T) {
	t.Parallel()

	missing := showRecord(t, "--dir", filepath.Join(t.TempDir(), "none"))
	wantRefused(t, missing, progress.CodeOwnerRecordMissing)

	if missing.stdout != "" {
		t.Errorf("a refused show printed %q", missing.stdout)
	}

	dir := filepath.Join(t.TempDir(), "owner")
	if res := writeRecord(t, sealedOwner(t, testOwnerRecord()), "--dir", dir); res.code != 0 {
		t.Fatalf("write = %d, stderr %q", res.code, res.stderr)
	}

	if err := os.WriteFile(filepath.Join(dir, ownerrecord.RecordFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	bad := showRecord(t, "--dir", dir)
	wantRefused(t, bad, progress.CodeOwnerRecordInvalid)

	if bad.stdout != "" {
		t.Errorf("a refused show printed %q", bad.stdout)
	}

	if res := showRecord(t, "--dir", "relative"); res.code != 1 {
		t.Errorf("a relative --dir = %d, want 1", res.code)
	}
}
