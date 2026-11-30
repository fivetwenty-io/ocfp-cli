package bastion

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// buildProbeBinary builds a small Go program, with the ocfp_testroots
// tag when tagged is true, so a test reads real build information. The
// build cache keeps it quick, and it reaches no network.
func buildProbeBinary(t *testing.T, tagged bool, ldflags string) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/probe\n\ngo 1.21\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600))

	bin := filepath.Join(dir, "probe")
	args := []string{"build", "-buildvcs=false", "-o", bin}

	if tagged {
		args = append(args, "-tags", testRootsTag)
	}

	if ldflags != "" {
		args = append(args, "-ldflags", ldflags)
	}

	cmd := exec.Command("go", append(args, ".")...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "CGO_ENABLED=0", "GOPROXY=off")

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go build: %s", out)

	return bin
}

func TestHasTestRootsTagReadsTheTagList(t *testing.T) {
	t.Parallel()

	assert.True(t, hasTestRootsTag("ocfp_testroots"))
	assert.True(t, hasTestRootsTag("netgo,ocfp_testroots"))
	assert.True(t, hasTestRootsTag("netgo ocfp_testroots"))
	assert.False(t, hasTestRootsTag("netgo"))
	assert.False(t, hasTestRootsTag("ocfp_testroots_off,not_ocfp_testroots"))
	assert.False(t, hasTestRootsTag(""))
}

func TestBuildFromInfoReadsTheTags(t *testing.T) {
	t.Parallel()

	tagged := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "-tags", Value: "netgo,ocfp_testroots"}}}
	assert.True(t, buildFromInfo(tagged).TestRoots)

	untagged := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "CGO_ENABLED", Value: "0"}}}
	assert.False(t, buildFromInfo(untagged).TestRoots)
}

func TestCheckBinaryTrustMatchesTheBuild(t *testing.T) {
	t.Parallel()

	shipped := buildProbeBinary(t, false, "")
	lab := buildProbeBinary(t, true, "")

	b, err := checkBinaryTrust(shipped, ocfpCLITrustRelease)
	require.NoError(t, err)
	assert.False(t, b.TestRoots)

	b, err = checkBinaryTrust(lab, ocfpCLITrustTest)
	require.NoError(t, err)
	assert.True(t, b.TestRoots)
}

// TestCheckBinaryTrustRefusesTestRootsForARelease checks that a binary
// that trusts the public test root never goes to a bloc that trusts the
// shipped roots.
func TestCheckBinaryTrustRefusesTestRootsForARelease(t *testing.T) {
	t.Parallel()

	lab := buildProbeBinary(t, true, "")

	_, err := checkBinaryTrust(lab, ocfpCLITrustRelease)
	require.Error(t, err)
	assert.Equal(t, CodeOCFPCLITrustMismatch, sigchain.CodeOf(err))

	for _, want := range []string{lab, "public test root", "make build-lab", "make build-linux"} {
		assert.Contains(t, err.Error(), want)
	}
}

func TestCheckBinaryTrustRefusesShippedRootsForATestBloc(t *testing.T) {
	t.Parallel()

	shipped := buildProbeBinary(t, false, "")

	_, err := checkBinaryTrust(shipped, ocfpCLITrustTest)
	require.Error(t, err)
	assert.Equal(t, CodeOCFPCLITrustMismatch, sigchain.CodeOf(err))

	for _, want := range []string{shipped, "shipped signing roots", "make build-lab"} {
		assert.Contains(t, err.Error(), want)
	}
}

// TestCheckBinaryTrustFailsClosed checks that a file with no Go build
// information is refused for either trust, since nothing shows its roots.
func TestCheckBinaryTrustFailsClosed(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "ocfp-linux-amd64")
	require.NoError(t, os.WriteFile(path, []byte("not a Go binary"), 0o600))

	for _, trust := range []ocfpCLITrust{ocfpCLITrustRelease, ocfpCLITrustTest} {
		_, err := checkBinaryTrust(path, trust)
		require.Error(t, err)
		assert.Equal(t, CodeOCFPCLIBuildUnreadable, sigchain.CodeOf(err))
		assert.True(t, strings.Contains(err.Error(), path))
	}
}

// labCommit is the commit the lab tests stamp into their builds, and
// labHead is the checkout HEAD that the commit abbreviates.
const (
	labCommit = "abc1234"
	labHead   = "abc1234def5678abc1234def5678abc1234def56"
)

// stampedLabBinary builds a test-root probe binary that stamps commit the
// way make build-lab does.
func stampedLabBinary(t *testing.T, commit string) string {
	t.Helper()

	return buildProbeBinary(t, true, "-s -w -X "+gitCommitStamp+commit)
}

// labCheckout makes the working directory an ocfp checkout, with a home
// that holds no other checkout, and returns the lab binary's path in it.
func labCheckout(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+ocfpModulePath+"\n\ngo 1.21\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Makefile"), []byte("build-lab:\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "build"), 0o750))

	t.Chdir(dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv(envOCFPBinaryPath, "")

	return filepath.Join(dir, "build", labBinaryName)
}

// copyFile copies the binary at from to to.
func copyFile(t *testing.T, from, to string) {
	t.Helper()

	data, err := os.ReadFile(from) // #nosec G304 -- test fixture path
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(to, data, 0o700)) // #nosec G306 -- an executable test fixture
}

// useLabTools replaces the git and make commands for one test. The checkout
// reports head, or headErr, and a build runs build. It returns the count of
// builds.
func useLabTools(t *testing.T, head string, headErr error, build func(dir string) error) *int {
	t.Helper()

	saved := labTools
	t.Cleanup(func() { labTools = saved })

	builds := 0
	labTools = labBuildTools{
		HeadCommit: func(context.Context, string) (string, error) { return head, headErr },
		Build: func(_ context.Context, dir string) error {
			builds++

			return build(dir)
		},
	}

	return &builds
}

// labManager returns a phase manager whose bloc's trust is test.
func labManager(t *testing.T, dryRun bool) *Manager {
	t.Helper()

	m, _ := trustManager(t, "test")
	m.options.DryRun = dryRun

	return m
}

func TestStampedCommitReadsTheLinkerFlag(t *testing.T) {
	t.Parallel()

	makefile := " -s -w -X " + ocfpModulePath + "/internal/version.Version=v0.6.0+testroots -X " +
		gitCommitStamp + "8810a8d -X " + ocfpModulePath + "/internal/version.GoVersion=go1.27.4"
	assert.Equal(t, "8810a8d", stampedCommit(makefile))
	assert.Equal(t, "8810a8d", stampedCommit("-X '"+gitCommitStamp+"8810a8d'"))
	assert.Equal(t, "8810a8d", stampedCommit("-X "+gitCommitStamp+"8810a8d"))
	assert.Empty(t, stampedCommit("-s -w"))
	assert.Empty(t, stampedCommit(""))
}

func TestBuildFromInfoReadsTheStampedCommit(t *testing.T) {
	t.Parallel()

	info := &debug.BuildInfo{Settings: []debug.BuildSetting{
		{Key: "-ldflags", Value: "-s -w -X " + gitCommitStamp + labCommit},
		{Key: "-tags", Value: testRootsTag},
	}}

	b := buildFromInfo(info)
	assert.True(t, b.TestRoots)
	assert.Equal(t, labCommit, b.Commit)
}

func TestIsOCFPCheckoutNeedsTheModuleAndAMakefile(t *testing.T) {
	t.Parallel()

	write := func(dir, name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}

	checkout := t.TempDir()
	write(checkout, "go.mod", "// the ocfp module\nmodule "+ocfpModulePath+"\n\ngo 1.21\n")
	write(checkout, "Makefile", "build-lab:\n")
	assert.True(t, isOCFPCheckout(checkout))

	noMakefile := t.TempDir()
	write(noMakefile, "go.mod", "module "+ocfpModulePath+"\n")
	assert.False(t, isOCFPCheckout(noMakefile))

	otherModule := t.TempDir()
	write(otherModule, "go.mod", "module "+ocfpModulePath+"/other\n")
	write(otherModule, "Makefile", "build-lab:\n")
	assert.False(t, isOCFPCheckout(otherModule))

	noModule := t.TempDir()
	write(noModule, "Makefile", "build-lab:\n")
	assert.False(t, isOCFPCheckout(noModule))
}

func TestLabBinaryStaleComparesTheStampWithHEAD(t *testing.T) {
	t.Parallel()

	current := stampedLabBinary(t, labCommit)
	unstamped := buildProbeBinary(t, true, "")

	stale, why := labBinaryStale(filepath.Join(t.TempDir(), labBinaryName), labHead, nil)
	assert.True(t, stale)
	assert.Contains(t, why, "missing")

	stale, _ = labBinaryStale(current, "", errors.New("not a git repository"))
	assert.True(t, stale, "a HEAD that can't be read rebuilds")

	stale, why = labBinaryStale(current, "fedcba9876543210", nil)
	assert.True(t, stale)
	assert.Contains(t, why, labCommit)

	stale, _ = labBinaryStale(unstamped, labHead, nil)
	assert.True(t, stale, "a build that stamped no commit rebuilds")

	stale, why = labBinaryStale(current, labHead, nil)
	assert.False(t, stale, why)
}

func TestResolveLabOCFPBinaryKeepsACurrentBuild(t *testing.T) {
	lab := labCheckout(t)
	copyFile(t, stampedLabBinary(t, labCommit), lab)

	builds := useLabTools(t, labHead, nil, func(string) error { return errors.New("must not build") })

	got, err := labManager(t, false).resolveLabOCFPBinary(context.Background())
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("build", labBinaryName), got)
	assert.Zero(t, *builds)
}

func TestResolveLabOCFPBinaryBuildsAMissingOrStaleBinary(t *testing.T) {
	cases := []struct {
		name     string
		existing string
	}{
		{"missing", ""},
		{"built from another commit", "fedcba9"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lab := labCheckout(t)
			if tc.existing != "" {
				copyFile(t, stampedLabBinary(t, tc.existing), lab)
			}

			fresh := stampedLabBinary(t, labCommit)

			var builtIn string

			builds := useLabTools(t, labHead, nil, func(dir string) error {
				builtIn = dir
				copyFile(t, fresh, filepath.Join(dir, "build", labBinaryName))

				return nil
			})

			got, err := labManager(t, false).resolveLabOCFPBinary(context.Background())
			require.NoError(t, err)
			assert.Equal(t, filepath.Join("build", labBinaryName), got)
			assert.Equal(t, 1, *builds)
			assert.Equal(t, ".", builtIn, "the build runs in the checkout that was found")

			b, err := checkBinaryTrust(got, ocfpCLITrustTest)
			require.NoError(t, err)
			assert.Equal(t, labCommit, b.Commit)
		})
	}
}

func TestResolveLabOCFPBinaryRefusesAFailedBuild(t *testing.T) {
	cases := []struct {
		name  string
		build func(string) error
		want  string
	}{
		{"make fails", func(string) error { return errors.New("exit status 2: no Go toolchain") }, "no Go toolchain"},
		{"make writes nothing", func(string) error { return nil }, "without writing"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			labCheckout(t)
			useLabTools(t, labHead, nil, tc.build)

			_, err := labManager(t, false).resolveLabOCFPBinary(context.Background())
			require.Error(t, err)
			assert.Equal(t, CodeOCFPCLILabBuildFailed, sigchain.CodeOf(err))
			assert.True(t, isTrustRefusal(err), "a failed lab build is never passed over")
			assert.Contains(t, err.Error(), "make build-lab")
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestResolveLabOCFPBinaryRefusesWithNoCheckout(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv(envOCFPBinaryPath, "")

	builds := useLabTools(t, labHead, nil, func(string) error { return nil })

	_, err := labManager(t, false).resolveLabOCFPBinary(context.Background())
	require.Error(t, err)
	assert.Equal(t, CodeOCFPCLILabCheckoutMissing, sigchain.CodeOf(err))
	assert.True(t, isTrustRefusal(err))
	assert.Contains(t, err.Error(), "make build-lab")
	assert.Contains(t, err.Error(), envOCFPBinaryPath)
	assert.Zero(t, *builds)
}

func TestResolveLabOCFPBinaryTakesAnExistingBinaryPath(t *testing.T) {
	labCheckout(t)

	bin := stampedLabBinary(t, "fedcba9")
	t.Setenv(envOCFPBinaryPath, bin)

	builds := useLabTools(t, labHead, nil, func(string) error { return errors.New("must not build") })

	got, err := labManager(t, false).resolveLabOCFPBinary(context.Background())
	require.NoError(t, err)
	assert.Equal(t, bin, got)
	assert.Zero(t, *builds)
}

func TestResolveLabOCFPBinaryDryRunBuildsNothing(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		labCheckout(t)
		builds := useLabTools(t, labHead, nil, func(string) error { return errors.New("must not build") })

		_, err := labManager(t, true).resolveLabOCFPBinary(context.Background())
		require.ErrorIs(t, err, errLabBinaryNotBuilt)
		assert.False(t, isTrustRefusal(err), "a dry run reports the missing build without refusing")
		assert.Zero(t, *builds)
	})

	t.Run("stale", func(t *testing.T) {
		lab := labCheckout(t)
		copyFile(t, stampedLabBinary(t, "fedcba9"), lab)
		builds := useLabTools(t, labHead, nil, func(string) error { return errors.New("must not build") })

		got, err := labManager(t, true).resolveLabOCFPBinary(context.Background())
		require.NoError(t, err)
		assert.Equal(t, filepath.Join("build", labBinaryName), got)
		assert.Zero(t, *builds)
	})
}
