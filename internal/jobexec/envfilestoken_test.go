package jobexec_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

func plainHash(body string) string {
	sum := sha256.Sum256([]byte(body))

	return "sha256:" + hex.EncodeToString(sum[:])
}

// rewrite writes body over the fixture's file and dates it at.
func rewrite(t *testing.T, e jobexec.EnvFiles, body string, at time.Time) {
	t.Helper()

	p := filepath.Join(e.Root, secretFile)
	writeFixture(t, p, body)

	err := os.Chtimes(p, at, at)
	if err != nil {
		t.Fatal(err)
	}
}

func readSecretFile(t *testing.T, e jobexec.EnvFiles, rev string) jobexec.EnvFileContent {
	t.Helper()

	got, err := e.Read(context.Background(), jobexec.EnvFileRequest{Path: secretFile, Rev: rev})
	if err != nil {
		t.Fatal(err)
	}

	return got
}

// A hash of the plain file would let a reader test guesses of a masked
// value, so no answer carries one.
func TestEnvFilesHashTellsNothingOfAMaskedValue(t *testing.T) {
	t.Parallel()

	e, read := commitFixture(t)
	if read.SHA256 == plainHash(secretText) {
		t.Fatal("the read gives the hash of the plain file")
	}

	at := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)
	rewrite(t, e, secretText, at)
	one := readSecretFile(t, e, "")
	rewrite(t, e, strings.Replace(secretText, "hunter2hunter2", "hunter3hunter3", 1), at)

	if two := readSecretFile(t, e, ""); two.SHA256 != one.SHA256 {
		t.Fatal("the hash differs for files that differ only in a masked value")
	}

	rewrite(t, e, secretText, at)

	if old := readSecretFile(t, e, gitOut(t, e, "rev-parse", "HEAD")); old.SHA256 == plainHash(secretText) {
		t.Fatal("a read at a commit gives the hash of the plain file")
	}
}

func TestEnvFilesCommitRefusesAChangedMaskedValue(t *testing.T) {
	t.Parallel()

	e, read := commitFixture(t)
	rewrite(t, e, strings.Replace(secretText, "hunter2hunter2", "hunter3hunter3", 1), time.Now().Add(time.Second))
	gitFixture(t, filepath.Join(e.Root, "bosh"), "commit", "-q", "-am", "Rotate")

	_, err := e.Commit(context.Background(), commitRequest(read, strings.Replace(read.Content, "size: large", "size: xlarge", 1)))
	if code := envCode(t, err); code != "ENVFILE_CHANGED" {
		t.Fatalf("code %s, want ENVFILE_CHANGED", code)
	}
}

func TestEnvFilesCommitAnswersTheNewReadHash(t *testing.T) {
	t.Parallel()

	e, read := commitFixture(t)

	got, err := e.Commit(context.Background(), commitRequest(read, strings.Replace(read.Content, "size: large", "size: xlarge", 1)))
	if err != nil {
		t.Fatal(err)
	}

	if got.SHA256 == plainHash(fileText(t, e, secretFile)) || got.SHA256 != readSecretFile(t, e, "").SHA256 {
		t.Fatalf("the save answers the hash %s", got.SHA256)
	}
}

func TestEnvFilesFailedCommitKeepsTheReadUsable(t *testing.T) {
	t.Parallel()

	e, read := commitFixture(t)

	hook := filepath.Join(e.Root, "bosh", ".git", "hooks", "pre-commit")
	writeFixture(t, hook, "#!/bin/sh\nexit 1\n")

	err := os.Chmod(hook, 0o755) //nolint:gosec // a hook must run
	if err != nil {
		t.Fatal(err)
	}

	_, err = e.Commit(context.Background(), commitRequest(read, strings.Replace(read.Content, "size: large", "size: xlarge", 1)))
	if code := envCode(t, err); code != "ENVFILE_COMMIT_FAILED" {
		t.Fatalf("code %s, want ENVFILE_COMMIT_FAILED", code)
	}

	if again := readSecretFile(t, e, ""); again.SHA256 != read.SHA256 {
		t.Fatal("a refused save changes the hash, so the same save cannot be sent again")
	}
}
