package releaseverify

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// closedName is the name of the managing system, spelled from its code
// points so that this file never holds it.
func closedName() string {
	return string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})
}

// releaseSigningPaths lists every file and directory of the release
// signing work, relative to this package. The repository is public, so
// each one uses generic terms only.
func releaseSigningPaths() []string {
	root := filepath.Join("..", "..")

	return []string{
		".",
		filepath.Join(root, "scripts", "release-sign"),
		filepath.Join(root, ".github", "workflows", "release.yml"),
		filepath.Join(root, ".github", "workflows", "resign.yml"),
		filepath.Join(root, "docs", "releases", "signing.md"),
		filepath.Join(root, "internal", "bastion", "ocfp_release_install_test.go"),
		filepath.Join(root, ".goreleaser.yaml"),
		filepath.Join(root, "internal", "bastion", "provision", "ocfp_release.go"),
		filepath.Join(root, "internal", "bastion", "provision", "ocfp_release_test.go"),
	}
}

// TestReleaseSigningNeverNamesTheManagingSystem searches every file of
// the release signing work, with its test data, for the managing
// system's name, in both the paths and the contents.
func TestReleaseSigningNeverNamesTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := closedName()

	for _, start := range releaseSigningPaths() {
		if _, err := os.Stat(start); errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s does not exist; keep this list in step with the release signing files", start)

			continue
		}

		err := filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}

			if strings.Contains(strings.ToLower(path), name) {
				t.Errorf("the path %s holds the name", path)
			}

			b, err := os.ReadFile(path) // #nosec G304 -- a path under this repository
			if err != nil {
				return err
			}

			if strings.Contains(strings.ToLower(string(b)), name) {
				t.Errorf("%s holds the name", path)
			}

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
