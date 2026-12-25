package provision

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// kitCloneHarness runs the kit checkout, repo-init, and missing-kit blocks
// together, as the configure script does, with real git, a fake genesis, and
// a sleep that only records how long it was asked to wait.
type kitCloneHarness struct {
	*configureHarness

	bin string
}

func newKitCloneHarness(t *testing.T) *kitCloneHarness {
	t.Helper()

	h := &kitCloneHarness{configureHarness: newConfigureHarness(t)}
	h.bin = h.path("bin")
	require.NoError(t, os.MkdirAll(h.bin, 0o755))

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)

	writeFakeExecutableFile(t, filepath.Join(h.bin, "genesis"), fakeGenesis)
	writeFakeExecutableFile(t, filepath.Join(h.bin, "sleep"), "#!/usr/bin/env bash\necho \"$1\" >> \"$HOME/slept\"\n")
	// git fails as many clones as $HOME/fail-clones says, then works.
	writeFakeExecutableFile(t, filepath.Join(h.bin, "git"), `#!/usr/bin/env bash
if [ "$1" = clone ] && [ -s "$HOME/fail-clones" ]; then
    left=$(cat "$HOME/fail-clones")
    if [ "$left" -gt 0 ]; then
        echo $((left - 1)) > "$HOME/fail-clones"
        echo "fatal: unable to access the repository" >&2
        exit 128
    fi
fi
exec `+shellSingleQuote(realGit)+` "$@"
`)

	h.env = append(h.env,
		"PATH="+h.bin+":"+os.Getenv("PATH"),
		"FAKE_GENESIS_LOG="+h.path("genesis-args.log"),
	)

	return h
}

// configure returns stdout, stderr, and bash's error.
func (h *kitCloneHarness) configure(dev []string, kitRepos map[string]string) (string, string, error) {
	h.t.Helper()

	om := NewOCFPManager("pve", &config.Config{Name: "ocfp-test"}, nil)

	script := strings.Join([]string{
		"set -euo pipefail",
		`log_info() { echo "INFO: $1"; }`,
		`log_success() { echo "OK: $1"; }`,
		`log_warning() { echo "WARN: $1"; }`,
		`log_error() { echo "ERROR: $1"; }`,
		"DEPLOYMENTS_ROOT=" + shellSingleQuote(h.deploys),
		"KITS_ROOT=" + shellSingleQuote(h.kits),
		"DEV_DEPLOYMENTS=" + formatShellArray(dev),
		"RELEASE_DEPLOYMENTS=()",
		`mkdir -p "${DEPLOYMENTS_ROOT}" "${KITS_ROOT}"`,
		strings.Join(generateKitCheckoutBlock(kitRepos, nil), "\n"),
		strings.Join(om.generateGenesisRepoInitScript(), "\n"),
		strings.Join(generateMissingKitsBlock(), "\n"),
		"echo FINISHED",
	}, "\n")

	var stdout, stderr strings.Builder

	cmd := exec.CommandContext(h.t.Context(), "bash", "-c", script)
	cmd.Env = h.env
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()

	return stdout.String(), stderr.String(), err
}

func (h *kitCloneHarness) slept() []string {
	data, err := os.ReadFile(h.path("slept"))
	if os.IsNotExist(err) {
		return nil
	}

	require.NoError(h.t, err)

	return strings.Fields(string(data))
}

func TestKitClone_RetriesAFailureThatPasses(t *testing.T) {
	t.Parallel()

	h := newKitCloneHarness(t)
	repos := map[string]string{"cf": h.newUpstream("cf")}
	require.NoError(t, os.WriteFile(h.path("fail-clones"), []byte("2"), 0o600))

	stdout, stderr, err := h.configure([]string{"cf"}, repos)
	require.NoError(t, err, stdout+stderr)

	assert.FileExists(t, filepath.Join(h.deploys, "cf", "dev", "README"))
	assert.FileExists(t, filepath.Join(h.deploys, "cf", ".genesis", "config"))
	assert.Equal(t, []string{"5", "15"}, h.slept(), "a pause before each new attempt, and none after the last")
	assert.Contains(t, stdout, "FINISHED")
}

func TestKitClone_MissingKitsFailAfterTheOthersAreDone(t *testing.T) {
	t.Parallel()

	h := newKitCloneHarness(t)
	repos := map[string]string{
		"autoscaler": h.path("upstream/absent-autoscaler"),
		"cf":         h.newUpstream("cf"),
		"scheduler":  h.path("upstream/absent-scheduler"),
		"shield":     h.newUpstream("shield"),
	}

	stdout, stderr, err := h.configure([]string{"autoscaler", "cf", "scheduler", "shield"}, repos)
	require.Error(t, err, stdout+stderr)
	assert.NotContains(t, stdout, "FINISHED")

	for _, name := range []string{"cf", "shield"} {
		assert.FileExists(t, filepath.Join(h.deploys, name, ".genesis", "config"), "%s was not set up:\n%s", name, stdout)
		assert.FileExists(t, filepath.Join(h.deploys, name, "dev", "README"))
	}

	for _, name := range []string{"autoscaler", "scheduler"} {
		assert.NoFileExists(t, filepath.Join(h.deploys, name, ".genesis", "config"))
		assert.NoFileExists(t, filepath.Join(h.deploys, name, "dev"))
	}

	// An error keeps the end of stderr, so the names have to be there.
	assert.Contains(t, stderr, "Genesis kits missing after 3 attempts each: autoscaler scheduler\n")
	assert.Contains(t, stderr, "run ocfp init bastion again")
	assert.Contains(t, stderr, "kit_repo")
	assert.Len(t, h.slept(), 4, "two pauses for each missing kit")
}

func TestKitClone_ARerunRepairsOnlyWhatIsMissing(t *testing.T) {
	t.Parallel()

	h := newKitCloneHarness(t)
	repos := map[string]string{"cf": h.newUpstream("cf"), "shield": h.path("upstream/shield")}
	dev := []string{"cf", "shield"}

	_, _, err := h.configure(dev, repos)
	require.Error(t, err)

	local := filepath.Join(h.kits, "cf", "local-change")
	require.NoError(t, os.WriteFile(local, []byte("mine\n"), 0o600))
	before := h.git(filepath.Join(h.kits, "cf"), "rev-parse", "HEAD")
	require.NoError(t, os.Remove(h.path("genesis-args.log")))
	h.newUpstream("shield")

	stdout, stderr, err := h.configure(dev, repos)
	require.NoError(t, err, stdout+stderr)

	assert.FileExists(t, filepath.Join(h.deploys, "shield", "dev", "README"))
	assert.FileExists(t, filepath.Join(h.deploys, "shield", ".genesis", "config"))
	assert.FileExists(t, local)
	assert.Equal(t, before, h.git(filepath.Join(h.kits, "cf"), "rev-parse", "HEAD"))

	args, err := os.ReadFile(h.path("genesis-args.log"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(args), "repo-init"), "only the repaired kit's repository is initialized: %s", args)
	assert.Contains(t, string(args), "shield")
}

func TestConfigureScript_ChecksForMissingKitsLast(t *testing.T) {
	t.Parallel()

	om := NewOCFPManager("pve", &config.Config{Name: "ocfp-test"}, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	check := strings.Index(script, "Genesis kits missing")
	require.Positive(t, check)
	assert.Greater(t, check, strings.LastIndex(script, `log_success "genesis repo-init completed`))
}
