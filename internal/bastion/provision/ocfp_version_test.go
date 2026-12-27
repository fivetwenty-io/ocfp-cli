package provision

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// populateBastion is a home and an install path of a test's own, for the
// populate script to look for an ocfp in.
type populateBastion struct {
	t         *testing.T
	home      string
	installed string
}

func newPopulateBastion(t *testing.T) populateBastion {
	t.Helper()

	dir := t.TempDir()
	b := populateBastion{t: t, home: filepath.Join(dir, "home"), installed: filepath.Join(dir, "installed", "ocfp")}

	for _, name := range []string{"sleep", "safe"} {
		b.put(filepath.Join(dir, "bin", name), "exit 0")
	}

	return b
}

func (b populateBastion) put(path, body string) {
	b.t.Helper()
	require.NoError(b.t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(b.t, os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700)) //nolint:gosec // a stand-in command
}

// populate runs the populate script the way the bastion does. extraEnv
// comes last, so it wins.
func (b populateBastion) populate(extraEnv ...string) (string, error) {
	b.t.Helper()

	om := NewOCFPManager("pve", &config.Config{Name: "lab", Provider: "pve"}, nil)
	script := strings.ReplaceAll(om.GenerateVaultPopulateScript(context.Background()), OCFPInstallPath, b.installed)

	stubs := "set -euo pipefail\nlog_info() { echo \"$1\"; }\nlog_success() { echo \"$1\"; }\n" +
		"log_warning() { echo \"$1\"; }\nlog_error() { echo \"$1\"; }\n"

	cmd := exec.CommandContext(b.t.Context(), "bash", "-c", stubs+script) //nolint:gosec // the script under test
	cmd.Env = []string{
		"PATH=" + filepath.Join(filepath.Dir(b.home), "bin") + ":" + os.Getenv("PATH"),
		"HOME=" + b.home, "OCFP_BLOC=lab", "OCFP_PROVIDER=pve",
	}
	cmd.Env = append(cmd.Env, extraEnv...)

	out, err := cmd.CombinedOutput()

	return string(out), err //nolint:wrapcheck // the test reports it
}

const versionAnswer = `if [ "$1" = --version ]; then echo "OCFP CLI v%s (commit: abc, built: today, go: go1.27.5, linux/arm64)"; fi`

func answering(version string) string {
	return strings.Replace(versionAnswer, "%s", version, 1)
}

// The marker names the ocfp that ran, wherever the script found it.
func TestVaultPopulateScript_NamesTheOCFPItRuns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		installed, home string
		want            PopulateOCFP
	}{
		{"the installed one", answering("0.8.2"), "", PopulateOCFP{Version: "0.8.2"}},
		{"a build between releases", answering("0.8.2-125-gdbfb7e17"), "", PopulateOCFP{Version: "0.8.2-125-gdbfb7e17"}},
		{"a copy in the home directory comes first", answering("0.9.9"), answering("0.5.0"), PopulateOCFP{Version: "0.5.0", InHome: true}},
		{"no version to read", "exit 0", "", PopulateOCFP{}},
		{"a version flag that fails", `[ "$1" != --version ] || exit 2`, "", PopulateOCFP{}},
		{"an answer that is no version", `echo "OCFP CLI v\$(id) (x)"`, "", PopulateOCFP{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			b := newPopulateBastion(t)
			b.put(b.installed, tt.installed)

			if tt.home != "" {
				b.put(filepath.Join(b.home, "ocfp", "cli", "bin", "ocfp"), tt.home)
			}

			out, err := b.populate()
			require.NoError(t, err, out)
			assert.Equal(t, 1, strings.Count(out, populateOCFPMarker), out)

			got, ran := ParsePopulateOCFP(out)
			assert.True(t, ran)
			assert.Equal(t, tt.want, got)
		})
	}
}

// With no ocfp, populate is skipped, and the marker says so.
func TestVaultPopulateScript_SaysThatItFoundNoOCFP(t *testing.T) {
	t.Parallel()

	out, err := newPopulateBastion(t).populate()
	require.NoError(t, err, out)

	assert.Contains(t, out, "skipping vault populate")

	got, ok := ParsePopulateOCFP(out)
	assert.True(t, ok, out)
	assert.Equal(t, PopulateOCFP{Missing: true}, got)
}

// What populate prints comes after the marker and can't replace it.
func TestParsePopulateOCFP_TheFirstMarkerWins(t *testing.T) {
	t.Parallel()

	got, ran := ParsePopulateOCFP("a banner\nocfp-version: 0.8.2 installed\r\nocfp-version: 9.9.9 home\n")
	assert.True(t, ran)
	assert.Equal(t, PopulateOCFP{Version: "0.8.2"}, got)

	for _, out := range []string{"", "ocfp-version", "see ocfp-version: 0.8.2 installed"} {
		_, ran = ParsePopulateOCFP(out)
		assert.False(t, ran, out)
	}
}
