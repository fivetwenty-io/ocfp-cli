package bootstrap

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeHalves writes what a key generator would, with text that names it.
func writeHalves(t *testing.T, path, text string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(text+" private"), 0o600))
	require.NoError(t, os.WriteFile(path+".pub", []byte(text+" public"), 0o600))
}

// The second run starts and ends while the first has written its key and not
// read it yet, so the first finds its files only if no other run has them.
func TestTemporaryKeyPairIsNotSharedWithAnotherRun(t *testing.T) {
	t.Parallel()

	var outer, inner string

	priv, pub, err := generateTemporaryKeyPair(func(path, _ string, _ int) error {
		outer = path
		writeHalves(t, path, "first")

		innerPriv, innerPub, err := generateTemporaryKeyPair(func(path, _ string, _ int) error {
			inner = path
			writeHalves(t, path, "second")

			return nil
		})
		assert.Equal(t, "second private", string(innerPriv))
		assert.Equal(t, "second public", string(innerPub))

		return err
	})

	require.NoError(t, err)
	assert.Equal(t, "first private", string(priv))
	assert.Equal(t, "first public", string(pub))
	assert.NotEqual(t, outer, inner)
}

func TestTemporaryKeyPairLeavesNothingBehind(t *testing.T) {
	t.Parallel()

	failed := errors.New("no key today")
	cases := map[string]struct {
		generate func(t *testing.T, path string) error
		want     error
	}{
		"a pair": {generate: func(t *testing.T, path string) error {
			t.Helper()
			writeHalves(t, path, "a")

			return nil
		}},
		"a failure after both files": {want: failed, generate: func(t *testing.T, path string) error {
			t.Helper()
			writeHalves(t, path, "a")

			return failed
		}},
		"no private half": {want: fs.ErrNotExist, generate: func(*testing.T, string) error { return nil }},
		"no public half": {want: fs.ErrNotExist, generate: func(_ *testing.T, path string) error {
			return os.WriteFile(path, []byte("a"), 0o600)
		}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var dir string

			priv, pub, err := generateTemporaryKeyPair(func(path, _ string, _ int) error {
				dir = filepath.Dir(path)

				// Nobody else can read the key while it is there.
				info, err := os.Stat(dir)
				require.NoError(t, err)
				assert.Equal(t, fs.FileMode(0o700), info.Mode().Perm())
				assert.NotEqual(t, filepath.Clean(os.TempDir()), dir, "the key has a directory of its own")

				return tc.generate(t, path)
			})

			require.ErrorIs(t, err, tc.want)

			if tc.want != nil {
				assert.Nil(t, priv)
				assert.Nil(t, pub)
			}

			assert.NoDirExists(t, dir)
		})
	}
}
