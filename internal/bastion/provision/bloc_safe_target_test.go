package provision

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pinnedFakeSafeScript is a safe that answers reads only through the
// targets listed in its allowed file, named with -T. Like safe, it refuses
// to list targets when SAFE_TARGET names one it does not know. A bare read, which safe
// would send to the operator's current target, fails. Every call is logged,
// one line each, to the calls file.
const pinnedFakeSafeScript = `#!/bin/sh
dir=$(dirname "$0")
printf '%s\n' "$*" >> "$dir/calls"
if [ "$1" = targets ] && [ -n "${SAFE_TARGET:-}" ] && ! grep -Fx -- "$SAFE_TARGET" "$dir/targets" >/dev/null; then
  printf '!! unknown target %s\n' "$SAFE_TARGET" >&2
  exit 1
fi
if [ "$1" = targets ] && [ "${2:-}" = --json ]; then
  printf '['
  sep=''
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    printf '%s\n  {\n    "name": "%s",\n    "url": "https://vault.example:8200"\n  }' "$sep" "$name"
    sep=','
  done < "$dir/targets"
  printf '\n]\n'
  exit 0
fi
if [ "$1" != -T ] || ! grep -Fx -- "$2" "$dir/allowed" >/dev/null; then
  printf '!! read went to the wrong vault\n' >&2
  exit 1
fi
shift 2
case "$1" in
  exists) exit 0 ;;
  tree) printf 'secret/config/lab\n'; exit 0 ;;
  get)
    case "$2" in
      *:host) printf 'pve.example\n' ;;
      *:node) printf 'pve1\n' ;;
      *:token_id) printf 'root@pam!ocfp\n' ;;
      *:token_secret) printf 's3cret\n' ;;
      *) printf '\n' ;;
    esac
    exit 0
    ;;
esac
exit 1
`

// fakePMXScript is a pmx whose context list always holds the bloc's context.
const fakePMXScript = `#!/bin/sh
if [ "$1" = ctx ] && [ "$2" = list ]; then
  printf 'lab-cpi\n'
fi
exit 0
`

// safeScriptRun is one run of a bastion script against the pinned fake safe.
type safeScriptRun struct {
	out   string
	err   error
	calls []string
}

// runWithPinnedSafe runs script under bash with OCFP_BLOC=lab, a fake safe
// that knows targets and answers only through allowed, a fake pmx, and env
// added to the environment.
func runWithPinnedSafe(t *testing.T, script string, targets, allowed []string, env ...string) safeScriptRun {
	t.Helper()

	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available")
	}

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "safe"), []byte(pinnedFakeSafeScript), 0o700)) // #nosec G306 -- the fake safe must be executable
	require.NoError(t, os.WriteFile(filepath.Join(bin, "pmx"), []byte(fakePMXScript), 0o700))         // #nosec G306 -- the fake pmx must be executable
	require.NoError(t, os.WriteFile(filepath.Join(bin, "targets"), []byte(strings.Join(targets, "\n")+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "allowed"), []byte(strings.Join(allowed, "\n")+"\n"), 0o600))

	full := strings.Join([]string{
		"set -euo pipefail",
		`log_info() { :; }`,
		`log_success() { :; }`,
		`log_warning() { printf 'WARN %s\n' "$*"; }`,
		`log_error() { printf 'ERROR %s\n' "$*"; }`,
		"OCFP_BLOC=lab",
		script,
		`printf 'BLOC_SAFE_TARGET=%s\n' "$BLOC_SAFE_TARGET"`,
	}, "\n")

	cmd := exec.CommandContext(t.Context(), "bash", "-c", full)
	cmd.Env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + bin,
		"XDG_CONFIG_HOME=" + filepath.Join(bin, "config"),
	}
	cmd.Env = append(cmd.Env, env...)

	out, err := cmd.CombinedOutput()

	var calls []string
	if raw, readErr := os.ReadFile(filepath.Join(bin, "calls")); readErr == nil {
		calls = strings.Split(strings.TrimSpace(string(raw)), "\n")
	}

	return safeScriptRun{out: string(out), err: err, calls: calls}
}

// vaultReads returns the logged calls that reach a vault, leaving out the
// target listing, which reads only ~/.saferc.
func vaultReads(calls []string) []string {
	var reads []string

	for _, call := range calls {
		if call != "" && call != "targets --json" {
			reads = append(reads, call)
		}
	}

	return reads
}

// The bastion's safe reads name the bloc's own target with -T. The bloc's
// inception target holds its secrets until `ocfp vault migrate` records the
// move, even once the mgmt vault's target is registered. After the record
// the mgmt target wins, a missing inception target falls back to mgmt, and
// a sibling's target that merely contains the bloc's name never counts.
// With no target of its own the read refuses rather than go to the
// operator's current target.
func TestBlocSafeTargetSnippet_PinsReadsToTheBlocsOwnTarget(t *testing.T) {
	for name, tc := range map[string]struct {
		targets    []string
		migrated   bool
		wantTarget string
	}{
		"the bloc is bootstrapping":           {targets: []string{"ops", "lab-inception"}, wantTarget: "lab-inception"},
		"the mgmt vault is up, not migrated":  {targets: []string{"ops", "lab-mgmt", "lab-inception"}, wantTarget: "lab-inception"},
		"the bloc is migrated":                {targets: []string{"ops", "lab-inception", "lab-mgmt"}, migrated: true, wantTarget: "lab-mgmt"},
		"migrated, inception target deleted":  {targets: []string{"ops", "lab-mgmt"}, migrated: true, wantTarget: "lab-mgmt"},
		"unmigrated, inception target absent": {targets: []string{"ops", "lab-mgmt"}, wantTarget: "lab-mgmt"},
		"only siblings' targets":              {targets: []string{"ops", "biglab-mgmt", "lab-east-inception"}},
		"no targets at all":                   {},
	} {
		t.Run(name, func(t *testing.T) {
			script := strings.Join(blocSafeTargetSnippet(""), "\n") + "\n" +
				`if VALUE="$(ocfp_bloc_safe get secret/config/lab:key)"; then printf 'READ ok\n'; else printf 'READ refused\n'; fi`

			state := t.TempDir()
			if tc.migrated {
				require.NoError(t, os.MkdirAll(filepath.Join(state, "ocfp", "lab"), 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(state, "ocfp", "lab", vault.MigratedMarkerName), []byte("migrated\n"), 0o600))
			}

			// A sibling's record never moves this bloc.
			require.NoError(t, os.MkdirAll(filepath.Join(state, "ocfp", "biglab"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(state, "ocfp", "biglab", vault.MigratedMarkerName), []byte("migrated\n"), 0o600))

			run := runWithPinnedSafe(t, script, tc.targets, []string{tc.wantTarget}, "XDG_STATE_HOME="+state)
			require.NoError(t, run.err, run.out)
			assert.Contains(t, run.out, "BLOC_SAFE_TARGET="+tc.wantTarget+"\n")

			if tc.wantTarget == "" {
				assert.Contains(t, run.out, "READ refused")
				assert.Empty(t, vaultReads(run.calls), "a refused read never runs safe")

				return
			}

			assert.Contains(t, run.out, "READ ok")
			assert.Equal(t, []string{"-T " + tc.wantTarget + " get secret/config/lab:key"}, vaultReads(run.calls))
		})
	}
}

// markerFaults puts something at, or on the way to, the bloc lab's record
// under a state home, so that the record cannot be read.
func markerFaults() map[string]func(t *testing.T, state string) {
	return map[string]func(t *testing.T, state string){
		"a directory in the record's place": func(t *testing.T, state string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Join(state, "ocfp", "lab", vault.MigratedMarkerName), 0o750))
		},
		"a link to nothing": func(t *testing.T, state string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Join(state, "ocfp", "lab"), 0o750))
			require.NoError(t, os.Symlink(filepath.Join(state, "gone"), filepath.Join(state, "ocfp", "lab", vault.MigratedMarkerName)))
		},
		"a file in the directory's place": func(t *testing.T, state string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Join(state, "ocfp"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(state, "ocfp", "lab"), nil, 0o600))
		},
		"a state directory on a missing disk": func(t *testing.T, state string) {
			t.Helper()
			require.NoError(t, os.Symlink(filepath.Join(state, "gone"), filepath.Join(state, "ocfp")))
		},
		"a directory that cannot be searched": func(t *testing.T, state string) {
			t.Helper()

			if os.Geteuid() == 0 {
				t.Skip("root searches every directory")
			}

			dir := filepath.Join(state, "ocfp", "lab")
			require.NoError(t, os.MkdirAll(dir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(dir, vault.MigratedMarkerName), []byte("migrated\n"), 0o600))
			require.NoError(t, os.Chmod(dir, 0o000))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // the test's own directory, opened again for its removal
		},
	}
}

// A record that cannot be read does not say which vault holds the bloc's
// secrets. The script chooses neither, says why, and every read refuses.
// The CLI refuses the same records.
func TestBlocSafeTargetSnippet_ChoosesNothingWithoutAReadableRecord(t *testing.T) {
	for name, fault := range markerFaults() {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			fault(t, state)

			script := strings.Join(blocSafeTargetSnippet(""), "\n") + "\n" +
				`if VALUE="$(ocfp_bloc_safe get secret/config/lab:key)"; then printf 'READ ok\n'; else printf 'READ refused\n'; fi`

			run := runWithPinnedSafe(t, script, []string{"lab-inception", "lab-mgmt"}, []string{"lab-inception", "lab-mgmt"}, "XDG_STATE_HOME="+state)
			require.NoError(t, run.err, run.out)
			assert.Contains(t, run.out, "BLOC_SAFE_TARGET=\n")
			assert.Contains(t, run.out, "the vault-migrated marker cannot be read: "+state)
			assert.Contains(t, run.out, "READ refused")
			assert.NotContains(t, run.out, "no safe target is registered")
			assert.Empty(t, vaultReads(run.calls), "a refused read never runs safe")

			t.Setenv("OCFP_HOME", "")
			t.Setenv("XDG_STATE_HOME", state)

			_, err := vault.ReadBlocVaultMigrated("lab")
			require.ErrorIs(t, err, vault.ErrMigratedMarkerUnreadable)
		})
	}
}

// pmx_context ends with the reason, and never reads a credential.
func TestGeneratePMXContextScript_RefusesARecordItCannotRead(t *testing.T) {
	state := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(state, "ocfp", "lab", vault.MigratedMarkerName), 0o750))

	script := NewOCFPManager("pve", &config.Config{Name: "lab", Provider: "pve"}, nil).
		GeneratePMXContextScript(context.Background())

	run := runWithPinnedSafe(t, script, []string{"lab-inception", "lab-mgmt"}, []string{"lab-inception", "lab-mgmt"}, "XDG_STATE_HOME="+state)
	require.Error(t, run.err)
	assert.Contains(t, run.out, "ERROR pmx_context: the vault-migrated marker cannot be read: ")
	assert.Empty(t, vaultReads(run.calls))
}

// OCFP_HOME, when set, holds ocfp's state, as it does for the CLI.
func TestBlocSafeTargetSnippet_ReadsTheRecordUnderOcfpHome(t *testing.T) {
	ocfpHome := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ocfpHome, "lab"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(ocfpHome, "lab", vault.MigratedMarkerName), []byte("migrated\n"), 0o600))

	script := strings.Join(blocSafeTargetSnippet(""), "\n")
	run := runWithPinnedSafe(t, script, []string{"lab-inception", "lab-mgmt"}, nil, "OCFP_HOME="+ocfpHome)
	require.NoError(t, run.err, run.out)
	assert.Contains(t, run.out, "BLOC_SAFE_TARGET=lab-mgmt\n")
}

// An operator's exported SAFE_TARGET, known to safe or not, never hides the
// bloc's own targets, because they are listed without it.
func TestBlocSafeTargetSnippet_IgnoresSafeTargetFromTheEnvironment(t *testing.T) {
	for _, safeTarget := range []string{"ghost", "ops"} {
		t.Run(safeTarget, func(t *testing.T) {
			script := strings.Join(blocSafeTargetSnippet(""), "\n")
			run := runWithPinnedSafe(t, script, []string{"ops", "lab-inception", "lab-mgmt"}, nil, "SAFE_TARGET="+safeTarget)
			require.NoError(t, run.err, run.out)
			assert.Contains(t, run.out, "BLOC_SAFE_TARGET=lab-inception\n")
		})
	}
}

// safe being absent must not end a set -e script while the target is
// resolved; the bloc simply has no target.
func TestBlocSafeTargetSnippet_NoSafeEndsNothing(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available")
	}

	tools := t.TempDir()

	for _, tool := range []string{"grep", "sed", "printf"} {
		found, err := exec.LookPath(tool)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(found, filepath.Join(tools, tool)))
	}

	script := "set -euo pipefail\nOCFP_BLOC=lab\n" + strings.Join(blocSafeTargetSnippet(""), "\n") +
		"\nprintf 'BLOC_SAFE_TARGET=%s\\n' \"$BLOC_SAFE_TARGET\"\n"

	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Env = []string{"PATH=" + tools, "HOME=" + tools}

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "BLOC_SAFE_TARGET=\n")
}

// pmx_context reads the PVE CPI credentials through the bloc's own target
// on a fresh bastion, where nothing selects that target any more, and on an
// established one, where the operator's current target may be any vault.
func TestGeneratePMXContextScript_ReadsThroughTheBlocsTarget(t *testing.T) {
	script := NewOCFPManager("pve", &config.Config{Name: "lab", Provider: "pve"}, nil).
		GeneratePMXContextScript(context.Background())

	for name, tc := range map[string]struct {
		targets  []string
		migrated bool
		want     string
	}{
		"bootstrapping":           {targets: []string{"ops", "lab-inception"}, want: "lab-inception"},
		"bloc vault up, unmoved":  {targets: []string{"ops", "lab-inception", "lab-mgmt"}, want: "lab-inception"},
		"bloc vault up, migrated": {targets: []string{"ops", "lab-inception", "lab-mgmt"}, migrated: true, want: "lab-mgmt"},
	} {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			if tc.migrated {
				require.NoError(t, os.MkdirAll(filepath.Join(state, "ocfp", "lab"), 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(state, "ocfp", "lab", vault.MigratedMarkerName), []byte("migrated\n"), 0o600))
			}

			run := runWithPinnedSafe(t, script, tc.targets, []string{tc.want}, "XDG_STATE_HOME="+state)
			require.NoError(t, run.err, run.out)

			reads := vaultReads(run.calls)
			require.NotEmpty(t, reads)

			for _, read := range reads {
				assert.True(t, strings.HasPrefix(read, "-T "+tc.want+" "), "unpinned or misdirected: %s", read)
			}
		})
	}

	t.Run("no target of the bloc's own", func(t *testing.T) {
		run := runWithPinnedSafe(t, script, []string{"ops"}, nil)
		require.Error(t, run.err)
		assert.Contains(t, run.out, "no safe target is registered for bloc lab")
		assert.Empty(t, vaultReads(run.calls))
	})
}

// No bastion script reads a vault through safe's current target. Each read
// goes through ocfp_bloc_safe, and the vault checks ask whether the bloc's
// target is registered rather than which target is current.
func TestBastionScripts_NeverReadThroughTheCurrentTarget(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Name: "lab", Provider: "pve"}
	om := NewOCFPManager("pve", cfg, nil)
	vm := NewVerificationManager("pve", cfg)

	// safe in command position: at the start of a line, in a command
	// substitution, or after !, a pipe, && or ;.
	bare := regexp.MustCompile(`(^\s*|\$\(\s*|!\s+|\|\s*|&&\s*|;\s*)safe (get|exists|tree|paths|read|target)\b`)

	for name, script := range map[string]string{
		"pmx context":    om.GeneratePMXContextScript(context.Background()),
		"vault populate": om.GenerateVaultPopulateScript(context.Background()),
		"health check":   vm.GenerateHealthCheckScript(context.Background()),
	} {
		for line := range strings.SplitSeq(script, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}

			assert.NotRegexp(t, bare, line, "%s reads through the current target", name)
		}

		assert.Contains(t, script, "ocfp_bloc_safe() {", name)
		assert.Contains(t, script, `safe -T "$BLOC_SAFE_TARGET" "$@"`, name)
	}
}

// The scripts that resolve or select the bloc's target pass shellcheck,
// alone and joined into one provisioning script, where the helper is defined
// twice.
func TestBastionScripts_BlocSafeTargetPassesShellcheck(t *testing.T) {
	t.Parallel()

	shellcheck, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck is not available")
	}

	cfg := &config.Config{Name: "lab", Provider: "pve"}
	om := NewOCFPManager("pve", cfg, nil)
	vm := NewVerificationManager("pve", cfg)

	pmx := om.GeneratePMXContextScript(context.Background())
	populate := om.GenerateVaultPopulateScript(context.Background())
	health := vm.GenerateHealthCheckScript(context.Background())
	inception := om.GenerateVaultInceptionScript(context.Background())

	stubs := "#!/bin/bash\nset -euo pipefail\nlog_info() { :; }\nlog_success() { :; }\n" +
		"log_warning() { :; }\nlog_error() { :; }\nexport OCFP_BLOC=lab OCFP_PROVIDER=pve\n"

	for name, script := range map[string]string{
		"pmx context":     pmx,
		"vault populate":  populate,
		"health check":    health,
		"vault inception": inception,
		"all of them":     inception + "\n" + populate + "\n" + health + "\n" + pmx,
	} {
		path := filepath.Join(t.TempDir(), "script.sh")
		require.NoError(t, os.WriteFile(path, []byte(stubs+script+"\n"), 0o600))

		out, err := exec.CommandContext(t.Context(), shellcheck, "-s", "bash", "-S", "warning", "-f", "gcc", path).CombinedOutput()
		assert.NoError(t, err, "%s:\n%s", name, out)
	}
}
