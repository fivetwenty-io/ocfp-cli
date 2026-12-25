//go:build unix

package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func names(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}

	return out
}

func replaceFixture(t *testing.T, mode os.FileMode) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}

	return path
}

func ok(string) error { return nil }

func TestReplaceConfigFileKeepsABackupNoWiderThanTheFileOr0600(t *testing.T) {
	t.Parallel()

	for mode, want := range map[os.FileMode]os.FileMode{0o644: 0o600, 0o600: 0o600, 0o640: 0o600, 0o400: 0o400} {
		path := replaceFixture(t, mode)

		backup, err := ReplaceConfigFile(path, []byte("one\n"), []byte("two\n"), ok)
		if err != nil {
			t.Fatal(err)
		}

		for p, m := range map[string]os.FileMode{path: mode, backup: want} {
			st, err := os.Stat(p)
			if err != nil || st.Mode().Perm() != m {
				t.Errorf("file mode %o: %s has the mode %v, %v, want %o", mode, filepath.Base(p), st.Mode().Perm(), err, m)
			}
		}
	}
}

// A write that was killed leaves its staged copy, which holds the whole
// config. The next write removes it, and nothing with another name.
func TestReplaceConfigFileRemovesStagedCopiesThatWereLeftBehind(t *testing.T) {
	t.Parallel()

	path := replaceFixture(t, 0o600)
	dir := filepath.Dir(path)
	keep := []string{".config-12.tmp.yaml", ".config-12.tmp.yml.bak", ".config-ab.tmp.yml", "config-12.tmp.yml", ".config-77.tmp.yml", ".config-88.tmp.yml"}

	for _, name := range append([]string{".config-123.tmp.yml"}, keep[:4]...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(filepath.Join(dir, "config-12.tmp.yml"), filepath.Join(dir, ".config-77.tmp.yml")); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(dir, ".config-88.tmp.yml"), 0o700); err != nil {
		t.Fatal(err)
	}

	backup, err := ReplaceConfigFile(path, []byte("one\n"), []byte("two\n"), ok)
	if err != nil {
		t.Fatal(err)
	}

	want := append([]string{filepath.Base(backup), "config.yml"}, keep...)
	slices.Sort(want)

	if got := names(t, dir); !slices.Equal(got, want) {
		t.Errorf("the directory holds %v, want %v", got, want)
	}
}

// Not parallel, because it changes who the process says it is.
func TestReplaceConfigFileRefusesAnotherUsersFile(t *testing.T) {
	path := replaceFixture(t, 0o600)
	stray := filepath.Join(filepath.Dir(path), ".config-1.tmp.yml")

	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	real := effectiveUID
	effectiveUID = func() int { return real() + 1 }

	defer func() { effectiveUID = real }()

	_, err := ReplaceConfigFile(path, []byte("one\n"), []byte("two\n"), func(string) error {
		t.Error("a copy was staged")

		return nil
	})
	if !errors.Is(err, ErrConfigFileForeign) {
		t.Errorf("err = %v, want ErrConfigFileForeign", err)
	}

	if got := names(t, filepath.Dir(path)); !slices.Equal(got, []string{".config-1.tmp.yml", "config.yml"}) {
		t.Errorf("the refused write left %v", got)
	}
}
