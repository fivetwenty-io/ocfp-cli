package provision_test

import (
	"context"
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/provision"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// envFilesHelper names the test that stands in for the bastion's ocfp, and
// the variable that turns it on. It ends with envFilesHelperDone, because a
// test may not exit with 0 of its own accord.
const (
	envFilesHelper     = "TestEnvFilesHelper"
	envFilesHelperVar  = "OCFP_TEST_ENVFILES_HELPER"
	envFilesHelperDone = 3
)

// TestEnvFilesHelper answers `ocfp envfiles read` and `ocfp envfiles list`
// with the real reader, so the script is tested against the masking that a
// bastion runs. It is no test unless a repoHarness starts it.
func TestEnvFilesHelper(t *testing.T) {
	if os.Getenv(envFilesHelperVar) == "" {
		t.Skip("only a deployment repository test starts this")
	}

	args := flag.Args()
	require.Len(t, args, 3, "want the deployments directory, envfiles, and a verb")
	require.Equal(t, "envfiles", args[1])

	files := jobexec.EnvFiles{Root: args[0]}

	var (
		got any
		err error
	)

	switch args[2] {
	case "list":
		got, err = files.List(t.Context())
	case "read":
		var req jobexec.EnvFileRequest

		require.NoError(t, json.NewDecoder(os.Stdin).Decode(&req))

		got, err = files.Read(t.Context(), req)
	default:
		t.Fatalf("no such verb: %s", args[2])
	}

	answer := map[string]any{"ok": got}
	if code := jobexec.EnvFileCode(err); code != "" {
		answer = map[string]any{"code": code}
	}

	require.NoError(t, json.NewEncoder(os.Stdout).Encode(answer))
	os.Exit(envFilesHelperDone)
}

// repoHarness runs the deployment repositories script in bash against a
// home of its own, with real git and the real env file reader.
type repoHarness struct {
	t    *testing.T
	home string
	cfg  *config.Config
	env  []string
}

func newRepoHarness(t *testing.T) *repoHarness {
	t.Helper()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	h := &repoHarness{t: t, home: home, cfg: &config.Config{Name: "ocfp-test"}}

	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "XDG_") && !strings.HasPrefix(kv, "HOME=") {
			h.env = append(h.env, kv)
		}
	}

	h.env = append(h.env, "HOME="+home)

	self, err := os.Executable()
	require.NoError(t, err)

	h.ocfp("#!/usr/bin/env bash\n" + envFilesHelperVar + "=1 '" + self + "' -test.run='^" + envFilesHelper +
		"$' -- \"${DEPLOYMENTS_DIR}\" \"$@\"\n[ $? -eq 3 ]\n")

	return h
}

// ocfp puts content where the script looks for the bastion's ocfp.
func (h *repoHarness) ocfp(content string) {
	h.t.Helper()
	h.write("ocfp/cli/bin/ocfp", content)
	require.NoError(h.t, os.Chmod(h.path("ocfp/cli/bin/ocfp"), 0o700)) //nolint:gosec // a fixture that bash runs
}

func (h *repoHarness) path(rel string) string { return filepath.Join(h.home, rel) }

func (h *repoHarness) deployments() string { return h.path("ocfp/deployments") }

func (h *repoHarness) write(rel, content string) {
	h.t.Helper()
	require.NoError(h.t, os.MkdirAll(filepath.Dir(h.path(rel)), 0o750))
	require.NoError(h.t, os.WriteFile(h.path(rel), []byte(content), 0o600))
}

// deployment lays out a deployment directory as init leaves it, with files
// named relative to it.
func (h *repoHarness) deployment(name string, files map[string]string) string {
	h.t.Helper()
	h.write("ocfp/deployments/"+name+"/.genesis/config", "deployment_type: "+name+"\n")

	for file, content := range files {
		h.write("ocfp/deployments/"+name+"/"+file, content)
	}

	return h.path("ocfp/deployments/" + name)
}

func (h *repoHarness) git(dir string, args ...string) string {
	h.t.Helper()

	out, err := h.tryGit(dir, args...)
	require.NoError(h.t, err, "git %v in %s: %s", args, dir, out)

	return out
}

func (h *repoHarness) tryGit(dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(h.t.Context(), "git", append([]string{
		"-C", dir, "-c", "user.name=operator", "-c", "user.email=operator@example.com",
	}, args...)...)
	cmd.Env = h.env

	out, err := cmd.CombinedOutput()

	return strings.TrimSpace(string(out)), err //nolint:wrapcheck // the test reports it
}

// run runs the script the way the bastion does, under set -euo pipefail.
func (h *repoHarness) run(extraEnv ...string) string {
	h.t.Helper()

	script := strings.Join([]string{
		"set -euo pipefail",
		`log_info() { echo "INFO: $1"; }`,
		`log_success() { echo "OK: $1"; }`,
		`log_warning() { echo "WARN: $1"; }`,
		`log_error() { echo "ERROR: $1"; }`,
		// The machine that runs the tests can have an ocfp of its own.
		strings.ReplaceAll(provision.NewOCFPManager("pve", h.cfg, nil).GenerateDeploymentReposScript(context.Background()),
			provision.OCFPInstallPath, h.path("installed/ocfp")),
		"echo FINISHED",
	}, "\n")

	cmd := exec.CommandContext(h.t.Context(), "bash", "-c", script) //nolint:gosec // the script under test
	cmd.Env = append(append([]string{}, h.env...), extraEnv...)

	out, err := cmd.CombinedOutput()
	require.NoError(h.t, err, string(out))
	require.Contains(h.t, string(out), "FINISHED")

	return string(out)
}

// tree reads every file under dir, so a test can show nothing changed.
func (h *repoHarness) tree(dir string) map[string]string {
	h.t.Helper()

	out := map[string]string{}

	require.NoError(h.t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		if d.Type()&fs.ModeSymlink != 0 {
			out[p], err = os.Readlink(p)

			return err
		}

		body, err := os.ReadFile(p) //nolint:gosec // a file of the test's own home
		out[p] = string(body)

		return err
	}))

	return out
}

// noLeftovers shows that no half-made repository stayed behind in dir.
func (h *repoHarness) noLeftovers(dir string) {
	h.t.Helper()

	left, err := filepath.Glob(filepath.Join(dir, ".git-ocfp.*"))
	require.NoError(h.t, err)
	assert.Empty(h.t, left)
}

const plainEnv = "kit:\n  name: jumpbox\ngenesis:\n  env: lab-mgmt\nparams:\n  size: small\n"

// The editor has to find every env and ops file of a bastion that init built
// clean in a repository, and be able to save one.
func TestDeploymentRepos_TheEditorFindsAndSavesTheFiles(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	dir := h.deployment("jumpbox", map[string]string{"lab-mgmt.yml": plainEnv, "ops/size.yml": "- type: replace\n"})
	h.deployment("cf", map[string]string{"lab-ocf.yml": plainEnv})

	files := jobexec.EnvFiles{Root: h.deployments()}

	before, err := files.List(t.Context())
	require.NoError(t, err)

	for _, f := range before.Files {
		require.Equal(t, "unversioned", f.State, f.Path)
	}

	out := h.run()

	after, err := files.List(t.Context())
	require.NoError(t, err)
	require.Len(t, after.Files, 3)

	for _, f := range after.Files {
		assert.Equal(t, "clean", f.State, "%s\n%s", f.Path, out)
	}

	assert.Equal(t, "1", h.git(dir, "rev-list", "--count", "HEAD"), "one first commit")
	assert.Equal(t, ".gitignore\nlab-mgmt.yml\nops/size.yml", h.git(dir, "ls-files"))
	assert.Empty(t, h.git(dir, "status", "--porcelain"), "the kit link and .genesis are ignored")
	h.noLeftovers(dir)

	read, err := files.Read(t.Context(), jobexec.EnvFileRequest{Path: "jumpbox/lab-mgmt.yml"})
	require.NoError(t, err)

	_, err = files.Commit(t.Context(), jobexec.EnvFileCommitRequest{
		Path: "jumpbox/lab-mgmt.yml", Base: read.SHA256, Subject: "Grow the jumpbox", Author: "someone",
		Content: []byte(strings.Replace(read.Content, "small", "large", 1)),
	})
	require.NoError(t, err)
	assert.Equal(t, "2", h.git(dir, "rev-list", "--count", "HEAD"))
}

// The commit is made under the bloc's git user, which goes into that one
// repository. No global git config is written, and no remote is added.
func TestDeploymentRepos_IdentityStaysInTheRepository(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	h.cfg.Bastion.Git.User.Name = "Pat O'Neil"
	h.cfg.Bastion.Git.User.Email = "pat@example.com"
	dir := h.deployment("bosh", map[string]string{"lab-mgmt.yml": plainEnv})

	h.run()

	assert.Equal(t, "Pat O'Neil <pat@example.com> Pat O'Neil <pat@example.com>", h.git(dir, "log", "-1", "--format=%an <%ae> %cn <%ce>"))
	assert.Equal(t, "Pat O'Neil", h.git(dir, "config", "--file", ".git/config", "user.name"))
	assert.Equal(t, "pat@example.com", h.git(dir, "config", "--file", ".git/config", "user.email"))
	assert.Empty(t, h.git(dir, "remote"))
	assert.NoFileExists(t, h.path(".gitconfig"))
	assert.NoDirExists(t, h.path(".config/git"))
}

// Without a git user in the bloc config the first commit carries the
// placeholder, which is not left in the repository, where it would win over
// an identity that a person sets later.
func TestDeploymentRepos_PlaceholderIsNotKept(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	dir := h.deployment("bosh", map[string]string{"lab-mgmt.yml": plainEnv})

	h.run()

	assert.Equal(t, "ocfp-bastion@ocfp-test.invalid", h.git(dir, "log", "-1", "--format=%ae"))
	assert.NotContains(t, h.tree(filepath.Join(dir, ".git"))[filepath.Join(dir, ".git", "config")], "user")
	assert.NoFileExists(t, h.path(".gitconfig"))
}

// The marker stands in for a secret in every file that must not be
// committed, and no object of the repository may hold it.
func TestDeploymentRepos_NoSecretIsCommitted(t *testing.T) {
	t.Parallel()

	const secret = "never-commit-me"

	h := newRepoHarness(t)
	dir := h.deployment("bosh", map[string]string{
		"lab-mgmt.yml":                      plainEnv,
		"with-vault.yml":                    "params:\n  password: (( vault \"secret/x:y\" ))\n",
		"literal.yml":                       "params:\n  password: " + secret + "\n",
		"pem.yml":                           "params:\n  key: |\n    -----BEGIN RSA PRIVATE KEY-----\n    " + secret + "\n    -----END RSA PRIVATE KEY-----\n",
		"broken.yml":                        "params: [\n  note " + secret + "\n",
		"creds.yml":                         "a: " + secret + "\n",
		"lab-creds.yml":                     "a: " + secret + "\n",
		"vars-store.yml":                    "a: " + secret + "\n",
		"lab-vars-store.yml":                "a: " + secret + "\n",
		"ops/secrets.yml":                   "a: " + secret + "\n",
		"ops/literal.yml":                   "- value:\n    token: " + secret + "\n",
		"lab-state.json":                    secret,
		"state.json":                        secret,
		"id_ed25519":                        secret,
		"server.key":                        secret,
		"server.pem":                        secret,
		".env":                              "TOKEN=" + secret,
		".saferc":                           secret,
		"notes.txt":                         secret,
		"bin/deploy.sh":                     secret,
		".genesis/manifests/lab-mgmt.yml":   secret,
		".genesis/manifests/lab-store.yml":  secret,
		".genesis/manifests/lab-state.json": secret,
		".genesis/cached/lab/manifest.yml":  secret,
		".genesis/kits/bosh-1.0.0.tar.gz":   secret,
	})
	h.write("ocfp/kits/bosh/kit.yml", secret)
	require.NoError(t, os.Symlink(h.path("ocfp/kits/bosh"), filepath.Join(dir, "dev")))
	h.write("elsewhere.yml", secret)
	require.NoError(t, os.Symlink(h.path("elsewhere.yml"), filepath.Join(dir, "linked.yml")))

	out := h.run()

	assert.Equal(t, ".gitignore\nlab-mgmt.yml\nwith-vault.yml", h.git(dir, "ls-files"))
	assert.NotContains(t, out, secret, "the script's own output may not carry a secret either")

	for _, name := range []string{"literal.yml", "pem.yml", "broken.yml", "ops/literal.yml"} {
		assert.Contains(t, out, name, "a file that was left out is named")
	}

	for _, object := range strings.Fields(h.git(dir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")) {
		assert.NotContains(t, h.git(dir, "cat-file", "-p", object), secret)
	}

	for _, name := range []string{
		"creds.yml", "lab-creds.yml", "vars-store.yml", "lab-vars-store.yml", "ops/secrets.yml", "lab-state.json", "state.json",
		"id_ed25519", "server.key", "server.pem", ".env", ".saferc", "dev",
		".genesis/manifests/lab-mgmt.yml", ".genesis/manifests/lab-store.yml", ".genesis/cached/lab/manifest.yml",
	} {
		_, err := h.tryGit(dir, "check-ignore", "-q", name)
		assert.NoError(t, err, "%s is not ignored, so a later git add would take it", name)
	}

	info, err := os.Stat(filepath.Join(dir, ".git"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o700), info.Mode().Perm(), "the env files are private, so their history is too")
}

// An operator's .gitignore keeps its lines, and gains the ones for secrets
// at its end, where they win over an earlier line that lets a file in.
func TestDeploymentRepos_AnExistingGitignoreIsKept(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	dir := h.deployment("bosh", map[string]string{
		"lab-mgmt.yml": plainEnv, "scratch.yml": plainEnv, "creds.yml": "a: b\n",
		".gitignore": "scratch.yml\n!creds.yml",
	})

	h.run()

	body, err := os.ReadFile(filepath.Join(dir, ".gitignore")) //nolint:gosec // a file of the test's own home
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(body), "scratch.yml\n!creds.yml\n"), string(body))
	assert.Equal(t, ".gitignore\nlab-mgmt.yml", h.git(dir, "ls-files"))
}

// A second run finds the repository and changes nothing at all.
func TestDeploymentRepos_ARerunChangesNothing(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	h.deployment("bosh", map[string]string{"lab-mgmt.yml": plainEnv})
	h.run()

	h.write("ocfp/deployments/bosh/lab-ocf.yml", plainEnv)
	before := h.tree(h.deployments())

	h.run()
	assert.Equal(t, before, h.tree(h.deployments()))
}

// An existing bastion whose repositories went missing one by one gets the
// missing one, with the files it holds now, and keeps the others.
func TestDeploymentRepos_ARerunRepairsAMissingRepository(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	bosh := h.deployment("bosh", map[string]string{"lab-mgmt.yml": plainEnv})
	cf := h.deployment("cf", map[string]string{"lab-ocf.yml": plainEnv})
	h.run()

	head := h.git(bosh, "rev-parse", "HEAD")
	require.NoError(t, os.RemoveAll(filepath.Join(cf, ".git")))
	// A run that was killed half way leaves its working directory behind.
	h.write("ocfp/deployments/cf/.git-ocfp.abc123/HEAD", "ref: refs/heads/main\n")

	h.run()

	assert.Equal(t, head, h.git(bosh, "rev-parse", "HEAD"))
	assert.Equal(t, ".gitignore\nlab-ocf.yml", h.git(cf, "ls-files"))
	assert.Equal(t, 1, strings.Count(h.tree(cf)[filepath.Join(cf, ".gitignore")], "/.genesis/\n"), "the rules are added once")
	h.noLeftovers(cf)
}

// A directory that is a repository already, or sits inside one, is never
// touched, whatever state that repository is in. A workstation's checkouts
// are of these kinds.
func TestDeploymentRepos_ExistingRepositoriesAreLeftAlone(t *testing.T) {
	t.Parallel()

	files := map[string]string{"lab-mgmt.yml": plainEnv, "literal.yml": "password: abcdef\n"}

	for name, setup := range map[string]func(h *repoHarness, dir string){
		"a checkout with changes": func(h *repoHarness, dir string) {
			h.git(dir, "init", "--quiet")
			h.git(dir, "add", "lab-mgmt.yml")
			h.git(dir, "commit", "--quiet", "-m", "mine")
			h.git(dir, "remote", "add", "origin", "https://example.com/bosh")
			h.write("ocfp/deployments/bosh/lab-mgmt.yml", plainEnv+"# changed\n")
		},
		"a repository with no commit": func(h *repoHarness, dir string) { h.git(dir, "init", "--quiet") },
		"a worktree's .git file": func(h *repoHarness, _ string) {
			h.write("ocfp/deployments/bosh/.git", "gitdir: /absent/.git/worktrees/bosh\n")
		},
		"a dangling .git link": func(h *repoHarness, dir string) {
			require.NoError(h.t, os.Symlink("/absent/repository", filepath.Join(dir, ".git")))
		},
		"a deployments root that is a clone": func(h *repoHarness, _ string) { h.git(h.deployments(), "init", "--quiet") },
		"a home that is a repository":        func(h *repoHarness, _ string) { h.git(h.home, "init", "--quiet") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newRepoHarness(t)
			dir := h.deployment("bosh", files)
			setup(h, dir)

			before := h.tree(h.home)

			h.run()
			assert.Equal(t, before, h.tree(h.home))
		})
	}
}

// A deployments directory reached through a link is judged by where it
// really is, as on a workstation where it leads into a checkout.
func TestDeploymentRepos_ALinkIntoACheckoutIsLeftAlone(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	h.write("src/work/deployments/bosh/.genesis/config", "deployment_type: bosh\n")
	h.write("src/work/deployments/bosh/lab-mgmt.yml", plainEnv)
	h.git(h.path("src/work"), "init", "--quiet")
	require.NoError(t, os.Symlink(h.path("src/work/deployments"), h.deployments()))

	before := h.tree(h.path("src"))

	h.run()
	assert.Equal(t, before, h.tree(h.path("src")))
}

// Only the directories that the editor lists become repositories.
func TestDeploymentRepos_OtherDirectoriesAreLeftAlone(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	h.write("ocfp/deployments/notes/lab.yml", plainEnv)
	h.write("aside/.genesis/config", "deployment_type: x\n")
	require.NoError(t, os.Symlink(h.path("aside"), filepath.Join(h.deployments(), "aside")))

	before := h.tree(h.home)

	h.run()
	assert.Equal(t, before, h.tree(h.home))
}

// A bastion with no deployments yet has nothing to do.
func TestDeploymentRepos_NoDeploymentsDirectory(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	h.run()
	assert.NoDirExists(t, h.deployments())
}

// Without an ocfp that can tell which files hold a secret, no repository is
// made. One with nothing in it would be left as it is by every later run.
func TestDeploymentRepos_WaitsForAnOCFPThatCanCheck(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	h.deployment("bosh", map[string]string{"lab-mgmt.yml": plainEnv})
	h.ocfp("#!/usr/bin/env bash\necho 'unknown command \"envfiles\"' >&2\nexit 1\n")

	for _, want := range []provision.UncheckedRepos{{InHome: true}, {}, {NoOCFP: true}} {
		before := h.tree(h.home)
		out := h.run()
		assert.Equal(t, before, h.tree(h.home))
		assert.Contains(t, out, "WARN: ")

		got, unchecked := provision.ParseUncheckedRepos(out)
		assert.True(t, unchecked, out)
		assert.Equal(t, want, got)

		// The copy in the home directory becomes the installed one, and
		// then there is none.
		if want.InHome {
			require.NoError(t, os.Mkdir(h.path("installed"), 0o750))
			require.NoError(t, os.Rename(h.path("ocfp/cli/bin/ocfp"), h.path("installed/ocfp")))
		} else if !want.NoOCFP {
			require.NoError(t, os.Remove(h.path("installed/ocfp")))
		}
	}
}

// With an ocfp that checks the files, there is nothing to pass on.
func TestDeploymentRepos_SaysNothingWhenTheFilesWereChecked(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	h.deployment("bosh", map[string]string{"lab-mgmt.yml": plainEnv})

	_, unchecked := provision.ParseUncheckedRepos(h.run())
	assert.False(t, unchecked)
}

// A git that fails leaves no half-made repository, and the run goes on.
func TestDeploymentRepos_AFailedCommitLeavesNoRepository(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	dir := h.deployment("bosh", map[string]string{"lab-mgmt.yml": plainEnv})

	git, err := exec.LookPath("git")
	require.NoError(t, err)
	h.write("bin/git", "#!/usr/bin/env bash\nfor a in \"$@\"; do [ \"$a\" = commit ] && exit 1; done\nexec '"+git+"' \"$@\"\n")
	require.NoError(t, os.Chmod(h.path("bin/git"), 0o700)) //nolint:gosec // a fixture that bash runs

	out := h.run("PATH=" + h.path("bin") + ":" + os.Getenv("PATH"))
	assert.Contains(t, out, "WARN: ")
	assert.NoDirExists(t, filepath.Join(dir, ".git"))
	h.noLeftovers(dir)

	h.run()
	assert.Equal(t, ".gitignore\nlab-mgmt.yml", h.git(dir, "ls-files"))
}

// Git variables of the session that runs init point at another repository,
// and none of them may steer this one.
func TestDeploymentRepos_IgnoresTheSessionsGitVariables(t *testing.T) {
	t.Parallel()

	h := newRepoHarness(t)
	dir := h.deployment("bosh", map[string]string{"lab-mgmt.yml": plainEnv})
	h.write("other/file", "x\n")
	h.git(h.path("other"), "init", "--quiet")

	before := h.tree(h.path("other"))

	h.run("GIT_DIR="+h.path("other/.git"), "GIT_WORK_TREE="+h.path("other"), "GIT_AUTHOR_NAME=stranger", "GIT_INDEX_FILE="+h.path("other/index"))

	assert.Equal(t, before, h.tree(h.path("other")))
	assert.Equal(t, ".gitignore\nlab-mgmt.yml", h.git(dir, "ls-files"))
	assert.NotContains(t, h.git(dir, "log", "-1", "--format=%an"), "stranger")
}

// The configure phase makes the repositories once repo-init has made each
// .genesis, and before it fails for a kit that is missing.
func TestConfigureScript_MakesTheRepositoriesBeforeTheMissingKitCheck(t *testing.T) {
	t.Parallel()

	script := provision.NewOCFPManager("pve", &config.Config{Name: "ocfp-test"}, nil).GenerateOCFPConfigureScript(context.Background())

	made := strings.Index(script, "ocfp_init_deployment_repo \"")
	require.Positive(t, made)
	assert.Greater(t, made, strings.LastIndex(script, `log_success "genesis repo-init completed`))
	assert.Less(t, made, strings.Index(script, "Genesis kits missing"))
}

// Files with a literal secret get the same notice, which names the
// deployment and no file, so that init prints it once.
func TestDeploymentRepos_TellsTheOperatorWhatWasLeftOut(t *testing.T) {
	t.Parallel()

	const (
		leftOut = "Init didn't commit some env or ops files of the bosh deployment, because they hold a literal secret or couldn't be checked for one. " +
			"Run 'git status' in that deployment's directory on the bastion to find them, move each secret to vault, and then commit the files."
		ignoreFile = "The .gitignore of the cf deployment on the bastion isn't a regular file, so init can't add what git must ignore. Replace it with a regular file."
		noRepo     = "Init couldn't make the cf deployment on the bastion a git repository, so the environment file editor can't save files in it. The next init tries again."
	)

	h := newRepoHarness(t)
	h.deployment("bosh", map[string]string{"lab-mgmt.yml": plainEnv, "one.yml": "password: abcdef\n", "ops/two.yml": "password: abcdef\n"})
	require.NoError(t, os.Mkdir(filepath.Join(h.deployment("cf", nil), ".gitignore"), 0o750))

	notices, _ := provision.OperatorNotices(h.run())
	assert.Equal(t, []string{leftOut, leftOut, ignoreFile, noRepo}, notices)
}
