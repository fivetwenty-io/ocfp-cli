package bastion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// trustFiles are the files that carry the bastion ocfp's trust: the lab
// build target, the trust setting, the build check, the lab build, the
// version output, and the probe and replacement of the bastion's ocfp.
// Paths are relative to the repository root.
var trustFiles = []string{
	"Makefile",
	"docs/init/bastion.md",
	"internal/bastion/binary_trust.go",
	"internal/bastion/binary_trust_test.go",
	"internal/bastion/dry_run_test.go",
	"internal/bastion/ocfp_cli_phase_test.go",
	"internal/bastion/ocfp_cli_source.go",
	"internal/bastion/ocfp_cli_source_test.go",
	"internal/bastion/phases.go",
	"internal/bastion/provision/ocfp_release.go",
	"internal/bastion/provision/ocfp_release_test.go",
	"internal/bastion/trust_files_name_test.go",
	"internal/bastion/worker_service.go",
	"internal/bastion/worker_service_test.go",
	"internal/commands/version.go",
	"internal/commands/version_test.go",
	"internal/config/bastion_ocfp_cli_test.go",
	"internal/config/config.go",
	"internal/workerunit/scripts.go",
	"internal/workerunit/scripts_test.go",
	"scripts/ci/tests/test_build_lab.sh",
}

// TestTrustFilesNameNoManagingProduct keeps the managing system's product
// name out of the trust files, in their paths and their text, in any case.
// The name is spelled from its code points, so this file doesn't hold it.
func TestTrustFilesNameNoManagingProduct(t *testing.T) {
	t.Parallel()

	name := string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})
	root := filepath.Join("..", "..")

	for _, rel := range trustFiles {
		if strings.Contains(strings.ToLower(rel), name) {
			t.Errorf("%s names the managing system's product in its path", rel)
		}

		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) // #nosec G304 -- a fixed list of repository files
		if err != nil {
			t.Errorf("reading %s: %v", rel, err)

			continue
		}

		for i, line := range strings.Split(string(data), "\n") {
			if strings.Contains(strings.ToLower(line), name) {
				t.Errorf("%s:%d names the managing system's product", rel, i+1)
			}
		}
	}
}
