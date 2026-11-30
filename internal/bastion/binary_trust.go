package bastion

import (
	"debug/buildinfo"
	"fmt"
	"runtime/debug"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

const (
	// testRootsTag is the build tag that puts the public RFC 8032 test
	// root in place of the shipped signing roots.
	testRootsTag = "ocfp_testroots"

	// labBinaryName is the lab binary that make build-lab writes to the
	// checkout's build directory.
	labBinaryName = "ocfp-linux-amd64-lab"
)

// The refusals of a local ocfp binary whose build doesn't match the trust.
const (
	// CodeOCFPCLIBuildUnreadable refuses a local binary whose Go build
	// information can't be read, so nothing shows which roots it trusts.
	CodeOCFPCLIBuildUnreadable = "OCFP_CLI_BUILD_UNREADABLE"
	// CodeOCFPCLITrustMismatch refuses a local binary that trusts other
	// signing roots than the bloc's trust setting names.
	CodeOCFPCLITrustMismatch = "OCFP_CLI_TRUST_MISMATCH"
)

// binaryBuild is what a local ocfp binary's Go build information says.
type binaryBuild struct {
	// TestRoots reports that the binary was built with the ocfp_testroots
	// tag, so it trusts the public test root.
	TestRoots bool
}

// readBinaryBuild reads the Go build information of the binary at path.
// A binary whose build information can't be read is refused, because
// nothing then shows which roots it trusts.
func readBinaryBuild(path string) (binaryBuild, error) {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return binaryBuild{}, &sigchain.Error{
			Code: CodeOCFPCLIBuildUnreadable,
			Detail: fmt.Sprintf("the Go build information of %s can't be read (%v), so nothing shows which signing roots it trusts; "+
				"build it with make build-linux, or with make build-lab for a bloc whose %s is test", path, err, ocfpCLITrustSetting),
		}
	}

	return buildFromInfo(info), nil
}

// buildFromInfo reads the build settings that the trust check needs.
func buildFromInfo(info *debug.BuildInfo) binaryBuild {
	var b binaryBuild

	for _, s := range info.Settings {
		if s.Key == "-tags" {
			b.TestRoots = hasTag(s.Value, testRootsTag)
		}
	}

	return b
}

// hasTag reports whether a -tags setting, a comma-separated list, names
// tag.
func hasTag(tags, tag string) bool {
	for _, t := range strings.FieldsFunc(tags, func(r rune) bool { return r == ',' || r == ' ' }) {
		if t == tag {
			return true
		}
	}

	return false
}

// checkBinaryTrust refuses the local binary at path unless its build
// trusts the roots that trust names: the shipped roots for release, and
// the public test root, from the ocfp_testroots tag, for test. It runs
// before the bloc build uploads a binary to be the bastion's root-run
// ocfp.
func checkBinaryTrust(path string, trust ocfpCLITrust) (binaryBuild, error) {
	b, err := readBinaryBuild(path)
	if err != nil {
		return binaryBuild{}, err
	}

	switch {
	case trust == ocfpCLITrustTest && !b.TestRoots:
		return binaryBuild{}, &sigchain.Error{
			Code: CodeOCFPCLITrustMismatch,
			Detail: fmt.Sprintf("%s trusts the shipped signing roots, and this bloc's %s is test, so its bastion needs the lab binary; "+
				"build it with make build-lab, which writes build/%s", path, ocfpCLITrustSetting, labBinaryName),
		}
	case trust != ocfpCLITrustTest && b.TestRoots:
		return binaryBuild{}, &sigchain.Error{
			Code: CodeOCFPCLITrustMismatch,
			Detail: fmt.Sprintf("%s was built with the %s tag, so it trusts the public test root, and this bloc's %s is release; "+
				"build it with make build-linux, or set the trust to test for a lab bloc, whose binary make build-lab builds",
				path, testRootsTag, ocfpCLITrustSetting),
		}
	}

	return b, nil
}

// isTrustRefusal reports whether err refuses a binary for its trust,
// which the bloc build never passes over with a warning.
func isTrustRefusal(err error) bool {
	switch sigchain.CodeOf(err) {
	case CodeOCFPCLIBuildUnreadable, CodeOCFPCLITrustMismatch:
		return true
	default:
		return false
	}
}
