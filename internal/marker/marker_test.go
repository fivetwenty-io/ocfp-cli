package marker_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/marker"
)

// TestHeldTellsAbsentFromUnreadable checks that a marker is absent only when
// nothing is at its path, and that anything else that is no regular file is
// an error rather than an answer.
func TestHeldTellsAbsentFromUnreadable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	file := filepath.Join(dir, "held")

	err := os.WriteFile(file, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	dangling := filepath.Join(dir, "dangling")

	err = os.Symlink(filepath.Join(dir, "gone"), dangling)
	if err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "link")

	err = os.Symlink(file, link)
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		path string
		held bool
		bad  bool
	}{
		"a file":                          {path: file, held: true},
		"a link to a file":                {path: link, held: true},
		"nothing":                         {path: filepath.Join(dir, "absent")},
		"nothing, in a missing dir":       {path: filepath.Join(dir, "no", "absent")},
		"a directory":                     {path: dir, bad: true},
		"a link to nothing":               {path: dangling, bad: true},
		"a link to a missing directory":   {path: filepath.Join(dangling, "bloc", "marker"), bad: true},
		"a file in the directory's stead": {path: filepath.Join(file, "marker"), bad: true},
	} {
		held, err := marker.Held(tc.path)
		if held != tc.held || (err != nil) != tc.bad {
			t.Errorf("%s: held is %v with error %v", name, held, err)
		}
	}

	_, err = marker.Held(dir)
	if !errors.Is(err, marker.ErrNotRegular) {
		t.Errorf("a directory gives %v, want ErrNotRegular", err)
	}
}
