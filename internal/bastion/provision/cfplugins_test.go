package provision

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// script renders the CF plugin install script for the default plugin set.
func cfPluginScript(t *testing.T) string {
	t.Helper()

	mgr := NewCFPluginManager("pve", nil)

	return mgr.GenerateCFPluginInstallScript(context.Background())
}

// The `cf plugins` table lists a plugin under its own advertised name, which
// is not the key we track it by: the `targets` plugin reports itself as
// `cf-targets`. Anchoring the existence check on the bare key means the check
// never matches an installed plugin, so every run reinstalls and any manual
// remediation is unreachable.
func TestExistenceCheckMatchesAdvertisedPluginName(t *testing.T) {
	script := cfPluginScript(t)

	if strings.Contains(script, "grep -q '^targets '") {
		t.Errorf("existence check anchors on the bare plugin key; `cf plugins` lists it as cf-targets so this never matches\nscript:\n%s", script)
	}

	if !strings.Contains(script, "cf-targets") {
		t.Errorf("existence check should tolerate the cf- prefixed advertised name\nscript:\n%s", script)
	}
}

// Upstream release assets embed the version and use a `+` separator, e.g.
// cf-targets-plugin-2.3.0+linux.amd64. Constructing an unversioned name
// (cf-targets-plugin-linux.amd64) 404s, which fails the whole phase.
func TestGitHubAssetURLIsNotHardcodedUnversioned(t *testing.T) {
	script := cfPluginScript(t)

	if strings.Contains(script, "cf-targets-plugin-linux.amd64") {
		t.Errorf("script builds an unversioned asset name that 404s against current releases\nscript:\n%s", script)
	}
}

// Rather than guessing the asset filename, the script should resolve the
// download URL from the release metadata so it survives upstream renames.
func TestGitHubAssetURLResolvedFromReleaseMetadata(t *testing.T) {
	script := cfPluginScript(t)

	if !strings.Contains(script, "browser_download_url") {
		t.Errorf("script should select the linux.amd64 asset from release metadata\nscript:\n%s", script)
	}

	if !strings.Contains(script, "linux.amd64") {
		t.Errorf("script should filter release assets to linux.amd64\nscript:\n%s", script)
	}
}

// A plugin that cannot be resolved or downloaded must not abort the phase:
// CF plugins are auxiliary tooling, and the bastion init phases that follow
// (binary_tools, vault_populate, ...) are unrelated to them.
func TestPluginDownloadFailureDoesNotAbortPhase(t *testing.T) {
	script := cfPluginScript(t)

	if !strings.Contains(script, `if PLUGIN_FILE=$(mktemp) && curl -fsSL "$PLUGIN_URL" -o "$PLUGIN_FILE"; then`) {
		t.Errorf("plugin download should tolerate failure so the phase continues\nscript:\n%s", script)
	}
}

// Nothing that goes wrong with a plugin ends the script, because the steps
// after it don't need one. The operator hears which plugin is missing.
func TestCFPluginFailure_LeavesTheRestOfInitAlone(t *testing.T) {
	t.Parallel()

	const (
		release = `{"tag_name": "v1"}`
		asset   = `{"browser_download_url": "https://example.com/top.linux.amd64"}`
	)

	fromGitHub := CFPlugin{Name: "top", InstallFromGitHub: true, GitHubRepo: "example/cf-top-plugin", Enabled: true}
	fromRepo := CFPlugin{Name: "top", Repo: "CF-Community", Enabled: true}

	for name, tc := range map[string]struct {
		plugin                CFPlugin
		latest, tag, file, cf string
		fails                 bool
	}{
		"all is well":             {fromGitHub, "echo '" + release + "'", "echo '" + asset + "'", "echo plugin", "exit 0", false},
		"no answer on the latest": {fromGitHub, "exit 6", "exit 6", "exit 6", "exit 0", true},
		"no latest release":       {fromGitHub, "echo '{}'", "echo '{}'", "exit 22", "exit 0", true},
		"no asset":                {fromGitHub, "echo '" + release + "'", "echo '{}'", "exit 22", "exit 0", true},
		"no download":             {fromGitHub, "echo '" + release + "'", "echo '" + asset + "'", "exit 22", "exit 0", true},
		"half a download":         {fromGitHub, "echo '" + release + "'", "echo '" + asset + "'", "echo plug; exit 18", "exit 0", true},
		"no install":              {fromGitHub, "echo '" + release + "'", "echo '" + asset + "'", "echo plugin", "exit 1", true},
		"from a repository":       {fromRepo, "exit 6", "exit 6", "exit 6", "exit 0", false},
		"not from a repository":   {fromRepo, "exit 6", "exit 6", "exit 6", "exit 1", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := fakeTools(t, map[string]string{
				"cf": "[ \"$1\" != plugins ] || echo 'Listing installed plugins...'\n" +
					`case "$1" in install-plugin|add-plugin-repo|plugins) ;; *) exit 0 ;; esac` + "\n" + tc.cf,
				"curl": `out=/dev/stdout url=''
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift ;; https:*) url="$1" ;; esac; shift; done
answer() { case "$url" in
*/latest) ` + tc.latest + ` ;;
*/tags/*) ` + tc.tag + ` ;;
*) ` + tc.file + ` ;;
esac; }
if [ "$out" = /dev/stdout ]; then answer; else rm -f "$out"; answer > "$out"; fi`,
			})

			cfm := NewCFPluginManager("pve", nil)

			var lines []string

			cfm.addCLICheck(&lines)
			cfm.addPluginInstallSection(&lines, tc.plugin)
			cfm.addVerificationSection(&lines)
			out := runNoticeScript(t, env, strings.Join(append(lines, "fi", "echo the end"), "\n"))

			assert.Contains(t, out, "the end")

			var want []string
			if tc.fails {
				want = []string{"Init couldn't install the top plugin of the cf CLI on the bastion. If you need it, install it there with 'cf install-plugin'."}
			}

			assert.Equal(t, want, noticesOf(out), out)
		})
	}
}
