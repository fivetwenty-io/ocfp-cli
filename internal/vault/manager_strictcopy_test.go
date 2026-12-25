package vault

import (
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/output"
)

// copyModes are the two ways the first copy walks the inception vault.
func copyModes() []output.Mode {
	return []output.Mode{output.ModeConcise, output.ModeJSON}
}

// A copy that passes over a folder it cannot read or list would let the
// migration go on to its record and to the end of the inception vault.
func TestFirstCopyStopsAtAFolderItCannotReadOrList(t *testing.T) {
	const folder = "secret/mybloc/mgmt"

	for _, mode := range copyModes() {
		for _, method := range []string{http.MethodGet, "LIST"} {
			t.Run(fmt.Sprintf("mode %d %s", mode, method), func(t *testing.T) {
				f := newMigration(t)
				f.inception.denyWhen(func(m, p string) bool { return m == method && p == folder })

				_, err := f.mgr.streamingMigrateWithValidation("mybloc-inception", "mybloc-mgmt", mode)
				require.ErrorContains(t, err, folder)
			})
		}
	}
}

// A folder that turns unreadable after the compare and the snapshot stops
// the run before it records anything or ends the inception vault.
func TestMigrateRecordsNothingWhenTheCopyCannotListAFolder(t *testing.T) {
	const folder = "secret/mybloc/mgmt"

	for _, mode := range copyModes() {
		t.Run(fmt.Sprintf("mode %d", mode), func(t *testing.T) {
			f := newMigration(t)
			f.inception.denyWhen(func(m, p string) bool {
				taken, _ := filepath.Glob(filepath.Join(f.vaultDir, "snapshots", "inception", "*.json"))

				return len(taken) > 0 && m == "LIST" && p == folder
			})

			//nolint:exhaustruct // zero is off
			err := f.mgr.Migrate(&MigrateOptions{Force: true, UnsealSharesSaved: true, OutputMode: mode})
			require.ErrorContains(t, err, folder)

			f.requireKept(t)
			assert.False(t, migratedOf(t, migrateBloc))
			assert.Empty(t, readGenesisCalls(t, f.genesisLog))
		})
	}
}
