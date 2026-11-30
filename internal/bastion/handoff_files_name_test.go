package bastion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// handoffFiles are the files that record the bastion's host key and hand
// the first-run code to the browser: the bastion leaf, the host key record
// and its script, the step lists, the readiness wait, the close's hand-off
// and its fallback, and first-run open. Paths are relative to the
// repository root.
var handoffFiles = []string{
	"internal/bastion/firstrun_handoff.go",
	"internal/bastion/firstrun_handoff_test.go",
	"internal/bastion/firstrun_summary.go",
	"internal/bastion/firstrun_summary_test.go",
	"internal/bastion/handoff_files_name_test.go",
	"internal/bastion/host_key_record.go",
	"internal/bastion/host_key_record_test.go",
	"internal/bastion/init.go",
	"internal/bastion/modes.go",
	"internal/bastion/provision/bastion_record.go",
	"internal/bastion/provision/bastion_record_test.go",
	"internal/commands/firstrun.go",
	"internal/commands/firstrun_cmd_test.go",
	"internal/firstrun/ready.go",
	"internal/firstrun/ready_test.go",
	"internal/vault/bastion_record.go",
	"internal/vault/bastion_record_test.go",
}

// TestHandoffFilesNameNoManagingProduct keeps the managing system's
// product name out of the hand-off files, in their paths and their text,
// in any case. The name is spelled from its code points, so this file
// doesn't hold it.
func TestHandoffFilesNameNoManagingProduct(t *testing.T) {
	t.Parallel()

	name := string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})
	root := filepath.Join("..", "..")

	for _, rel := range handoffFiles {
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
