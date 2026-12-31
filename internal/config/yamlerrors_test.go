package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A person has to be able to repair a config that does not load, so the
// error names the file, the line, and the kind, and nothing the file holds.
func TestLoadPlacesAFaultWithoutQuotingTheFile(t *testing.T) {
	t.Parallel()

	for name, line := range map[string]string{
		"wrong type":    `    name: [MADEUPON]`,
		"syntax fault":  `    on: "MADEUPON`,
		"duplicate key": `    before: MADEUPON`,
		"unknown alias": `    on: *MADEUPON`,
		"block header":  `    on: |MADEUPON`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "config.yml")
			body := "blocs:\n  lab:\n    provider: stackit\n    before: MADEUPBEFORE\n" + line + "\n    after: MADEUPAFTER\n"
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

			_, err := config.LoadWithParams(path, "lab")
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "MADEUP")
			assert.Contains(t, err.Error(), path)
			assert.Contains(t, err.Error(), "line 5, column ")
		})
	}
}

// The static override's own refusals name the key and what is wanted there,
// even from inside the network block, and not what the file holds.
func TestLoadNamesTheStaticOverrideKeyAndWhatIsWanted(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ yaml, wanted string }{
		"a bare offset": {"controlPlane: MADEUPON", "a list of offsets, such as [23]"},
		"a bad entry":   {"controlPlane: [MADEUPON]", "a list of offsets, such as [23]"},
		"an empty list": {"controlPlane: []", "exactly one offset"},
		"both keys":     {"controlPlane: [23]\n          control_plane: [24]", "set only controlPlane"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "config.yml")
			body := "blocs:\n  lab:\n    provider: stackit\n    network:\n      statics:\n        mgmt:\n          " + tc.yaml + "\n"
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

			_, err := config.LoadWithParams(path, "lab")
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "MADEUP")
			assert.Contains(t, err.Error(), "network.statics.mgmt.controlPlane")
			assert.Contains(t, err.Error(), tc.wanted)
		})
	}
}
