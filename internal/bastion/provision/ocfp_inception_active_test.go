package provision

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSafeScript answers the three safe commands the inception gate runs.
// Like safe, it refuses to list targets when SAFE_TARGET names one it does
// not know. 'safe targets --json' prints the JSON list on stdout, indented as safe
// prints it or all on one line when a compact file sits beside the script,
// while 'safe targets' and 'safe target' print their reports on stderr, as
// safe does.
const fakeSafeScript = `#!/bin/sh
dir=$(dirname "$0")
if [ "$1" = targets ] && [ -n "${SAFE_TARGET:-}" ] && ! grep -Fx -- "$SAFE_TARGET" "$dir/targets" >/dev/null; then
  printf '!! unknown target %s\n' "$SAFE_TARGET" >&2
  exit 1
fi
if [ "$1" = targets ] && [ "${2:-}" = --json ] && [ -e "$dir/compact" ]; then
  printf '['
  sep=''
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    printf '%s{"name":"%s","url":"https://vault.example:8200"}' "$sep" "$name"
    sep=','
  done < "$dir/targets"
  printf ']\n'
  exit 0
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
if [ "$1" = targets ]; then
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    printf '  %s\thttps://vault.example:8200\n' "$name" >&2
  done < "$dir/targets"
  exit 0
fi
if [ "$1" = target ] && [ $# -eq 1 ]; then
  if [ -e "$dir/target_fails" ]; then
    printf 'Current target not found in ~/.saferc\n' >&2
    exit 1
  fi
  if [ -n "${SAFE_TARGET:-}" ]; then
    printf 'SAFE_TARGET names an unknown target\n' >&2
    exit 1
  fi
  current=$(cat "$dir/current")
  if [ -n "$current" ]; then
    printf 'Currently targeting %s at https://vault.example:8200\n' "$current" >&2
  else
    printf 'No Vault currently targeted\n' >&2
  fi
  exit 0
fi
if [ "$1" = target ] && [ $# -eq 2 ]; then
  printf '%s\n' "$2" >> "$dir/calls"
  printf '%s' "$2" > "$dir/current"
  exit 0
fi
exit 1
`

// runInceptionGate runs the inception gate against a fake safe that knows the
// given targets, with current as safe's current target, and returns what the
// gate decided.
func runInceptionGate(t *testing.T, bloc string, targets []string, current string, migrated bool) (string, string) {
	t.Helper()

	return runInceptionGateWith(t, gateSetup{bloc: bloc, targets: targets, current: current, migrated: migrated})
}

// gateSetup describes the fake safe and the environment an inception gate
// run sees.
type gateSetup struct {
	bloc    string
	targets []string
	current string
	// targetFails makes a bare 'safe target' exit 1, as it does when the
	// rc file names a current target that no longer exists.
	targetFails bool
	// noSafe leaves safe off the PATH altogether, so running it exits 127.
	noSafe bool
	// env is added to the script's environment.
	env []string
	// restore also runs the restore snippet after the gate.
	restore bool
	// restoreOnly runs the restore snippet by itself, with the helper the
	// script defines and the variables the gate would have set.
	restoreOnly bool
	// compact makes 'safe targets --json' print its list on one line.
	compact bool
	// migrated records that 'ocfp vault migrate' moved the bloc's secrets
	// into its mgmt vault.
	migrated bool
}

// gateRun is what a gate run decided and did.
type gateRun struct {
	active, target string
	// calls lists every 'safe target <name>' the script made, one name each.
	calls []string
	// log holds what the script logged, one line per message.
	log string
}

func runInceptionGateWith(t *testing.T, gs gateSetup) (string, string) {
	t.Helper()

	run := runGate(t, gs)

	return run.active, run.target
}

func runGate(t *testing.T, gs gateSetup) gateRun {
	t.Helper()

	bloc, targets, current := gs.bloc, gs.targets, gs.current

	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available")
	}

	bin := t.TempDir()
	if !gs.noSafe {
		require.NoError(t, os.WriteFile(filepath.Join(bin, "safe"), []byte(fakeSafeScript), 0o700)) // #nosec G306 -- the fake safe must be executable
	}

	require.NoError(t, os.WriteFile(filepath.Join(bin, "targets"), []byte(strings.Join(targets, "\n")+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "current"), []byte(current), 0o600))

	if gs.targetFails {
		require.NoError(t, os.WriteFile(filepath.Join(bin, "target_fails"), nil, 0o600))
	}

	if gs.compact {
		require.NoError(t, os.WriteFile(filepath.Join(bin, "compact"), nil, 0o600))
	}

	if gs.migrated {
		state := filepath.Join(bin, ".local", "state", "ocfp", bloc)
		require.NoError(t, os.MkdirAll(state, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(state, vault.MigratedMarkerName), []byte("migrated\n"), 0o600))
	}

	om := NewOCFPManager("pve", nil, nil)
	script := strings.Join([]string{
		"set -euo pipefail",
		`log_info() { printf 'INFO %s\n' "$*" >&2; }`,
		`log_success() { printf 'OK %s\n' "$*" >&2; }`,
		`log_warning() { printf 'WARN %s\n' "$*" >&2; }`,
		"OCFP_BLOC=" + shellSingleQuote(bloc),
		strings.Join(om.currentSafeTargetSnippet(), "\n"),
		strings.Join(om.inceptionActiveSnippet(), "\n"),
	}, "\n")
	if gs.restoreOnly {
		script = strings.Join([]string{
			"set -euo pipefail",
			`log_info() { printf 'INFO %s\n' "$*" >&2; }`,
			`log_success() { printf 'OK %s\n' "$*" >&2; }`,
			`log_warning() { printf 'WARN %s\n' "$*" >&2; }`,
			strings.Join(om.currentSafeTargetSnippet(), "\n"),
			"BLOC_VAULT_TARGET=" + shellSingleQuote(bloc+"-mgmt"),
			"BLOC_INCEPTION_TARGET=" + shellSingleQuote(bloc+"-inception"),
			"INCEPTION_ACTIVE=no",
			`INCEPTION_TARGET=""`,
		}, "\n")
		gs.restore = true
	}

	if gs.restore {
		script += "\n" + strings.Join(om.restoreBlocVaultTargetSnippet(), "\n")
	}

	script += "\n" + `printf '%s %s\n' "$INCEPTION_ACTIVE" "$INCEPTION_TARGET"`

	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	path := bin + string(os.PathListSeparator) + os.Getenv("PATH")

	if gs.noSafe {
		// Only the tools the snippets use, so a real safe on this machine
		// can't be found.
		tools := t.TempDir()

		for _, tool := range []string{"env", "grep", "sed", "head", "dirname", "cat"} {
			found, err := exec.LookPath(tool)
			require.NoError(t, err)
			require.NoError(t, os.Symlink(found, filepath.Join(tools, tool)))
		}

		path = tools
	}

	cmd.Env = []string{"PATH=" + path, "HOME=" + bin}
	cmd.Env = append(cmd.Env, gs.env...)

	var logged strings.Builder

	cmd.Stderr = &logged

	out, err := cmd.Output()
	require.NoError(t, err, string(out)+logged.String())

	active, target, _ := strings.Cut(strings.TrimSpace(string(out)), " ")

	var calls []string

	if raw, err := os.ReadFile(filepath.Join(bin, "calls")); err == nil {
		calls = strings.Fields(string(raw))
	}

	return gateRun{active: active, target: target, calls: calls, log: logged.String()}
}

// The gate keys off the bloc's own targets rather than safe's current one.
// A bloc that is still being bootstrapped keeps its inception target until
// teardown, whichever target an operator or a sibling made current, and a
// bloc whose own vault has a target is never pointed back at inception.
func TestInceptionActiveSnippet_KeysOffTheBlocTargets(t *testing.T) {
	const bloc = "ocfp-lab-example"

	for name, tc := range map[string]struct {
		bloc       string
		targets    []string
		current    string
		migrated   bool
		wantActive string
		wantTarget string
	}{
		"bootstrapping, another bloc's target current": {
			bloc: bloc, targets: []string{"ops", bloc + "-inception"}, current: "ops",
			wantActive: "yes", wantTarget: bloc + "-inception",
		},
		"bootstrapping, no target current": {
			bloc: bloc, targets: []string{bloc + "-inception"},
			wantActive: "yes", wantTarget: bloc + "-inception",
		},
		"bootstrapping, inception current": {
			bloc: bloc, targets: []string{bloc + "-inception"}, current: bloc + "-inception",
			wantActive: "yes", wantTarget: bloc + "-inception",
		},
		"bloc vault up, secrets not migrated": {
			bloc: bloc, targets: []string{bloc + "-inception", bloc + "-mgmt"}, current: bloc + "-mgmt",
			wantActive: "yes", wantTarget: bloc + "-inception",
		},
		"bloc vault up and migrated, inception still current": {
			bloc: bloc, targets: []string{bloc + "-inception", bloc + "-mgmt"}, current: bloc + "-inception", migrated: true,
			wantActive: "no",
		},
		"bloc vault up, inception target gone": {
			bloc: bloc, targets: []string{bloc + "-mgmt"},
			wantActive: "no",
		},
		"only a sibling's inception target, and it is current": {
			bloc: bloc, targets: []string{bloc + "2-inception"}, current: bloc + "2-inception",
			wantActive: "no",
		},
		"only a sibling's mgmt target, and it contains this bloc's": {
			bloc: "lab", targets: []string{"biglab-mgmt", "lab-inception"}, current: "biglab-mgmt",
			wantActive: "yes", wantTarget: "lab-inception",
		},
		"regex characters in the name do not match another target": {
			bloc: "lab.east", targets: []string{"lab-east-mgmt", "lab.east-inception"},
			wantActive: "yes", wantTarget: "lab.east-inception",
		},
		"a star in the name does not match another target": {
			bloc: "lab*", targets: []string{"lab-mgmt", "lab*-inception"},
			wantActive: "yes", wantTarget: "lab*-inception",
		},
		"regex characters in the name do not find a sibling's inception target": {
			bloc: "lab.east", targets: []string{"lab-east-inception"},
			wantActive: "no",
		},
		"a migrated bloc vault target with the exact dotted name wins": {
			bloc: "lab.east", targets: []string{"lab.east-inception", "lab.east-mgmt"}, migrated: true,
			wantActive: "no",
		},
		"no inception target": {
			bloc: bloc, targets: []string{"ops"}, current: "ops",
			wantActive: "no",
		},
		"no bloc named, the shared inception target current": {
			targets: []string{"inception"}, current: "inception",
			wantActive: "yes", wantTarget: "inception",
		},
	} {
		t.Run(name, func(t *testing.T) {
			active, target := runInceptionGate(t, tc.bloc, tc.targets, tc.current, tc.migrated)
			assert.Equal(t, tc.wantActive, active)
			assert.Equal(t, tc.wantTarget, target)
		})
	}
}

// safe's JSON layout is not part of its contract, so the gate finds a bloc's
// targets by their whole names whether the list is indented or on one line.
func TestInceptionActiveSnippet_ReadsCompactTargetJSON(t *testing.T) {
	const bloc = "ocfp-lab-example"

	for name, tc := range map[string]struct {
		bloc       string
		targets    []string
		migrated   bool
		wantActive string
		wantTarget string
	}{
		"bootstrapping": {
			bloc: bloc, targets: []string{"ops", bloc + "-inception"},
			wantActive: "yes", wantTarget: bloc + "-inception",
		},
		"bloc vault up, not migrated": {
			bloc: bloc, targets: []string{bloc + "-inception", bloc + "-mgmt"},
			wantActive: "yes", wantTarget: bloc + "-inception",
		},
		"bloc vault up and migrated": {
			bloc: bloc, targets: []string{bloc + "-inception", bloc + "-mgmt"}, migrated: true,
			wantActive: "no",
		},
		"a sibling's target that contains this bloc's name": {
			bloc: "lab", targets: []string{"biglab-mgmt", "lab-inception"},
			wantActive: "yes", wantTarget: "lab-inception",
		},
		"no targets at all": {
			bloc: bloc, wantActive: "no",
		},
	} {
		t.Run(name, func(t *testing.T) {
			active, target := runInceptionGateWith(t, gateSetup{
				bloc: tc.bloc, targets: tc.targets, compact: true, migrated: tc.migrated,
			})
			assert.Equal(t, tc.wantActive, active)
			assert.Equal(t, tc.wantTarget, target)
		})
	}
}

// 'safe target' with no arguments exits non-zero when the rc file names a
// current target that no longer exists, when SAFE_TARGET names a target safe
// doesn't know, and when safe isn't installed. None of those may end the
// phase, which runs under set -e, before it has said anything.
func TestInceptionActiveSnippet_ASafeTargetFailureEndsNothing(t *testing.T) {
	const bloc = "ocfp-lab-example"

	t.Run("the bloc's targets still decide", func(t *testing.T) {
		active, target := runInceptionGateWith(t, gateSetup{
			bloc: bloc, targets: []string{bloc + "-inception"}, current: "ops", targetFails: true,
		})
		assert.Equal(t, "yes", active)
		assert.Equal(t, bloc+"-inception", target)
	})

	t.Run("a migrated bloc vault target still wins", func(t *testing.T) {
		active, _ := runInceptionGateWith(t, gateSetup{
			bloc: bloc, targets: []string{bloc + "-inception", bloc + "-mgmt"}, targetFails: true, migrated: true,
		})
		assert.Equal(t, "no", active)
	})

	t.Run("no bloc named, a failing target means no inception vault", func(t *testing.T) {
		active, target := runInceptionGateWith(t, gateSetup{
			targets: []string{"inception"}, current: "inception", targetFails: true,
		})
		assert.Equal(t, "no", active)
		assert.Empty(t, target)
	})

	t.Run("safe isn't installed, and a named bloc has no inception vault", func(t *testing.T) {
		run := runGate(t, gateSetup{bloc: bloc, noSafe: true, restore: true})
		assert.Equal(t, "no", run.active)
		assert.Empty(t, run.target)
		assert.Empty(t, run.calls)
	})

	t.Run("safe isn't installed, and no bloc is named", func(t *testing.T) {
		run := runGate(t, gateSetup{noSafe: true})
		assert.Equal(t, "no", run.active)
		assert.Empty(t, run.target)
	})

	t.Run("a named bloc, SAFE_TARGET naming an unknown target is ignored", func(t *testing.T) {
		active, target := runInceptionGateWith(t, gateSetup{
			bloc: bloc, targets: []string{"ops", bloc + "-inception"}, current: "ops", env: []string{"SAFE_TARGET=ghost"},
		})
		assert.Equal(t, "yes", active)
		assert.Equal(t, bloc+"-inception", target)

		active, _ = runInceptionGateWith(t, gateSetup{
			bloc: bloc, targets: []string{bloc + "-inception", bloc + "-mgmt"}, env: []string{"SAFE_TARGET=ghost"},
			migrated: true,
		})
		assert.Equal(t, "no", active, "the migrated bloc vault's target still wins")
	})

	t.Run("no bloc named, SAFE_TARGET naming an unknown target is ignored", func(t *testing.T) {
		active, target := runInceptionGateWith(t, gateSetup{
			targets: []string{"inception"}, current: "inception", env: []string{"SAFE_TARGET=ghost"},
		})
		assert.Equal(t, "yes", active)
		assert.Equal(t, "inception", target)
	})
}

// Init selects the bloc vault's target only when safe has no current target
// at all. A target the operator chose stays current, whether it is another
// bloc's, one whose name merely contains the bloc vault's, or the bloc
// vault's own.
func TestRestoreBlocVaultTargetSnippet_SelectsOnlyWhenNothingIsCurrent(t *testing.T) {
	for name, tc := range map[string]struct {
		bloc, current string
		targets       []string
		wantCalls     []string
	}{
		"no target is current, so the bloc vault's is selected": {
			bloc: "lab", targets: []string{"lab-mgmt"},
			wantCalls: []string{"lab-mgmt"},
		},
		"another target the operator chose stays": {
			bloc: "lab", current: "ops", targets: []string{"ops", "lab-mgmt"},
		},
		"a sibling's target that contains the name stays": {
			bloc: "lab", current: "biglab-mgmt", targets: []string{"biglab-mgmt", "lab-mgmt"},
		},
		"the bloc vault's own target, already current, stays": {
			bloc: "lab", current: "lab-mgmt", targets: []string{"lab-mgmt"},
		},
		"the bloc vault is not up, so nothing is selected": {
			bloc: "lab", targets: []string{"lab-inception"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := runGate(t, gateSetup{bloc: tc.bloc, targets: tc.targets, current: tc.current, restore: true})
			assert.Equal(t, tc.wantCalls, run.calls)
		})
	}
}

// An older ocfp always made the bloc's inception target current. Once the
// bloc vault is authoritative, a current target that is exactly the bloc's
// inception target would keep genesis and bare safe reads on a vault that no
// longer holds the truth, so it moves to the bloc vault's target. Every other
// current target stays, a sibling's inception target included, and nothing
// moves while the bloc vault has no target.
func TestRestoreBlocVaultTargetSnippet_MovesOffTheBlocsOwnInceptionTarget(t *testing.T) {
	for name, tc := range map[string]struct {
		current   string
		targets   []string
		migrated  bool
		wantCalls []string
	}{
		"the migrated bloc's inception target moves to the bloc vault's": {
			current: "lab-inception", targets: []string{"ops", "lab-inception", "lab-mgmt"}, migrated: true,
			wantCalls: []string{"lab-mgmt"},
		},
		"a sibling's inception target stays": {
			current: "biglab-inception", targets: []string{"biglab-inception", "lab-inception", "lab-mgmt"}, migrated: true,
		},
		"a target whose name only starts with it stays": {
			current: "lab-inception-local", targets: []string{"lab-inception-local", "lab-mgmt"},
		},
		"the operator's own target stays": {
			current: "ops", targets: []string{"ops", "lab-inception", "lab-mgmt"}, migrated: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := runGate(t, gateSetup{bloc: "lab", targets: tc.targets, current: tc.current, restore: true, migrated: tc.migrated})
			assert.Equal(t, tc.wantCalls, run.calls)

			alone := runGate(t, gateSetup{bloc: "lab", targets: tc.targets, current: tc.current, restoreOnly: true})
			assert.Equal(t, tc.wantCalls, alone.calls, "run without the gate")
		})
	}

	// The bloc vault's target exists from its deploy on, but the inception
	// vault still holds the bloc's secrets until the migration is recorded,
	// so its target stays current.
	t.Run("an unmigrated bloc's inception target stays", func(t *testing.T) {
		run := runGate(t, gateSetup{
			bloc: "lab", targets: []string{"ops", "lab-inception", "lab-mgmt"}, current: "lab-inception", restore: true,
		})
		assert.Empty(t, run.calls)
		assert.Equal(t, "yes", run.active)
		assert.Equal(t, "lab-inception", run.target)
	})

	t.Run("nothing moves while the bloc vault has no target", func(t *testing.T) {
		run := runGate(t, gateSetup{bloc: "lab", targets: []string{"lab-inception"}, current: "lab-inception", restoreOnly: true})
		assert.Empty(t, run.calls)
	})
}

// With neither of the bloc's targets registered, nothing is selected, even
// when no target is current, since there is no bloc vault to select.
func TestRestoreBlocVaultTargetSnippet_SelectsNothingWithoutTheBlocVaultsTarget(t *testing.T) {
	run := runGate(t, gateSetup{bloc: "lab", targets: []string{"ops"}, restoreOnly: true})
	assert.Empty(t, run.calls)

	run = runGate(t, gateSetup{bloc: "lab", targets: []string{"ops"}, restore: true})
	assert.Empty(t, run.calls)
}

// When the restore leaves the current target alone, its log says why: it
// names the target that is current, or says that safe could not tell, and
// how safe failed, rather than claim a target is current.
func TestRestoreBlocVaultTargetSnippet_SaysWhyItSelectsNothing(t *testing.T) {
	run := runGate(t, gateSetup{bloc: "lab", targets: []string{"ops", "lab-mgmt"}, current: "ops", restoreOnly: true})
	assert.Empty(t, run.calls)
	assert.Contains(t, run.log, "INFO safe's current target is ops; leaving it as it is")

	run = runGate(t, gateSetup{bloc: "lab", targets: []string{"lab-mgmt"}, targetFails: true, restoreOnly: true})
	assert.Empty(t, run.calls)
	assert.Contains(t, run.log, "WARN Could not tell which safe target is current (Current target not found in ~/.saferc)")
	assert.NotContains(t, run.log, "already has a current target")

	run = runGate(t, gateSetup{bloc: "lab", targets: []string{"ops"}, restoreOnly: true})
	assert.Contains(t, run.log, "INFO safe has no target lab-mgmt for the bloc vault yet; selecting nothing")
	assert.NotContains(t, run.log, "WARN")
}

// The restore snippet is emitted next to the gate today, but it must not
// rely on anything the gate defined. Run on its own, with only the variables
// the gate would have set, it still selects only when nothing is current.
// When safe can't say what is current, it leaves the target alone rather
// than guess, and the script carries on.
func TestRestoreBlocVaultTargetSnippet_StandsAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		current   string
		wantCalls []string
	}{
		"already current":        {current: "lab-mgmt"},
		"a sibling's is current": {current: "biglab-mgmt"},
		"none is current":        {wantCalls: []string{"lab-mgmt"}},
	} {
		t.Run(name, func(t *testing.T) {
			run := runGate(t, gateSetup{
				bloc: "lab", targets: []string{"lab-mgmt", "biglab-mgmt"}, current: tc.current, restoreOnly: true,
			})
			assert.Equal(t, tc.wantCalls, run.calls)
		})
	}

	t.Run("a failing safe target selects nothing and ends nothing", func(t *testing.T) {
		run := runGate(t, gateSetup{bloc: "lab", targets: []string{"lab-mgmt"}, targetFails: true, restoreOnly: true})
		assert.Empty(t, run.calls)
	})

	t.Run("SAFE_TARGET does not hide the operator's current target", func(t *testing.T) {
		run := runGate(t, gateSetup{
			bloc: "lab", targets: []string{"lab-mgmt", "ops"}, current: "ops", restoreOnly: true,
			env: []string{"SAFE_TARGET=lab-mgmt"},
		})
		assert.Empty(t, run.calls)
	})
}

// Either choice could point the deployments at the wrong vault, so the gate
// ends the phase when the bloc's record cannot be read.
func TestInceptionGate_EndsThePhaseOnARecordItCannotRead(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available")
	}

	for name, fault := range markerFaults() {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			fault(t, state)

			om := NewOCFPManager("pve", nil, nil)
			script := strings.Join([]string{
				"set -euo pipefail",
				`log_info() { :; }`,
				`log_error() { printf 'ERROR %s\n' "$*"; }`,
				"OCFP_BLOC=lab",
				strings.Join(om.inceptionActiveSnippet(), "\n"),
				"printf 'went on\\n'",
			}, "\n")

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + state, "XDG_STATE_HOME=" + state}

			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			assert.Contains(t, string(out), "ERROR the vault-migrated marker cannot be read: "+state)
			assert.NotContains(t, string(out), "went on")
		})
	}
}
