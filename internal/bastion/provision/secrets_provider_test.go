package provision

import (
	"context"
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

// fakeProviderSafeScript is a safe that lists the targets in its targets
// file, on stderr as safe does, and has ops as its current target.
const fakeProviderSafeScript = `#!/bin/sh
dir=$(dirname "$0")
if [ "$1" = targets ]; then
  while IFS= read -r name; do printf '{"name": "%s"}\n' "$name"; done < "$dir/targets" >&2
  exit 0
fi
[ "$1" = target ] && [ $# = 1 ] && printf 'Currently targeting ops at https://ops.example\n' >&2
exit 0
`

// fakeProviderGenesisScript is a genesis whose secrets-provider command
// writes or removes the provider in the repository it runs in, unless the
// repository's .genesis holds a file named refuse. Every call is logged with
// the repository's name.
const fakeProviderGenesisScript = `#!/bin/sh
dir=$(dirname "$0")
printf '%s: %s\n' "$(basename "$PWD")" "$*" >> "$dir/calls"
[ "$1" = secrets-provider ] || exit 0
[ ! -e .genesis/refuse ] || exit 1
printf 'deployment_type: test\n' > .genesis/config
[ "$2" = -c ] || printf 'secrets_provider:\n  alias: %s\n' "$2" >> .genesis/config
`

// providerRun is one run of the genesis_secrets_providers script.
type providerRun struct {
	home  string
	out   string
	calls string
	err   error
}

// config returns what the repository's .genesis/config holds.
func (r providerRun) config(t *testing.T, repo string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(r.home, "ocfp", "deployments", repo, ".genesis", "config"))
	require.NoError(t, err)

	return string(data)
}

// providerConfig is a .genesis/config whose secrets provider names alias.
func providerConfig(alias string) string {
	return "deployment_type: test\nsecrets_provider:\n  alias: " + alias + "\n  url: https://vault.example\n"
}

// runSecretsProviders runs the phase's script for the bloc lab over repos,
// which maps each repository to its .genesis/config. setup changes the
// deployments directory first.
func runSecretsProviders(t *testing.T, repos map[string]string, targets []string, migrated bool, setup func(deployments string)) providerRun {
	t.Helper()

	for _, tool := range []string{"bash", "jq", "graft"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not available")
		}
	}

	home, bin := t.TempDir(), t.TempDir()
	deployments := filepath.Join(home, "ocfp", "deployments")

	for repo, cfg := range repos {
		dir := filepath.Join(deployments, repo, ".genesis")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), []byte(cfg), 0o600))
	}

	if setup != nil {
		setup(deployments)
	}

	if migrated {
		state := filepath.Join(home, ".local", "state", "ocfp", "lab")
		require.NoError(t, os.MkdirAll(state, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(state, vault.MigratedMarkerName), []byte("migrated\n"), 0o600))
	}

	for name, script := range map[string]string{"safe": fakeProviderSafeScript, "genesis": fakeProviderGenesisScript} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700)) // #nosec G306 -- the fake must be executable
	}

	require.NoError(t, os.WriteFile(filepath.Join(bin, "targets"), []byte(strings.Join(targets, "\n")+"\n"), 0o600))

	script := NewOCFPManager("pve", &config.Config{Name: "lab"}, nil).GenerateGenesisSecretsProvidersScript(context.Background())
	full := strings.Join([]string{
		"set -euo pipefail",
		`log_info() { printf 'INFO %s\n' "$*"; }`,
		`log_success() { printf 'OK %s\n' "$*"; }`,
		`log_warning() { printf 'WARN %s\n' "$*"; }`,
		`log_error() { printf 'ERROR %s\n' "$*"; }`,
		script,
	}, "\n")

	cmd := exec.CommandContext(t.Context(), "bash", "-c", full)
	cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + home, "OCFP_BLOC=lab"}

	out, err := cmd.CombinedOutput()

	calls, readErr := os.ReadFile(filepath.Join(bin, "calls"))
	if readErr != nil {
		require.ErrorIs(t, readErr, os.ErrNotExist)
	}

	return providerRun{home: home, out: string(out), calls: string(calls), err: err}
}

// The vault migration points every repository at the bloc's own vault. An
// init that runs after it keeps that. Taking the provider out would leave
// Genesis on whichever safe target is current, which belongs to the operator.
func TestGenesisSecretsProviders_KeepsTheBlocsOwnVault(t *testing.T) {
	own := providerConfig("lab-mgmt")

	run := runSecretsProviders(t,
		map[string]string{"shield": own, "bosh": providerConfig("lab-inception"), "fresh": "deployment_type: test\n"},
		[]string{"ops", "lab-inception", "lab-mgmt"}, true, nil)
	require.NoError(t, run.err, run.out)

	assert.Equal(t, own, run.config(t, "shield"))
	assert.NotContains(t, run.calls, "shield: secrets-provider")

	// The inception vault is retired after the migration, so a repository
	// that still names it loses that provider, as before.
	assert.Contains(t, run.calls, "bosh: secrets-provider -c")
	assert.NotContains(t, run.config(t, "bosh"), "secrets_provider")
	assert.NotContains(t, run.calls, "fresh: secrets-provider")
}

// Before the migration is recorded, the inception vault holds the secrets,
// so a repository that names either of the bloc's vaults is pointed at it.
func TestGenesisSecretsProviders_UsesInceptionUntilTheMigration(t *testing.T) {
	run := runSecretsProviders(t,
		map[string]string{"shield": providerConfig("lab-mgmt"), "fresh": "deployment_type: test\n"},
		[]string{"ops", "lab-inception", "lab-mgmt"}, false, nil)
	require.NoError(t, run.err, run.out)

	for _, repo := range []string{"shield", "fresh"} {
		assert.Contains(t, run.config(t, repo), "alias: lab-inception", repo)
	}
}

// A repository whose provider names another vault, or whose config does not
// say, is not ocfp's to change. The phase stops before it changes any
// repository, whether or not the bloc's secrets have moved.
func TestGenesisSecretsProviders_RefusesAProviderItCannotPlace(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		setup  func(t *testing.T, repo string)
		want   string
	}{
		"another vault":        {config: providerConfig("ops"), want: "names the safe target ops"},
		"a sibling's vault":    {config: providerConfig("biglab-mgmt"), want: "names the safe target biglab-mgmt"},
		"no safe target":       {config: "secrets_provider:\n  url: https://vault.example\n", want: "names no safe target"},
		"not a map":            {config: "secrets_provider: lab-mgmt\n", want: "names no safe target"},
		"not YAML":             {config: "secrets_provider: [\n", want: "cannot be read"},
		"more than one record": {config: "a: 1\n---\nb: 2\n", want: "cannot be read"},
		"a directory": {setup: func(t *testing.T, repo string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(repo, ".genesis", "config")))
			require.NoError(t, os.Mkdir(filepath.Join(repo, ".genesis", "config"), 0o700))
		}, want: "cannot be read"},
		"a link to nothing": {setup: func(t *testing.T, repo string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(repo, ".genesis", "config")))
			require.NoError(t, os.Symlink(filepath.Join(repo, "gone"), filepath.Join(repo, ".genesis", "config")))
		}, want: "cannot be read"},
		"a directory that cannot be searched": {setup: func(t *testing.T, repo string) {
			t.Helper()

			if os.Geteuid() == 0 {
				t.Skip("root searches every directory")
			}

			dir := filepath.Join(repo, ".genesis")
			require.NoError(t, os.Chmod(dir, 0))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // the test's own directory, opened again for its removal
		}, want: "cannot be read"},
	} {
		for _, migrated := range []bool{true, false} {
			state := " before the migration"
			if migrated {
				state = " after the migration"
			}

			t.Run(name+state, func(t *testing.T) {
				run := runSecretsProviders(t,
					map[string]string{"aaa": providerConfig("lab-inception"), "zzz": tc.config},
					[]string{"ops", "lab-inception", "lab-mgmt"}, migrated,
					func(deployments string) {
						if tc.setup != nil {
							tc.setup(t, filepath.Join(deployments, "zzz"))
						}
					})

				require.Error(t, run.err, run.out)
				assert.Contains(t, run.out, "ERROR The zzz repository")
				assert.Contains(t, run.out, tc.want)
				assert.Contains(t, run.out, "no deployment was changed")
				assert.Empty(t, run.calls, "genesis must not run in any repository")
				assert.Equal(t, providerConfig("lab-inception"), run.config(t, "aaa"))
			})
		}
	}
}
