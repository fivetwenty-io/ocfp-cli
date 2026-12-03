package keyfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// safeRCWith writes a ~/.saferc of the given vaults, as name to url and
// token, with current selected, under a home of the test's own.
func safeRCWith(t *testing.T, current string, vaults map[string][2]string) string {
	t.Helper()

	var b strings.Builder

	b.WriteString("current: " + current + "\nvaults:\n")

	for name, v := range vaults {
		b.WriteString("  " + name + ":\n    url: " + v[0] + "\n    token: " + v[1] + "\n")
	}

	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, ".saferc"), []byte(b.String()), 0o600))
	t.Setenv("HOME", home)

	return home
}

// A target safe local registered only repeats the bloc's own target when
// both name one URL and it holds no token but the one the bloc's target
// holds. Genesis refuses every command while two targets share a URL, so
// that one is redundant. Every other target stays, and so does a redundant
// one that is current.
func TestRedundantLocalTargets(t *testing.T) {
	const url, other = "http://127.0.0.1:18592", "http://127.0.0.1:18593"

	for name, tc := range map[string]struct {
		current string
		vaults  map[string][2]string
		want    []string
	}{
		"repeats": {current: "lab-inception", vaults: map[string][2]string{
			"lab-inception": {url, "t1"}, "lab-inception-local": {url + "/", "t1"},
		}, want: []string{"lab-inception-local"}},
		"two blocs": {current: "ops", vaults: map[string][2]string{
			"a-inception": {url, "t1"}, "a-inception-local": {url, "t1"},
			"b-inception": {other, "t2"}, "b-inception-local": {other, "t2"},
			"ops": {"https://ops.example:8200", "t3"},
		}, want: []string{"a-inception-local", "b-inception-local"}},
		"no own target": {current: "ops", vaults: map[string][2]string{
			"lab-inception-local": {url, "t1"},
		}},
		"another URL": {current: "ops", vaults: map[string][2]string{
			"lab-inception": {other, "t1"}, "lab-inception-local": {url, "t1"},
		}},
		"another token": {current: "ops", vaults: map[string][2]string{
			"lab-inception": {url, "old"}, "lab-inception-local": {url, "t1"},
		}},
		"no token of its own": {current: "ops", vaults: map[string][2]string{
			"lab-inception": {url, "t1"}, "lab-inception-local": {url, `""`},
		}, want: []string{"lab-inception-local"}},
		"own target without a token": {current: "ops", vaults: map[string][2]string{
			"lab-inception": {url, `""`}, "lab-inception-local": {url, "t1"},
		}},
		"no token at all": {current: "ops", vaults: map[string][2]string{
			"lab-inception": {url, `""`}, "lab-inception-local": {url, `""`},
		}},
		"current": {current: "lab-inception-local", vaults: map[string][2]string{
			"lab-inception": {url, "t1"}, "lab-inception-local": {url, "t1"},
		}},
		"not an inception vault": {current: "ops", vaults: map[string][2]string{
			"lab-mgmt": {url, "t1"}, "lab-mgmt-local": {url, "t1"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			safeRCWith(t, tc.current, tc.vaults)
			assert.Equal(t, tc.want, RedundantLocalTargets())
		})
	}

	t.Run("no saferc", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		assert.Empty(t, RedundantLocalTargets())
	})
}

// DropRedundantLocalTargets deletes each redundant target and says which
// it deleted. A failed delete is reported and does not stop the others.
func TestDropRedundantLocalTargets(t *testing.T) {
	const url, other = "http://127.0.0.1:18592", "http://127.0.0.1:18593"

	safeRCWith(t, "ops", map[string][2]string{
		"a-inception": {url, "t1"}, "a-inception-local": {url, "t1"},
		"b-inception": {other, "t2"}, "b-inception-local": {other, "t2"},
	})

	var asked []string

	dropped, err := DropRedundantLocalTargets(context.Background(), func(_ context.Context, name string) error {
		asked = append(asked, name)
		if name == "a-inception-local" {
			return errors.New("safe failed")
		}

		return nil
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "a-inception-local")
	assert.Equal(t, []string{"a-inception-local", "b-inception-local"}, asked)
	assert.Equal(t, []string{"b-inception-local"}, dropped)
}
