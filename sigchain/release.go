package sigchain

import (
	"regexp"
	"runtime/debug"
	"strings"
)

// CodeTestRootsInRelease refuses to start a binary that trusts the
// public test root and carries a release version. A release only ever
// trusts the shipped roots.
const CodeTestRootsInRelease = "TEST_ROOTS_IN_RELEASE"

// develVersion is the module version Go stamps on a build that has no
// version control information.
const develVersion = "(devel)"

// pseudoVersionForm is a Go module pseudo-version, such as
// v0.0.0-20261129120000-0123456789ab, v1.2.4-0.20261129120000-0123456789ab,
// or v1.2.4-rc.1.0.20261129120000-0123456789ab, with optional build
// metadata such as +dirty. It is the form golang.org/x/mod/module
// recognizes.
var pseudoVersionForm = regexp.MustCompile(`^v[0-9]+\.(0\.0-|\d+\.\d+-([^+]*\.)?0\.)\d{14}-[A-Za-z0-9]+(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

// revisionForm is a bare version control revision, an abbreviated or
// full SHA-1 or SHA-256 commit hash, with an optional +dirty.
var revisionForm = regexp.MustCompile(`^[0-9a-f]{7,64}(\+dirty)?$`)

// ReleaseVersion reports whether v, a module version, is a release
// version. A release version is any version that isn't a pseudo-version,
// "(devel)", or a bare VCS revision. An empty version counts as a
// release, so a binary whose version can't be read is treated as one.
//
// This is the one definition of a release version, and every refusal of
// the test root in a release reads it.
func ReleaseVersion(v string) bool {
	switch {
	case v == develVersion:
		return false
	case strings.Count(v, "-") >= 2 && pseudoVersionForm.MatchString(v):
		return false
	case revisionForm.MatchString(v):
		return false
	}

	return true
}

// CheckRelease refuses a binary that trusts the public test root and
// carries a release version, with CodeTestRootsInRelease and a reason
// for the operator. It returns nil for every other pairing.
func CheckRelease(testRoots bool, version string) error {
	if !testRoots || !ReleaseVersion(version) {
		return nil
	}

	shown := version
	if shown == "" {
		shown = "an unknown version"
	}

	return refuse(CodeTestRootsInRelease,
		"this binary was built with the ocfp_testroots tag, so it trusts the public test root, and its version %s is a release version; "+
			"a release must trust only the shipped roots, so build it without the tag, or build a development copy that carries a pseudo-version", shown)
}

// ModuleVersion returns the main module's version that Go stamped on
// this binary, or the empty string when the binary carries no build
// information.
func ModuleVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}

	return bi.Main.Version
}

// CheckBuild applies CheckRelease to this binary, from TestRoots and
// ModuleVersion. A command that installs or runs a worker calls it
// before it does anything else.
func CheckBuild() error { return CheckRelease(TestRoots(), ModuleVersion()) }
