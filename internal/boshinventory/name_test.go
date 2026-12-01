package boshinventory

import (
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

// commandFiles are the inventory command's files outside this package, as
// paths from the module's root. The CLI is public, so none of them may
// name the managing system.
var commandFiles = []string{
	"internal/commands/bosh.go",
	"internal/commands/bosh_test.go",
	"docs/commands/bosh-inventory.md",
}

// TestTheInventoryNeverNamesTheManagingSystem searches every file of this
// package and the command's other files for the managing system's name, in
// their paths and their contents.
func TestTheInventoryNeverNamesTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := closedName()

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

	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		check(path)

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, rel := range commandFiles {
		check(filepath.Join("..", "..", filepath.FromSlash(rel)))
	}
}
