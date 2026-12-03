package workerunit_test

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

// enrollmentFiles are the files of the bastion's enrollment outside this
// package, and the files that keep one safe target at an inception
// vault's URL for the jobs the worker runs, as paths from the module's
// root. The CLI is public, so none of them may name the managing system.
var enrollmentFiles = []string{
	"internal/commands/worker_enroll.go",
	"internal/commands/worker_enroll_test.go",
	"internal/bastion/worker_service.go",
	"internal/bastion/worker_service_test.go",
	"internal/bastion/worker_mode_test.go",
	"internal/commands/init.go",
	"internal/commands/bastion.go",
	"internal/config/bastion_worker_test.go",
	"docs/init/bastion.md",
	"docs/runbooks/pve/05-bastion-init.md",
	"internal/keyfile/saferc_local.go",
	"internal/keyfile/saferc_local_test.go",
	"internal/commands/vault_reconcile.go",
	"internal/commands/inception_one_target_test.go",
	"internal/commands/bosh.go",
	"internal/jobexec/genesissafe.go",
	"internal/jobexec/genesissafe_unix_test.go",
	"internal/jobexec/genesisinfo.go",
	"internal/jobexec/genesisrun.go",
}

// TestEnrollmentNeverNamesTheManagingSystem searches every file of this
// package, its test data included, and the enrollment's other files for
// the managing system's name, in their paths and their contents.
func TestEnrollmentNeverNamesTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := closedName()

	check := func(path string) {
		if strings.Contains(strings.ToLower(path), name) {
			t.Errorf("the path %s holds the name", path)
		}

		b, err := os.ReadFile(path)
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

	for _, rel := range enrollmentFiles {
		check(filepath.Join("..", "..", filepath.FromSlash(rel)))
	}
}
