package bastion

import (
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

func TestHasTagReadsTheTagList(t *testing.T) {
	t.Parallel()

	assert.True(t, hasTag("ocfp_testroots", testRootsTag))
	assert.True(t, hasTag("netgo,ocfp_testroots", testRootsTag))
	assert.True(t, hasTag("netgo ocfp_testroots", testRootsTag))
	assert.False(t, hasTag("netgo", testRootsTag))
	assert.False(t, hasTag("ocfp_testroots_off,not_ocfp_testroots", testRootsTag))
	assert.False(t, hasTag("", testRootsTag))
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
