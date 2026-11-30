package bastion

import (
	"bufio"
	"bytes"
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

const (
	// testRootsTag is the build tag that puts the public RFC 8032 test
	// root in place of the shipped signing roots.
	testRootsTag = "ocfp_testroots"

	// labBinaryName is the lab binary that make build-lab writes to the
	// checkout's build directory.
	labBinaryName = "ocfp-linux-amd64-lab"

	// linuxBinaryName is the binary that make build-linux writes to the
	// checkout's build directory.
	linuxBinaryName = "ocfp-linux-amd64"

	// labBuildTarget is the Makefile target that builds the lab binary.
	labBuildTarget = "build-lab"

	// ocfpModulePath is the module a checkout's go.mod names when the
	// checkout can build the lab binary.
	ocfpModulePath = "github.com/fivetwenty-io/ocfp-cli"

	// gitCommitStamp is the linker flag that stamps a build's commit.
	gitCommitStamp = ocfpModulePath + "/internal/version.GitCommit="

	// labBuildOutputLines is how much of a failed lab build's output the
	// refusal carries.
	labBuildOutputLines = 20
)

// The refusals of a local ocfp binary whose build doesn't match the trust.
const (
	// CodeOCFPCLIBuildUnreadable refuses a local binary whose Go build
	// information can't be read, so nothing shows which roots it trusts.
	CodeOCFPCLIBuildUnreadable = "OCFP_CLI_BUILD_UNREADABLE"
	// CodeOCFPCLITrustMismatch refuses a local binary that trusts other
	// signing roots than the bloc's trust setting names.
	CodeOCFPCLITrustMismatch = "OCFP_CLI_TRUST_MISMATCH"
	// CodeOCFPCLILabCheckoutMissing refuses a test bloc when no checkout is
	// found to build the lab binary in.
	CodeOCFPCLILabCheckoutMissing = "OCFP_CLI_LAB_CHECKOUT_MISSING"
	// CodeOCFPCLILabBuildFailed refuses a test bloc whose lab binary the
	// bloc build couldn't make.
	CodeOCFPCLILabBuildFailed = "OCFP_CLI_LAB_BUILD_FAILED"
)

// errLabBinaryNotBuilt reports, in a dry run, that the lab binary is
// missing and only a real run builds it.
var errLabBinaryNotBuilt = errors.New("the lab binary is missing, and only a real run builds it")

// binaryBuild is what a local ocfp binary's Go build information says.
type binaryBuild struct {
	// TestRoots reports that the binary was built with the ocfp_testroots
	// tag, so it trusts the public test root.
	TestRoots bool
	// Commit is the commit the build stamped, which is empty when the
	// build stamped none.
	Commit string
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
		switch s.Key {
		case "-tags":
			b.TestRoots = hasTestRootsTag(s.Value)
		case "-ldflags":
			b.Commit = stampedCommit(s.Value)
		}
	}

	return b
}

// stampedCommit returns the commit that an -ldflags setting stamps into the
// version package, or "" when it stamps none.
func stampedCommit(ldflags string) string {
	_, rest, found := strings.Cut(ldflags, gitCommitStamp)
	if !found {
		return ""
	}

	if end := strings.IndexAny(rest, " \t'\""); end >= 0 {
		rest = rest[:end]
	}

	return rest
}

// hasTestRootsTag reports whether a -tags setting, a list separated by
// commas or spaces, names the ocfp_testroots tag.
func hasTestRootsTag(tags string) bool {
	for _, t := range strings.FieldsFunc(tags, func(r rune) bool { return r == ',' || r == ' ' }) {
		if t == testRootsTag {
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

// isTrustRefusal reports whether err refuses a binary for its trust, or
// reports that the bloc build couldn't make the binary its trust needs. The
// bloc build never passes over either with a warning, because the bastion
// would go on running an ocfp with roots the operator didn't choose.
func isTrustRefusal(err error) bool {
	switch sigchain.CodeOf(err) {
	case CodeOCFPCLIBuildUnreadable, CodeOCFPCLITrustMismatch,
		CodeOCFPCLILabCheckoutMissing, CodeOCFPCLILabBuildFailed:
		return true
	default:
		return false
	}
}

// labBuildTools are the two commands the bloc build runs in a checkout to
// keep its lab binary current. Tests replace them, so no test runs git or
// make in a real checkout.
type labBuildTools struct {
	// HeadCommit returns the full hash of the checkout's HEAD.
	HeadCommit func(ctx context.Context, dir string) (string, error)
	// Build runs make build-lab in the checkout.
	Build func(ctx context.Context, dir string) error
}

// labTools is the pair the bloc build uses outside tests.
var labTools = labBuildTools{HeadCommit: gitHeadCommit, Build: makeBuildLab}

// gitHeadCommit returns the full hash of the checkout's HEAD.
func gitHeadCommit(ctx context.Context, dir string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output() // #nosec G204 -- dir is one of the fixed checkout candidates
	if err != nil {
		return "", fmt.Errorf("reading the HEAD of %s: %w", dir, err)
	}

	return strings.TrimSpace(string(out)), nil
}

// makeBuildLab runs make build-lab in the checkout, and on failure returns
// the end of its output.
func makeBuildLab(ctx context.Context, dir string) error {
	out, err := exec.CommandContext(ctx, "make", "-C", dir, labBuildTarget).CombinedOutput() // #nosec G204 -- dir is one of the fixed checkout candidates
	if err != nil {
		return fmt.Errorf("%w: %s", err, lastLines(out, labBuildOutputLines))
	}

	return nil
}

// lastLines returns at most n trailing lines of out.
func lastLines(out []byte, n int) string {
	var lines []string

	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}

	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}

	return strings.Join(lines, "\n")
}

// isOCFPCheckout reports whether dir holds a checkout of ocfp that can run
// make build-lab: its go.mod names the ocfp module, and it has a Makefile.
func isOCFPCheckout(dir string) bool {
	if !fileExists(filepath.Join(dir, "Makefile")) {
		return false
	}

	mod, err := os.ReadFile(filepath.Join(dir, "go.mod")) // #nosec G304 -- dir is one of the fixed checkout candidates
	if err != nil {
		return false
	}

	for _, line := range strings.Split(string(mod), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "module" {
			return fields[1] == ocfpModulePath
		}
	}

	return false
}

// labBinaryStale reports whether the lab binary at path needs building,
// and why: it is missing, its build can't be read, the checkout's HEAD
// can't be read, or it was built from another commit than HEAD.
func labBinaryStale(path, head string, headErr error) (bool, string) {
	if !fileExists(path) {
		return true, "it is missing"
	}

	if headErr != nil {
		return true, "the checkout's HEAD can't be read"
	}

	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return true, "its build information can't be read"
	}

	commit := buildFromInfo(info).Commit
	if commit == "" || !strings.HasPrefix(head, commit) {
		return true, fmt.Sprintf("it was built from commit %q, and the checkout's HEAD is %s", commit, head)
	}

	return false, ""
}

// resolveLabOCFPBinary returns the lab binary for a bloc whose trust is
// test. An existing OCFP_BINARY_PATH wins, as it does for the local
// source, and the trust check still guards it. Otherwise the bloc build
// finds the first ocfp checkout among the local source's search places and
// runs make build-lab there when the lab binary is missing or was built
// from another commit than the checkout's HEAD. A dry run builds nothing
// and says what it would build.
func (m *Manager) resolveLabOCFPBinary(ctx context.Context) (string, error) {
	if env := os.Getenv(envOCFPBinaryPath); env != "" {
		if info, err := os.Stat(env); err == nil && info.Mode().IsRegular() { // #nosec G703 -- path is operator-supplied OCFP_BINARY_PATH
			return env, nil
		}
	}

	checkouts := localOCFPCheckouts()

	for _, dir := range checkouts {
		if !isOCFPCheckout(dir) {
			continue
		}

		return m.refreshLabBinary(ctx, dir)
	}

	return "", &sigchain.Error{
		Code: CodeOCFPCLILabCheckoutMissing,
		Detail: fmt.Sprintf("this bloc's %s is test, and no ocfp checkout was found to run make %s in (searched: %s); "+
			"run ocfp from a checkout, or build the lab binary with make %s and set %s to it",
			ocfpCLITrustSetting, labBuildTarget, strings.Join(checkouts, ", "), labBuildTarget, envOCFPBinaryPath),
	}
}

// refreshLabBinary builds the checkout's lab binary when it is stale, and
// returns its path.
func (m *Manager) refreshLabBinary(ctx context.Context, dir string) (string, error) {
	lab := filepath.Join(dir, "build", labBinaryName)

	head, headErr := labTools.HeadCommit(ctx, dir)

	stale, why := labBinaryStale(lab, head, headErr)
	if !stale {
		m.log.Infow("The lab ocfp build is current", "binary", lab, "commit", head)

		return lab, nil
	}

	if m.isDryRun() {
		m.logDryRun("run make "+labBuildTarget+" in the checkout", "checkout", dir, "reason", why)

		if !fileExists(lab) {
			return "", fmt.Errorf("%s: %w", lab, errLabBinaryNotBuilt)
		}

		return lab, nil
	}

	m.log.Infow("Building the lab ocfp", "checkout", dir, "target", labBuildTarget, "reason", why)

	if err := labTools.Build(ctx, dir); err != nil {
		return "", &sigchain.Error{
			Code:   CodeOCFPCLILabBuildFailed,
			Detail: fmt.Sprintf("make %s failed in %s: %v", labBuildTarget, dir, err),
		}
	}

	if !fileExists(lab) {
		return "", &sigchain.Error{
			Code:   CodeOCFPCLILabBuildFailed,
			Detail: fmt.Sprintf("make %s in %s finished without writing %s", labBuildTarget, dir, lab),
		}
	}

	return lab, nil
}

// ocfpWant is the ocfp the bloc build installs on the bastion: the signing
// roots its trust needs, and for a local binary its sha256 digest. A
// release has no digest here, because the bastion checks the archive
// against the release's verified digests.
type ocfpWant struct {
	Roots  string
	Digest string
}

// signingRootsFor names the signing roots a trust needs, as ocfp's version
// output names them.
func signingRootsFor(trust ocfpCLITrust) string {
	if trust == ocfpCLITrustTest {
		return workerunit.SigningRootsTest
	}

	return workerunit.SigningRootsShipped
}

// wantedOCFP settles the ocfp the bloc build would install, building the
// lab binary when a test bloc needs it, and checking a local binary's
// trust before it reads its digest.
func (m *Manager) wantedOCFP(ctx context.Context) (ocfpWant, error) {
	spec, err := m.ocfpCLIInstallSpec()
	if err != nil {
		return ocfpWant{}, err
	}

	if spec.Source != ocfpCLISourceLocal {
		return ocfpWant{Roots: signingRootsFor(spec.Trust)}, nil
	}

	trust, path, err := m.localOCFPBinary(ctx)
	if err != nil {
		return ocfpWant{}, err
	}

	if _, err := checkBinaryTrust(path, trust); err != nil {
		return ocfpWant{}, fmt.Errorf("refused to upload %s to the bastion: %w", path, err)
	}

	digest, err := calculateFileSHA256(path)
	if err != nil {
		return ocfpWant{}, fmt.Errorf("failed to calculate local binary checksum: %w", err)
	}

	return ocfpWant{Roots: signingRootsFor(trust), Digest: digest}, nil
}

// differs says how the bastion's ocfp differs from the wanted one, or
// returns "" when it is the wanted one. An ocfp that names no signing
// roots differs, because nothing shows which roots it trusts.
func (w ocfpWant) differs(state workerunit.OCFPState) string {
	switch {
	case state.SigningRoots != w.Roots:
		roots := state.SigningRoots
		if roots == "" {
			roots = "unknown"
		}

		return fmt.Sprintf("it trusts the %s signing roots, and the bloc's trust needs the %s roots", roots, w.Roots)
	case w.Digest != "" && state.Digest != w.Digest:
		return "its digest differs from the binary the bloc build installs"
	default:
		return ""
	}
}

// settled reports whether the bastion's ocfp, after an update, is the
// wanted one. A release that predates the signing roots field names none,
// and it still counts, because the update has just installed it from a
// verified release, and a release only ever trusts the shipped roots.
func (w ocfpWant) settled(state workerunit.OCFPState) bool {
	if w.Digest == "" && w.Roots == workerunit.SigningRootsShipped && state.SigningRoots == "" {
		return true
	}

	return w.differs(state) == ""
}
