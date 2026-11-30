package sigchain

import (
	"encoding/base64"
	"go/build"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// testRootFile is the one file that holds the test root.
const testRootFile = "testroots.go"

// TestOnlyTheTagCompilesTheTestRoot reads the package's files the way
// the go command selects them, with and without the ocfp_testroots tag.
// Without the tag, no file the build compiles holds the test root's
// key, so an untagged binary can't carry it. With the tag, the build
// compiles testroots.go in place of shipped.go.
func TestOnlyTheTagCompilesTheTestRoot(t *testing.T) {
	t.Parallel()

	key := base64.StdEncoding.EncodeToString(sshPub(t, rfcKey(t, 0)).Marshal())

	for _, tagged := range []bool{false, true} {
		ctx := build.Default
		ctx.BuildTags = nil

		if tagged {
			ctx.BuildTags = []string{"ocfp_testroots"}
		}

		pkg, err := ctx.ImportDir(".", 0)
		if err != nil {
			t.Fatal(err)
		}

		files := append(append([]string{}, pkg.GoFiles...), pkg.EmbedPatterns...)

		if got := slices.Contains(pkg.GoFiles, testRootFile); got != tagged {
			t.Errorf("tagged %v: the build compiles %s = %v", tagged, testRootFile, got)
		}

		if got := slices.Contains(pkg.GoFiles, "shipped.go"); got == tagged {
			t.Errorf("tagged %v: the build compiles shipped.go = %v", tagged, got)
		}

		holders := 0

		for _, name := range files {
			b, err := os.ReadFile(filepath.Clean(name))
			if err != nil {
				t.Fatal(err)
			}

			if strings.Contains(string(b), key) {
				holders++

				if name != testRootFile {
					t.Errorf("tagged %v: %s holds the test root", tagged, name)
				}
			}
		}

		if want := map[bool]int{false: 0, true: 1}[tagged]; holders != want {
			t.Errorf("tagged %v: %d compiled files hold the test root, want %d", tagged, holders, want)
		}
	}
}
