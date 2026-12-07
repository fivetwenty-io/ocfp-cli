package jobexec

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cfClosedName is the name of the managing system, spelled from its code
// points so that this file never holds it.
func cfClosedName() string {
	return string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})
}

// cfOtherFiles are the Cloud Foundry verbs' files outside this package, as
// paths from this package.
var cfOtherFiles = []string{
	"../blocenv/cf.go",
	"../blocenv/cf_test.go",
	"../vault/client_bloc_address.go",
	"../vault/client_bloc_address_test.go",
}

// TestTheCFVerbsNeverNameTheManagingSystem searches the files of the CF
// verbs for the managing system's name, in their paths and their
// contents. The CLI is public, so none of them may name it.
func TestTheCFVerbsNeverNameTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := cfClosedName()

	check := func(path string) {
		if strings.Contains(strings.ToLower(path), name) {
			t.Errorf("the path %s holds the name", path)
		}

		b, err := os.ReadFile(path) //nolint:gosec // a file of this module
		if err != nil {
			t.Errorf("reading %s: %v", path, err)

			return
		}

		if strings.Contains(strings.ToLower(string(b)), name) {
			t.Errorf("%s holds the name", path)
		}
	}

	paths, err := filepath.Glob("cf*")
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range paths {
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}

			check(path)

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	if len(paths) < 6 {
		t.Errorf("found only %q, want the CF verbs' own files", paths)
	}

	for _, p := range cfOtherFiles {
		check(filepath.FromSlash(p))
	}
}
