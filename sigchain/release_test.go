package sigchain

import (
	"strings"
	"testing"
)

// TestReleaseVersion pins the one definition of a release version: any
// version other than a pseudo-version, "(devel)", or a bare VCS
// revision. An empty or unknown version counts as a release, so a
// binary whose version can't be read never runs with the test root.
func TestReleaseVersion(t *testing.T) {
	t.Parallel()

	for v, want := range map[string]bool{
		"v0.6.0":                               true,
		"v1.2.3":                               true,
		"v1.2.3-rc.1":                          true,
		"v0.6.0+dirty":                         true,
		"v2.0.0+incompatible":                  true,
		"v0.6.0-20261129120000-efe1716abcde":   true,
		"0.6.0":                                true,
		"":                                     true,
		"anything else":                        true,
		"EFE1716ABCDE":                         true,
		"efe171":                               true,
		"(devel)":                              false,
		"v0.0.0-20261129120000-efe1716abcde":   false,
		"v0.6.1-0.20261129120000-efe1716abcde": false,
		"v1.2.4-rc.1.0.20261129120000-abcdef1234":    false,
		"v0.6.1-0.20261129120000-efe1716abcde+dirty": false,
		"efe1716":               false,
		"efe1716abcde":          false,
		"efe1716abcde+dirty":    false,
		strings.Repeat("a", 40): false,
		strings.Repeat("a", 64): false,
		strings.Repeat("a", 65): true,
	} {
		if got := ReleaseVersion(v); got != want {
			t.Errorf("ReleaseVersion(%q) = %v, want %v", v, got, want)
		}
	}
}

// TestCheckRelease refuses only the pairing of the test root with a
// release version, with a registered code and a reason that names the
// version and the tag.
func TestCheckRelease(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		testRoots bool
		version   string
		refused   bool
	}{
		{false, "v0.6.0", false},
		{false, "(devel)", false},
		{false, "", false},
		{true, "(devel)", false},
		{true, "v0.6.1-0.20261129120000-efe1716abcde", false},
		{true, "efe1716abcde", false},
		{true, "v0.6.0", true},
		{true, "v0.6.0+dirty", true},
		{true, "", true},
	} {
		err := CheckRelease(c.testRoots, c.version)
		if (err != nil) != c.refused {
			t.Errorf("CheckRelease(%v, %q) = %v, want refused %v", c.testRoots, c.version, err, c.refused)

			continue
		}

		if err == nil {
			continue
		}

		if CodeOf(err) != CodeTestRootsInRelease {
			t.Errorf("CheckRelease(%v, %q) code = %q", c.testRoots, c.version, CodeOf(err))
		}

		for _, want := range []string{"ocfp_testroots", "test root"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the reason %q does not name %q", err, want)
			}
		}

		if c.version != "" && !strings.Contains(err.Error(), c.version) {
			t.Errorf("the reason %q does not name the version", err)
		}
	}
}

// TestCheckBuildReadsThisBinary checks the binary under test, whose
// module version is "(devel)", so it passes with or without the tag.
func TestCheckBuildReadsThisBinary(t *testing.T) {
	t.Parallel()

	if v := ModuleVersion(); v != "(devel)" {
		t.Fatalf("ModuleVersion = %q in a test binary", v)
	}

	if err := CheckBuild(); err != nil {
		t.Errorf("CheckBuild = %v", err)
	}
}
