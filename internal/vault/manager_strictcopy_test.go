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
			require.ErrorContains(t, err, nothingRemoved)
			require.ErrorContains(t, err, "run the migration again")

			f.requireKept(t)
			assert.False(t, migratedOf(t, migrateBloc))
			assert.Empty(t, readGenesisCalls(t, f.genesisLog))
		})
	}
}

// nothingRemoved is what a migration that stops early says of its source.
const nothingRemoved = "nothing was removed from the inception vault"

// A copy that stopped partway left some keys in the management vault. Once
// the cause is fixed, the same command goes past them and finishes.
func TestMigrateFinishesAfterACopyThatStoppedPartway(t *testing.T) {
	const (
		first = "secret/config/mybloc"
		last  = "secret/zone"
	)

	for _, mode := range copyModes() {
		t.Run(fmt.Sprintf("mode %d", mode), func(t *testing.T) {
			f := newMigration(t)
			f.inception.put(last, map[string]any{"name": "z1"})

			// The concise copy writes as it walks, so it has written the first
			// path by now. The other mode walks everything before it writes.
			f.inception.denyWhen(func(m, p string) bool {
				taken, _ := filepath.Glob(filepath.Join(f.vaultDir, "snapshots", "inception", "*.json"))

				return len(taken) > 0 && m == http.MethodGet && p == last
			})

			//nolint:exhaustruct // zero is off
			opts := &MigrateOptions{Force: true, OutputMode: mode}

			err := f.mgr.Migrate(opts)
			require.ErrorContains(t, err, last)
			require.ErrorContains(t, err, nothingRemoved)

			if mode == output.ModeConcise {
				require.Equal(t, "example.com", f.mgmt.get(first, "domain"), "the copy stopped before it wrote anything")
			}

			require.Nil(t, f.mgmt.get(last, "name"))
			require.False(t, migratedOf(t, migrateBloc))
			f.inception.denyWhen(nil)

			require.NoError(t, f.mgr.Migrate(opts))
			f.requireFinished(t)
			assert.Equal(t, "example.com", f.mgmt.get(first, "domain"))
			assert.Equal(t, "z1", f.mgmt.get(last, "name"))
		})
	}
}

// The snapshot is the copy of last resort, so a migration without a whole
// one never starts its copy.
func TestMigrateDoesNotStartWithoutAWholeSnapshot(t *testing.T) {
	for _, method := range []string{http.MethodGet, "LIST"} {
		t.Run(method, func(t *testing.T) {
			f := newMigration(t)

			// The compare reads each path once. The next read is the export's.
			reads := 0
			f.inception.denyWhen(func(m, p string) bool {
				if m == method && p == seedPath {
					reads++
				}

				return reads > 1 && m == method && p == seedPath
			})

			//nolint:exhaustruct // zero is off
			err := f.mgr.Migrate(&MigrateOptions{Force: true, UnsealSharesSaved: true, OutputMode: output.ModeConcise})
			require.ErrorContains(t, err, "snapshot creation failed")
			require.ErrorContains(t, err, seedPath)
			require.ErrorContains(t, err, "nothing was copied")
			require.ErrorContains(t, err, nothingRemoved)
			require.NotContains(t, err.Error(), "inception-seed")

			taken, _ := filepath.Glob(filepath.Join(f.vaultDir, "snapshots", "inception", "*.json"))
			assert.Empty(t, taken, "a snapshot with a gap was kept")
			assert.Nil(t, f.mgmt.get(seedPath, "seed"))
			assert.Nil(t, f.mgmt.get("secret/config/mybloc", "domain"))
			assert.False(t, migratedOf(t, migrateBloc))
			f.inception.denyWhen(nil)
			f.requireKept(t)
		})
	}
}
