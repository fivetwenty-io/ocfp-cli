package mgmtenv

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testBody = "---\ngenesis:\n    env: b-mgmt\n"

func TestMarkedBodyPassesTheCheck(t *testing.T) {
	t.Parallel()

	marked := Mark([]byte(testBody))

	if !bytes.HasPrefix(marked, []byte(markerPrefix)) || !bytes.HasSuffix(marked, []byte("\n"+testBody)) {
		t.Fatalf("marked file %q", marked)
	}

	if err := Check("b-mgmt.yml", marked); err != nil {
		t.Fatalf("Check = %v", err)
	}
}

func TestCheckRefusesAFileThatWasNotGeneratedOrWasChanged(t *testing.T) {
	t.Parallel()

	marked := Mark([]byte(testBody))

	for name, data := range map[string][]byte{
		"no marker":     []byte(testBody),
		"empty":         nil,
		"edited body":   bytes.Replace(marked, []byte("b-mgmt"), []byte("c-mgmt"), 1),
		"added line":    append(append([]byte{}, marked...), "params: {}\n"...),
		"short digest":  []byte(markerPrefix + "abc\n" + testBody),
		"marker only":   []byte(markerPrefix + strings.Repeat("0", 64)),
		"marker second": append([]byte("# a note\n"), marked...),
	} {
		wantRefusal(t, Check("b-mgmt.yml", data), CodeEnvHandEdited, "b-mgmt.yml")

		if t.Failed() {
			t.Fatalf("case %s", name)
		}
	}
}

func TestWriteCreatesThenRewritesAGeneratedFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "deployments", "bosh", "b-mgmt.yml")

	changed, err := Write(path, []byte(testBody))
	if err != nil || !changed {
		t.Fatalf("first Write = %v, %v", changed, err)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v, %v, want 0600", info, err)
	}

	changed, err = Write(path, []byte(testBody))
	if err != nil || changed {
		t.Fatalf("same Write = %v, %v, want no change", changed, err)
	}

	changed, err = Write(path, []byte(testBody+"params: {}\n"))
	if err != nil || !changed {
		t.Fatalf("new Write = %v, %v", changed, err)
	}

	got, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil || !bytes.Equal(got, Mark([]byte(testBody+"params: {}\n"))) {
		t.Fatalf("file %q, %v", got, err)
	}

	left, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".*"))
	if err != nil || len(left) != 0 {
		t.Errorf("temporary files left behind: %q", left)
	}
}

func TestWriteLeavesAHandEditedFileAlone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for name, have := range map[string][]byte{
		"hand.yml":   []byte("---\nkit:\n    name: bosh\n"),
		"edited.yml": append(Mark([]byte(testBody)), "# mine\n"...),
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, have, 0o600); err != nil {
			t.Fatal(err)
		}

		changed, err := Write(path, []byte(testBody))
		if changed {
			t.Errorf("%s: Write changed the file", name)
		}

		wantRefusal(t, err, CodeEnvHandEdited, name)

		got, err := os.ReadFile(path) //nolint:gosec // the test's own file
		if err != nil || !bytes.Equal(got, have) {
			t.Errorf("%s: file now %q, %v", name, got, err)
		}
	}
}

func TestWriteRefusesALink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "target.yml")
	path := filepath.Join(dir, "b-mgmt.yml")

	if err := os.WriteFile(target, Mark([]byte(testBody)), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}

	_, err := Write(path, []byte(testBody+"x: 1\n"))
	wantRefusal(t, err, CodeEnvHandEdited, "not a regular file")
}
