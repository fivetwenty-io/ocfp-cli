package provision

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func noticesOf(out string) []string {
	notices, _ := OperatorNotices(out)

	return notices
}

func TestOperatorNotices_SplitsTheOutput(t *testing.T) {
	t.Parallel()

	notices, rest := OperatorNotices("[INFO] a\nocfp-operator: One \x1b[31mred\x07 thing.\r\n  ocfp-operator: indented\nocfp-operator: \nb\n")
	assert.Equal(t, []string{"One [31mred thing."}, notices)
	assert.Equal(t, "[INFO] a\n  ocfp-operator: indented\nb\n", rest)

	long := noticesOf("ocfp-operator: " + strings.Repeat("x", 2*operatorNoticeLimit))
	assert.Equal(t, []string{strings.Repeat("x", operatorNoticeLimit) + "..."}, long)
}

const (
	notCleared = "Init couldn't take the inception vault out of the bosh deployment's settings, so Genesis still looks for its secrets there. " +
		"Run 'genesis secrets-provider -c' in that deployment's directory on the bastion."
	notConfigured = "Init couldn't point the bosh deployment at the bloc's inception vault, so Genesis may not find its secrets. " +
		"Run 'genesis secrets-provider lab-inception' in that deployment's directory on the bastion."
	noGenesisConfig = "The bosh deployment has no Genesis config file, so init left it out when it set the secrets providers. " +
		"If the bloc uses that deployment, set it up again with 'genesis repo-init' on the bastion."
)

// refusingProvider makes genesis refuse the repository, and leaves graft no
// room to write its own result.
func refusingProvider(t *testing.T, repo string) func(string) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root writes to every directory")
	}

	return func(deployments string) {
		dir := filepath.Join(deployments, repo, ".genesis")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "refuse"), nil, 0o600))
		require.NoError(t, os.Chmod(dir, 0o500))       //nolint:gosec // the test's own directory
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // opened again for its removal
	}
}

// One deployment that fails is named, and the script no longer claims that
// all of them were configured because another one was.
func TestSecretsProvidersNotice_NamesTheDeploymentThatFailed(t *testing.T) {
	for name, tc := range map[string]struct {
		migrated bool
		want     string
	}{
		"not configured": {false, notConfigured},
		"not cleared":    {true, notCleared},
	} {
		t.Run(name, func(t *testing.T) {
			run := runSecretsProviders(t,
				map[string]string{"bosh": providerConfig("lab-inception"), "cf": providerConfig("lab-inception")},
				[]string{"lab-inception", "lab-mgmt"}, tc.migrated, refusingProvider(t, "bosh"))
			require.NoError(t, run.err, run.out)

			assert.Equal(t, []string{tc.want}, noticesOf(run.out), run.out)
			assert.Contains(t, run.out, "Some deployments failed to configure")
			assert.NotContains(t, run.out, "configured successfully")
			assert.NotContains(t, run.out, "left on the bloc vault")
		})
	}
}

func TestSecretsProvidersNotice_NamesADeploymentWithoutAConfig(t *testing.T) {
	run := runSecretsProviders(t,
		map[string]string{"bosh": "", "cf": "deployment_type: test\n"}, []string{"lab-inception"}, false,
		func(deployments string) {
			require.NoError(t, os.Remove(filepath.Join(deployments, "bosh", ".genesis", "config")))
		})
	require.NoError(t, run.err, run.out)

	assert.Equal(t, []string{noGenesisConfig}, noticesOf(run.out), run.out)
	assert.Contains(t, run.out, "configured successfully")
}

func TestDeploymentsRepoNotice(t *testing.T) {
	t.Parallel()

	const (
		notUpdated = "Init couldn't update the deployments repository on the bastion, so its checkout stays as it was. " +
			"Check that the bastion can reach the repository and that no commit or change in the checkout is in the way, and then run 'git pull --ff-only' in it."
		notACheckout = "The deployments directory on the bastion holds files but isn't a git checkout, so init didn't clone the deployments repository into it. " +
			"To use that repository, move the files aside, clone it there, and put back what you want to keep."
		notCloned = "Init couldn't clone the deployments repository to the bastion. " +
			"Check that the bastion can reach the repository and is allowed to read it, and then clone it there."
	)

	for name, tc := range map[string]struct {
		setup func(h *configureHarness, upstream string)
		want  string
	}{
		"not updated": {func(h *configureHarness, upstream string) {
			h.clone(upstream, h.deploys, "main")
			h.commit(upstream, "NEW", "theirs\n")
			h.commit(h.deploys, "OURS", "ours\n")
		}, notUpdated},
		"not a checkout": {func(h *configureHarness, _ string) {
			require.NoError(h.t, os.MkdirAll(h.deploys, 0o750))
			require.NoError(h.t, os.WriteFile(filepath.Join(h.deploys, "note"), []byte("mine\n"), 0o600))
		}, notACheckout},
		"not cloned": {func(h *configureHarness, upstream string) {
			require.NoError(h.t, os.RemoveAll(upstream))
		}, notCloned},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newConfigureHarness(t)
			upstream := h.newUpstream("deployments")
			tc.setup(h, upstream)

			out, err := h.run(upstream, nil, nil, nil)
			require.NoError(t, err, out)
			assert.Equal(t, []string{tc.want}, noticesOf(out), out)
		})
	}
}

func TestReleaseDeploymentNotice_NamesTheMissingDirectory(t *testing.T) {
	t.Parallel()

	h := newConfigureHarness(t)
	require.NoError(t, os.MkdirAll(filepath.Join(h.deploys, "cf"), 0o750))

	out := runNoticeScript(t, h.env, strings.Join(append([]string{
		"DEPLOYMENTS_ROOT=" + shellSingleQuote(h.deploys), "RELEASE_DEPLOYMENTS=(bosh cf)",
	}, generateReleaseDeploymentsCheck()...), "\n"))

	assert.Equal(t, []string{"The bosh deployment is in release mode, but it has no directory on the bastion. " +
		"Make sure that the deployments repository has one, and then update that repository's checkout on the bastion."}, noticesOf(out), out)
}

// runNoticeScript runs script as a phase does, and wants it to succeed.
func runNoticeScript(t *testing.T, env []string, script string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "bash", "-c", strings.Join([]string{ //nolint:gosec // the script under test
		"set -euo pipefail",
		`log_info() { echo "INFO: $1"; }`,
		`log_success() { echo "OK: $1"; }`,
		`log_warning() { echo "WARN: $1"; }`,
		`log_error() { echo "ERROR: $1"; }`,
		script,
	}, "\n"))
	cmd.Env = env

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	return string(out)
}

func TestKitNotice_SaysWhyAKitStaysAsItIs(t *testing.T) {
	t.Parallel()

	const first = "Init didn't update the bosh kit on the bastion, because "

	for name, tc := range map[string]struct {
		branch string
		setup  func(h *configureHarness, upstream, kit string)
		want   string
	}{
		"no branch to follow": {"", func(h *configureHarness, _, kit string) {
			h.git(kit, "remote", "set-head", "origin", "-d")
		}, first + "the bloc sets no branch for it and its checkout names no default one. Set the kit's kit_branch in the bloc's config, and update the checkout yourself."},
		"another branch": {"main", func(h *configureHarness, _, kit string) {
			h.git(kit, "checkout", "--quiet", "-b", "mine")
		}, first + "its checkout is on another branch than the one the bloc asks for. If that isn't on purpose, switch the checkout to that branch and run 'git pull --ff-only' in it."},
		"local changes": {"main", func(h *configureHarness, _, kit string) {
			require.NoError(h.t, os.WriteFile(filepath.Join(kit, "README"), []byte("mine\n"), 0o600))
		}, first + "its checkout has local changes. If you don't need them, remove them and run 'git pull --ff-only' in it."},
		"no fast-forward": {"main", func(h *configureHarness, upstream, kit string) {
			h.commit(upstream, "NEW", "theirs\n")
			h.commit(kit, "OURS", "ours\n")
		}, first + "the pull failed. Check that the bastion can reach the kit's repository and that the checkout has no commits of its own, and then run 'git pull --ff-only' in it."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newConfigureHarness(t)
			upstream := h.newUpstream("bosh-genesis-kit")
			kit := filepath.Join(h.kits, "bosh")
			h.clone(upstream, kit, "main")
			tc.setup(h, upstream, kit)

			out := h.runKit(upstream, tc.branch)
			assert.Equal(t, []string{tc.want}, noticesOf(out), out)
		})
	}
}

func TestDevLinkNotice(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		setup func(h *configureHarness, dev string) error
		want  string
	}{
		"a link elsewhere": {func(h *configureHarness, dev string) error { return os.Symlink(h.root, dev) },
			"The dev link of the bosh deployment points to another place than the kit that init keeps, so the deployment doesn't use that kit. " +
				"If that isn't on purpose, remove the link, and link dev to that kit's checkout."},
		"a directory": {func(_ *configureHarness, dev string) error { return os.Mkdir(dev, 0o750) },
			"The bosh deployment has its own dev file or directory in place of a link to the kit that init keeps, so the deployment doesn't use that kit. " +
				"If that isn't on purpose, move it away, and link dev to that kit's checkout."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newConfigureHarness(t)
			upstream := h.newUpstream("bosh-genesis-kit")
			dev := filepath.Join(h.deploys, "bosh", "dev")
			require.NoError(t, os.MkdirAll(filepath.Dir(dev), 0o750))
			require.NoError(t, tc.setup(h, dev))

			out := h.runKit(upstream, "main")
			assert.Equal(t, []string{tc.want}, noticesOf(out), out)
		})
	}
}

func TestRepoInitNotice_SaysThatTheGitIdentityIsAPlaceholder(t *testing.T) {
	t.Parallel()

	const want = "The bloc's config has no bastion.git.user, so new deployment repositories on the bastion get a placeholder git identity. " +
		"Set your own with 'git config --global user.name' and 'git config --global user.email' there before you commit, and set bastion.git.user in the bloc's config."

	cfg := &config.Config{Name: "lab", Provider: "pve"}
	h := newConfigureHarness(t)
	run := func() []string {
		return noticesOf(runNoticeScript(t, h.env, strings.Join(append([]string{
			"DEPLOYMENTS_ROOT=" + shellSingleQuote(h.deploys), "KITS_ROOT=" + shellSingleQuote(h.kits),
			"DEV_DEPLOYMENTS=()", "RELEASE_DEPLOYMENTS=()",
		}, NewOCFPManager("pve", cfg, nil).generateGenesisRepoInitScript()...), "\n")))
	}

	assert.Equal(t, []string{want}, run())

	cfg.Bastion.Git.User.Name, cfg.Bastion.Git.User.Email = "someone", "someone@example.com"

	assert.Empty(t, run())
}

func TestVaultPopulateNotice(t *testing.T) {
	t.Parallel()

	const (
		noTarget = "safe on the bastion has no target for bloc lab's vault, so init can't check what vault populate wrote. " +
			"If the bloc still uses its inception vault, run 'ocfp vault inception --bloc lab' on the bastion, which registers the target."
		noRecord = "Init can't tell which vault holds bloc lab's secrets, because it can't read ocfp's record of their move to the bloc's own vault. " +
			"Check ocfp's state directory on the bastion, which the login must be able to read."
		notVerified = "Init couldn't find bloc lab's settings in vault after vault populate. " +
			"Run 'ocfp vault populate --bloc lab' on the bastion, and read what it prints."
		noProvider = "Init skipped vault populate, because the bloc's name or provider isn't set, so vault may lack what it writes. " +
			"Set both in the bloc's config, and then run 'ocfp vault populate' for the bloc on the bastion."
		target = `[ "$1" != targets ] || echo '{"name": "lab-inception"}'`
	)

	for name, tc := range map[string]struct {
		safe  string
		env   string
		setup func(b populateBastion)
		want  []string
	}{
		"no target":     {"exit 0", "OCFP_PROVIDER=pve", nil, []string{noTarget}},
		"nothing found": {target, "OCFP_PROVIDER=pve", nil, []string{notVerified}},
		"all is well":   {target + "\n" + `[ "$3" != tree ] || echo secret/config/lab`, "OCFP_PROVIDER=pve", nil, nil},
		"no provider":   {target, "OCFP_PROVIDER=", nil, []string{noProvider}},
		"no record": {target, "OCFP_PROVIDER=pve", func(b populateBastion) {
			require.NoError(b.t, os.MkdirAll(filepath.Join(b.home, ".local", "state", "ocfp", "lab", vault.MigratedMarkerName), 0o750))
		}, []string{noRecord}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newPopulateBastion(t)
			b.put(b.installed, answering("0.9.9"))
			b.put(filepath.Join(filepath.Dir(b.home), "bin", "safe"), tc.safe)

			if tc.setup != nil {
				tc.setup(b)
			}

			out, err := b.populate(tc.env)
			require.NoError(t, err, out)
			assert.Equal(t, tc.want, noticesOf(out), out)
		})
	}
}

func TestSafeInstallNotice(t *testing.T) {
	const (
		unread = "Init couldn't read the version of safe on the bastion, so it kept that copy. ocfp needs safe " + safeMinVersion + " or later, so check it with 'safe --version' there."
		old    = "safe on the bastion is 1.26.2, and ocfp needs " + safeMinVersion + " or later. Init couldn't install a newer one, so install it on the bastion yourself."
	)

	for name, tc := range map[string]struct {
		installed, latest string
		want              []string
	}{
		"a development build":   {"safe (development build)", "1.27.0", []string{unread}},
		"no release new enough": {"safe v1.26.2", "1.26.2", []string{old}},
		"a failed download":     {"safe v1.26.2", "gone", []string{old}},
		"a new enough one":      {"safe v1.27.0", "1.27.0", nil},
	} {
		t.Run(name, func(t *testing.T) {
			run := runSafeInstall(t, tc.installed, tc.latest)
			assert.Equal(t, tc.want, noticesOf(run.out), run.out)
		})
	}
}

// fakeTools puts executable scripts in a directory that comes first on PATH.
func fakeTools(t *testing.T, scripts map[string]string) []string {
	t.Helper()

	bin := t.TempDir()
	for name, body := range scripts {
		writeFakeExecutableFile(t, filepath.Join(bin, name), "#!/bin/sh\n"+body+"\n")
	}

	return []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + t.TempDir()}
}

func TestDiskSpaceNotice(t *testing.T) {
	t.Parallel()

	for free, want := range map[string][]string{
		"2097153": nil,
		"2097152": {"The bastion has 2 GB of free disk space or less, so init can run out of room. If a step fails, free some space there, and then run init again."},
	} {
		env := fakeTools(t, map[string]string{
			"id": "echo 1000", "sudo": "exit 0", "ping": "exit 0", "df": "echo '/dev/sda1 1 1 " + free + " 1% /'",
		})
		out := runNoticeScript(t, env, NewVerificationManager("pve", &config.Config{Name: "lab"}).GeneratePreRequisiteCheckScript(t.Context()))
		assert.Equal(t, want, noticesOf(out), out)
	}
}

func TestCFPluginNotice_NamesThePluginThatFailed(t *testing.T) {
	t.Parallel()

	plugin := CFPlugin{Name: "top", InstallFromGitHub: true, GitHubRepo: "example/cf-top-plugin", Version: "v1", Enabled: true}
	curl := `out=''
while [ $# -gt 0 ]; do [ "$1" != -o ] || out="$2"; shift; done
if [ -n "$out" ]; then echo plugin > "$out"; else echo '"browser_download_url": "https://example.com/top.linux.amd64"'; fi`

	for install, want := range map[string][]string{
		"exit 0": nil,
		"exit 1": {"Init couldn't install the top plugin of the cf CLI on the bastion. If you need it, install it there with 'cf install-plugin'."},
	} {
		env := fakeTools(t, map[string]string{"curl": curl, "cf": `[ "$1" = install-plugin ] || exit 0` + "\n" + install})

		var lines []string

		NewCFPluginManager("pve", nil).addPluginInstallSection(&lines, plugin)
		out := runNoticeScript(t, env, strings.Join(lines, "\n"))
		assert.Equal(t, want, noticesOf(out), out)
	}
}

// An advanced tool is installed again when its copy no longer runs. When
// the new one can't be had, the old one stays, and the check for missing
// tools finds it.
func TestAdvancedToolNotice_SaysThatTheOldOneStays(t *testing.T) {
	t.Parallel()

	const want = "The yq on the bastion doesn't run, and init couldn't download a new one, so the old one is still there. Install yq on the bastion yourself."

	latest := AdvancedBinaryTool{
		Name: "yq", Enabled: true, CheckCommand: "yq", VerifyCommand: "yq --version", Dest: "/nonexistent/yq",
		VersionURL: "https://example.com/latest", URLTemplate: "https://example.com/yq-${VERSION}",
	}
	pinned := latest
	pinned.VersionURL, pinned.FixedVersion = "", "1.0.0"
	direct := latest
	direct.VersionURL, direct.URLTemplate, direct.URL = "", "", "https://example.com/yq"

	for name, tool := range map[string]AdvancedBinaryTool{"no version found": latest, "a pinned version": pinned, "one URL": direct} {
		for _, present := range []bool{true, false} {
			fakes := map[string]string{
				"brew": "exit 0",
				"curl": `case "$*" in *latest*) echo '{}' ;; *) exit 22 ;; esac`,
				"jq":   "cat >/dev/null",
			}

			var wanted []string

			if present {
				fakes["yq"], wanted = "exit 1", []string{want}
			} else {
				tool.CheckCommand, tool.VerifyCommand = "ocfp-no-such-tool", "ocfp-no-such-tool --version"
			}

			var lines []string

			NewAdvancedToolManager("pve", &config.Config{Name: "lab"}).addSingleToolInstallation(&lines, tool)
			out := runNoticeScript(t, fakeTools(t, fakes),
				"ARCH_NORMALIZED=amd64\nGITHUB_AUTH_HEADER=''\n"+strings.Join(lines, "\n"))
			assert.Equal(t, wanted, noticesOf(out), "%s, present %v\n%s", name, present, out)
		}
	}
}
