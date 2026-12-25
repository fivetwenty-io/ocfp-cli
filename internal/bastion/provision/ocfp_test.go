package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runVaultInception runs the vault inception block against a fake ocfp that
// records its arguments and exits with exitCode. tmux, vault, and safe are
// shell functions that report a running, targeted inception vault, so no real
// binary is ever run, and a script that trusts them over ocfp is caught.
func runVaultInception(t *testing.T, exitCode int, errexit bool) (string, string, error) {
	t.Helper()

	run := runVaultInceptionWith(t, vaultInceptionSetup{
		exitCode: exitCode, errexit: errexit,
		gate: gateSetup{targets: []string{"ocfp-lab-inception"}, current: "ocfp-lab-inception"},
	})

	return run.out, run.args, run.err
}

// vaultInceptionSetup describes one run of the bastion's vault inception
// step: how the fake ocfp exits, whether errexit is on, and the fake safe
// binary's targets, current target, failure mode, and extra environment.
type vaultInceptionSetup struct {
	exitCode int
	errexit  bool
	gate     gateSetup
}

// vaultInceptionRun is what one run printed, the arguments ocfp got, the
// targets the script selected, and how it exited.
type vaultInceptionRun struct {
	out, args string
	calls     []string
	err       error
}

// runVaultInceptionWith runs the vault inception step with a fake ocfp, the
// shell functions runVaultInception describes, and fakeSafeScript as the safe
// binary the script runs through env. HOME and PATH point at temp
// directories, so no real safe or ~/.saferc is ever reached.
func runVaultInceptionWith(t *testing.T, vs vaultInceptionSetup) vaultInceptionRun {
	t.Helper()

	exitCode, errexit := vs.exitCode, vs.errexit

	dir := t.TempDir()
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "safe"), []byte(fakeSafeScript), 0o700)) // #nosec G306 -- the fake safe must be executable
	require.NoError(t, os.WriteFile(filepath.Join(bin, "targets"), []byte(strings.Join(vs.gate.targets, "\n")+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "current"), []byte(vs.gate.current), 0o600))

	if vs.gate.targetFails {
		require.NoError(t, os.WriteFile(filepath.Join(bin, "target_fails"), nil, 0o600))
	}

	argsFile := filepath.Join(dir, "ocfp-args.log")
	ocfp := filepath.Join(dir, "ocfp")
	fake := fmt.Sprintf("#!/bin/bash\necho \"$*\" >> %s\nexit %d\n", shellSingleQuote(argsFile), exitCode)
	writeFakeExecutableFile(t, ocfp, fake)

	om := NewOCFPManager("pve", &config.Config{Name: "ocfp-lab"}, nil)

	header := []string{"set -uo pipefail"}
	if errexit {
		header = []string{"set -euo pipefail"}
	}

	script := strings.Join(append(header,
		`log_info() { echo "INFO: $*"; }`,
		`log_success() { echo "OK: $*"; }`,
		`log_error() { echo "ERROR: $*"; }`,
		`log_warning() { echo "WARN: $*"; }`,
		`tmux() { return 0; }`,
		`vault() { return 0; }`,
		`safe() { echo "ocfp-lab-inception (http://127.0.0.1:18234)"; }`,
		"OCFP_CLI_PATH="+shellSingleQuote(ocfp),
		"OCFP_BLOC=ocfp-lab",
		strings.Join(om.generateVaultInceptionExecution(), "\n"),
		`echo "EXPORTED_VAULT_ADDR=$(printenv VAULT_ADDR)"`,
	), "\n")

	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Env = append([]string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir}, vs.gate.env...)

	out, err := cmd.CombinedOutput()

	args, readErr := os.ReadFile(argsFile)
	if !errors.Is(readErr, os.ErrNotExist) {
		require.NoError(t, readErr)
	}

	var calls []string

	if raw, readErr := os.ReadFile(filepath.Join(bin, "calls")); readErr == nil {
		calls = strings.Fields(string(raw))
	}

	return vaultInceptionRun{out: string(out), args: string(args), calls: calls, err: err}
}

// A fresh bastion has no current safe target, and ocfp registers the bloc's
// inception target without selecting it. So once vault inception succeeds,
// the step selects that target when safe has no current target at all, and
// bare safe commands reach the bloc's vault through bootstrap. A target the
// operator chose stays current, and when safe cannot say what is current,
// or the bloc's target is missing, nothing is selected.
func TestVaultInceptionScript_SelectsTheInceptionTargetOnlyWhenNothingIsCurrent(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		gate      gateSetup
		wantCalls []string
		wantLog   string
	}{
		"a fresh bastion": {
			gate: gateSetup{targets: []string{"ocfp-lab-inception"}}, wantCalls: []string{"ocfp-lab-inception"},
			wantLog: "selected ocfp-lab-inception",
		},
		"SAFE_TARGET exported on a fresh bastion": {
			gate:      gateSetup{targets: []string{"ocfp-lab-inception"}, env: []string{"SAFE_TARGET=ghost"}},
			wantCalls: []string{"ocfp-lab-inception"},
		},
		"the operator's target": {
			gate: gateSetup{targets: []string{"ops", "ocfp-lab-inception"}, current: "ops"},
		},
		"the bloc vault's target": {
			gate: gateSetup{targets: []string{"ocfp-lab-inception", "ocfp-lab-mgmt"}, current: "ocfp-lab-mgmt"},
		},
		"safe cannot say what is current": {
			gate: gateSetup{targets: []string{"ocfp-lab-inception"}, targetFails: true},
		},
		"the bloc's target is missing": {
			gate: gateSetup{targets: []string{"ops"}}, wantLog: "WARN: safe has no target ocfp-lab-inception",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			run := runVaultInceptionWith(t, vaultInceptionSetup{errexit: true, gate: tc.gate})
			require.NoError(t, run.err, run.out)
			assert.Equal(t, tc.wantCalls, run.calls, run.out)
			assert.Contains(t, run.out, tc.wantLog)
		})
	}

	t.Run("a failed inception selects nothing", func(t *testing.T) {
		t.Parallel()

		run := runVaultInceptionWith(t, vaultInceptionSetup{exitCode: 3, errexit: true, gate: gateSetup{targets: []string{"ocfp-lab-inception"}}})
		require.Error(t, run.err)
		assert.Empty(t, run.calls)
	})
}

// ocfp decides whether a running inception vault is healthy and its keys are
// saved, and recovers or fails when they are not. A script that skipped ocfp
// because tmux, vault, and safe looked fine would hide a vault whose keys
// were never saved, so ocfp must run every time.
func TestVaultInceptionScript_AlwaysRunsOCFP(t *testing.T) {
	t.Parallel()

	out, args, err := runVaultInception(t, 0, true)
	require.NoError(t, err, out)

	assert.Equal(t, "vault inception --bloc ocfp-lab\n", args, "ocfp must run even when a vault looks healthy")
	assert.NotContains(t, out, "skipping")
	assert.Contains(t, out, "EXPORTED_VAULT_ADDR=http://127.0.0.1:")
}

// A failed ocfp must fail the script. A safe target that merely names an
// inception vault says nothing about whether that vault's keys are saved.
func TestVaultInceptionScript_NeverSwallowsAFailure(t *testing.T) {
	t.Parallel()

	for _, errexit := range []bool{true, false} {
		t.Run(fmt.Sprintf("errexit=%t", errexit), func(t *testing.T) {
			t.Parallel()

			out, args, err := runVaultInception(t, 3, errexit)

			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, out)
			assert.Equal(t, 3, exitErr.ExitCode(), out)
			assert.Equal(t, "vault inception --bloc ocfp-lab\n", args)
			assert.NotContains(t, out, "already configured")
			assert.NotContains(t, out, "EXPORTED_VAULT_ADDR")
		})
	}
}

// repoInitScriptLines splits a script into lines and returns a lookup that
// gives the 1-based number of the first executable (non-comment, non-blank)
// line containing substr, or -1. Comments describe the commands they sit
// next to and would otherwise produce false matches.
func repoInitScriptLines(script string) ([]string, func(string) int) {
	lines := strings.Split(script, "\n")

	isComment := func(line string) bool {
		trimmed := strings.TrimSpace(line)

		return trimmed == "" || strings.HasPrefix(trimmed, "#")
	}

	lineOf := func(substr string) int {
		for i, line := range lines {
			if !isComment(line) && strings.Contains(line, substr) {
				return i + 1
			}
		}

		return -1
	}

	return lines, lineOf
}

// TestGenerateOCFPConfigureScript_ContainsRepoInit verifies the configure
// script runs genesis repo-init once per dev-mode deployment directory, links
// the staged kit with -l, defers vault, and passes the bare kit name so the
// repo's deployment_type follows from it.
func TestGenerateOCFPConfigureScript_ContainsRepoInit(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Name: "ocfp-aws-us-east-1",
	}
	om := NewOCFPManager("aws", cfg, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	requiredSubstrings := []string{
		`for deployment in "${DEV_DEPLOYMENTS[@]}"; do`,
		`genesis repo-init -l "${KIT_DIR}" --skip-vault --no-commit "${deployment}"`,
		`DEV_DEPLOYMENTS=("bosh" "openbao" "concourse" "cf"`,
	}

	for _, s := range requiredSubstrings {
		if !strings.Contains(script, s) {
			t.Errorf("expected configure script to contain %q\nscript:\n%s", s, script)
		}
	}
}

// TestGenerateOCFPConfigureScript_RepoInitRejectedFlagsAbsent verifies the
// repo-init invocation carries none of the flags that the maintained genesis
// rejects or that would destroy operator data: --ci-provider is unknown,
// -d/--directory must be a bare name, and -f/--force deletes the target.
// Nothing may name mgmt or ocf directories as repo roots either.
func TestGenerateOCFPConfigureScript_RepoInitRejectedFlagsAbsent(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Name: "ocfp-aws-us-east-1",
	}
	om := NewOCFPManager("aws", cfg, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	_, lineOf := repoInitScriptLines(script)

	for _, forbidden := range []string{"--ci-provider", "--directory", "--force", `/mgmt"`, `/ocf"`} {
		if line := lineOf(forbidden); line != -1 {
			t.Errorf("configure script line %d still uses %q\nscript:\n%s", line, forbidden, script)
		}
	}

	lines, _ := repoInitScriptLines(script)
	for i, line := range lines {
		if !strings.Contains(line, "genesis repo-init") || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}

		for _, short := range []string{" -f ", " -d ", " -f\\", " -d\\"} {
			if strings.Contains(line, short) {
				t.Errorf("repo-init line %d carries %q: %s", i+1, strings.TrimSpace(short), line)
			}
		}
	}
}

// TestGenerateOCFPConfigureScript_RepoInitStagesAndMoves verifies the
// staging sequence: repo-init runs inside a mktemp directory, only .genesis
// is moved into the deployment directory, the dev symlink is created only
// when none exists, and the staging directory is removed.
func TestGenerateOCFPConfigureScript_RepoInitStagesAndMoves(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Name: "ocfp-aws-us-east-1",
	}
	om := NewOCFPManager("aws", cfg, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	_, lineOf := repoInitScriptLines(script)

	ordered := []string{
		`STAGE_DIR=$(mktemp -d)`,
		`cd "${STAGE_DIR}" && GIT_AUTHOR_NAME="${REPO_INIT_GIT_NAME}" GIT_AUTHOR_EMAIL="${REPO_INIT_GIT_EMAIL}" genesis repo-init`,
		`if [ ! -f "${STAGE_DIR}/${deployment}/.genesis/config" ]`,
		`mkdir -p "${DEPLOY_PATH}"`,
		`mv "${STAGE_DIR}/${deployment}/.genesis" "${DEPLOY_PATH}/.genesis"`,
		`if [ ! -e "${DEPLOY_PATH}/dev" ]`,
		`ln -s "${KIT_DIR}" "${DEPLOY_PATH}/dev"`,
	}

	previous := 0

	for _, step := range ordered {
		line := lineOf(step)
		if line == -1 {
			t.Fatalf("configure script missing executable %q\nscript:\n%s", step, script)
		}

		if line <= previous {
			t.Errorf("%q (line %d) must follow the previous step (line %d)", step, line, previous)
		}

		previous = line
	}

	// The failure branch removes the staging directory before exiting, so
	// the cleanup that matters is the last one, and it must follow the move.
	if last := strings.LastIndex(script, `rm -rf "${STAGE_DIR}"`); last < strings.Index(script, `mv "${STAGE_DIR}/${deployment}/.genesis"`) {
		t.Errorf("staging directory is removed before .genesis is moved out of it\nscript:\n%s", script)
	}
}

// TestGenerateOCFPConfigureScript_RepoInitSkipsAndFails verifies the loop
// skips a directory that already has .genesis/config, skips a deployment whose
// kit is not staged, and turns a failed repo-init into a phase failure rather
// than a warning.
func TestGenerateOCFPConfigureScript_RepoInitSkipsAndFails(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Name: "ocfp-aws-us-east-1",
	}
	om := NewOCFPManager("aws", cfg, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	lines, lineOf := repoInitScriptLines(script)

	for _, guard := range []string{
		`if [ -f "${DEPLOY_PATH}/.genesis/config" ]; then`,
		`if [ ! -d "${KIT_DIR}" ]; then`,
	} {
		if lineOf(guard) == -1 {
			t.Errorf("configure script missing guard %q\nscript:\n%s", guard, script)
		}
	}

	failLine := lineOf(`log_error "genesis repo-init failed for ${deployment}"`)
	if failLine == -1 {
		t.Fatalf("configure script does not log_error on repo-init failure\nscript:\n%s", script)
	}

	exitSeen := false

	for _, line := range lines[failLine : failLine+3] {
		if strings.TrimSpace(line) == "exit 1" {
			exitSeen = true
		}
	}

	if !exitSeen {
		t.Errorf("repo-init failure must exit non-zero within the lines after the log_error\nscript:\n%s", script)
	}

	for i, line := range lines {
		if strings.Contains(line, "log_warning") && strings.Contains(line, "repo-init") {
			t.Errorf("line %d downgrades a repo-init failure to a warning: %s", i+1, line)
		}
	}
}

// TestGenerateOCFPConfigureScript_GenesisCallSequence generates the configure
// and secrets-provider scripts together and asserts the genesis call order by
// executable line: repo-init before genesis embed, bosh ahead of cf in the
// deployment list, and no `genesis init` (the v3.1 command) anywhere.
func TestGenerateOCFPConfigureScript_GenesisCallSequence(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Name: "ocfp-aws-us-east-1",
	}
	om := NewOCFPManager("aws", cfg, nil)

	configureScript := om.GenerateOCFPConfigureScript(context.Background())
	secretsScript := om.GenerateGenesisSecretsProvidersScript(context.Background())
	combined := configureScript + "\n" + secretsScript

	lines, lineOf := repoInitScriptLines(combined)

	repoInitLine := lineOf("genesis repo-init")
	if repoInitLine == -1 {
		t.Fatal("combined script missing executable 'genesis repo-init'")
	}

	embedLine := lineOf("genesis embed")
	if embedLine == -1 {
		t.Fatal("combined script missing executable 'genesis embed'")
	}

	if repoInitLine >= embedLine {
		t.Errorf("genesis repo-init (line %d) must appear before genesis embed (line %d)", repoInitLine, embedLine)
	}

	devLine := lineOf("DEV_DEPLOYMENTS=(")
	if devLine == -1 {
		t.Fatal("combined script missing DEV_DEPLOYMENTS array")
	}

	devList := lines[devLine-1]
	if strings.Index(devList, `"bosh"`) > strings.Index(devList, `"cf"`) {
		t.Errorf("bosh must be initialized before cf: %s", devList)
	}

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		if strings.Contains(line, "genesis init") && !strings.Contains(line, "genesis repo-init") {
			t.Errorf("line %d contains deprecated 'genesis init' command (old v3.1): %q", i+1, line)
		}
	}
}

// --- A4: defaultDeploymentNames conditionalization ---

func TestDefaultDeploymentNamesFor_OpenbaoDefault(t *testing.T) {
	t.Parallel()

	names := defaultDeploymentNamesFor("openbao")

	for _, n := range names {
		if n == "vault" {
			t.Error("defaultDeploymentNamesFor(openbao) must not contain 'vault'")
		}
	}

	found := false

	for _, n := range names {
		if n == "openbao" {
			found = true

			break
		}
	}

	if !found {
		t.Error("defaultDeploymentNamesFor(openbao) must contain 'openbao'")
	}
}

func TestDefaultDeploymentNamesFor_VaultOptIn(t *testing.T) {
	t.Parallel()

	names := defaultDeploymentNamesFor("vault")

	for _, n := range names {
		if n == "openbao" {
			t.Error("defaultDeploymentNamesFor(vault) must not contain 'openbao'")
		}
	}

	found := false

	for _, n := range names {
		if n == "vault" {
			found = true

			break
		}
	}

	if !found {
		t.Error("defaultDeploymentNamesFor(vault) must contain 'vault'")
	}
}

func TestGenerateOCFPConfigureScript_OpenbaoDefault(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Name: "test-bloc"}
	om := NewOCFPManager("aws", cfg, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	if strings.Contains(script, `"vault"`) {
		t.Error("configure script with default backend must not contain deployment name 'vault'")
	}

	if !strings.Contains(script, `"openbao"`) {
		t.Error("configure script with default backend must contain deployment name 'openbao'")
	}
}

func TestGenerateOCFPConfigureScript_VaultOptIn(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Name: "test-bloc", SecretsBackend: "vault"}
	om := NewOCFPManager("aws", cfg, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	if !strings.Contains(script, `"vault"`) {
		t.Error("configure script with vault backend must contain deployment name 'vault'")
	}

	if strings.Contains(script, `"openbao"`) {
		t.Error("configure script with vault backend must not contain deployment name 'openbao'")
	}
}

// --- A6: tool verification script required tools ---

// vault and ruby are required regardless of the secrets backend: the
// inception vault runs on the vault binary, and `bosh create-env` renders
// CPI job ERB templates with ruby.
func TestGenerateOCFPToolVerificationScript_AlwaysChecksVaultBaoRuby(t *testing.T) {
	t.Parallel()

	for _, backend := range []string{"", "openbao", "vault"} {
		backend := backend
		t.Run("backend="+backend, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{Name: "test-bloc", SecretsBackend: backend}
			om := NewOCFPManager("aws", cfg, nil)
			script := om.GenerateOCFPToolVerificationScript(context.Background())

			for _, tool := range []string{"vault", "bao", "ruby"} {
				if !strings.Contains(script, "command -v "+tool) {
					t.Errorf("tool verification must always check for %q", tool)
				}
			}
		})
	}
}

// TestBastionInceptionPort_StartAndConsumersAgree pins the coupling that broke:
// for a given bloc, the port the bastion vault is started on and the port baked
// into the .genesis/config secrets_provider rewrite must be the same value.
// Independent literals let them drift silently, and the drift only surfaces
// several phases later as a Genesis secrets failure, far from its cause.
func TestBastionInceptionPort_StartAndConsumersAgree(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		blocName     string
		configPort   int
		expectedPort int
	}{
		{
			// Derived: no config pin, so both sides must land on the port the
			// bastion's own ocfp will derive from the bloc name.
			name:         "derived port",
			blocName:     "ocfp-lab-drhu",
			configPort:   0,
			expectedPort: config.DeterministicInceptionVaultPort("ocfp-lab-drhu"),
		},
		{
			// Pinned: the live reference bloc pins 8234 in config, and both
			// sides must honor the pin rather than the derived port.
			name:         "config-pinned port",
			blocName:     "ocfp-lab-nabramovitz",
			configPort:   8234,
			expectedPort: 8234,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{Name: tc.blocName, VaultInceptionPort: tc.configPort}
			om := NewOCFPManager("pve", cfg, nil)

			startScript := om.GenerateVaultInceptionScript(context.Background())
			rewrite := strings.Join(om.secretsProviderRewriteSnippet(), "\n")

			assert.Contains(t, startScript, fmt.Sprintf("VAULT_PORT=%d", tc.expectedPort),
				"vault start must use the bloc's resolved inception port")
			assert.Contains(t, rewrite, fmt.Sprintf("http://127.0.0.1:%d", tc.expectedPort),
				"secrets_provider rewrite must target the port the vault actually binds")
		})
	}
}

// TestBastionInceptionPort_NoHardcodedLegacyPort guards the regression
// directly: a derived bloc must produce scripts free of the legacy port, which
// is what the bastion consumers previously assumed while the vault bound
// something else entirely.
func TestBastionInceptionPort_NoHardcodedLegacyPort(t *testing.T) {
	t.Parallel()

	blocName := "ocfp-lab-drhu"
	require.NotEqual(t, config.LegacyInceptionVaultPort,
		config.DeterministicInceptionVaultPort(blocName),
		"test bloc must derive a port different from the legacy one")

	om := NewOCFPManager("pve", &config.Config{Name: blocName}, nil)
	legacy := strconv.Itoa(config.LegacyInceptionVaultPort)

	assert.NotContains(t, om.GenerateVaultInceptionScript(context.Background()), legacy,
		"vault inception script must not hardcode the legacy port")
	assert.NotContains(t, strings.Join(om.secretsProviderRewriteSnippet(), "\n"), legacy,
		"secrets_provider rewrite must not hardcode the legacy port")
}

// TestEnvironmentScript_ExportsResolvedInceptionPort covers the third place the
// port appears. The profile export is not what the vault-start path relies on
// any more, but an interactive `ocfp` on the bastion does read it, and the env
// var outranks every other source — so a stale legacy value there would send
// interactive commands to a port the vault never bound.
func TestEnvironmentScript_ExportsResolvedInceptionPort(t *testing.T) {
	t.Parallel()

	blocName := "ocfp-lab-drhu"
	derived := config.DeterministicInceptionVaultPort(blocName)
	require.NotEqual(t, config.LegacyInceptionVaultPort, derived,
		"test bloc must derive a port different from the legacy one")

	provCfg := NewConfig("pve", &config.Config{Name: blocName}, nil)
	script := provCfg.generateEnvironmentScript()

	assert.Contains(t, script, fmt.Sprintf("export %s='%d'", config.InceptionVaultPortEnvVar, derived),
		"profile must export the port the bloc actually resolves to")
}

// TestGenerateGenesisSecretsProvidersScript_GatesOnInceptionTarget verifies the
// script only points deployments at the inception vault while that vault is the
// bloc's source of truth, and otherwise clears the block. The inception vault is
// torn down at the end of every init, and genesis 3.2 fails hard on an
// unreachable secrets_provider, so an unconditional rewrite breaks every
// manifest render on an established bloc.
//
// safe reports its target and target list on stderr. Reading stdout alone
// never matched, so the gate saw no inception target, took the clear branch,
// and left every fresh repo-init without a provider. Both streams are read.
func TestGenerateGenesisSecretsProvidersScript_GatesOnInceptionTarget(t *testing.T) {
	t.Parallel()

	script := NewOCFPManager("pve", &config.Config{Name: "ocfp-lab-example"}, nil).
		GenerateGenesisSecretsProvidersScript(context.Background())

	for _, want := range []string{
		"INCEPTION_ACTIVE=no",
		`BLOC_VAULT_TARGET="${OCFP_BLOC}-mgmt"`,
		`ocfp_safe_has_target "$BLOC_VAULT_TARGET"`,
		`safe targets --json 2>&1 | grep -o`,
		`grep -Fx -- "$1" >/dev/null`,
		`CURRENT_VAULT_TARGET="$(ocfp_current_safe_target)"`,
		`INCEPTION_TARGET="$CURRENT_VAULT_TARGET"`,
		`BLOC_INCEPTION_TARGET="${OCFP_BLOC}-inception"`,
		`ocfp_safe_has_target "$BLOC_INCEPTION_TARGET"`,
		`INCEPTION_TARGET="$BLOC_INCEPTION_TARGET"`,
		`if [ "$INCEPTION_ACTIVE" != yes ]; then`,
		"genesis secrets-provider -c",
		"printf 'secrets_provider: (( prune ))\\n'",
		`genesis secrets-provider "$INCEPTION_TARGET"`,
		`graft merge "$GENESIS_CONFIG" "$sp_fragment"`,
		`if ! ocfp_safe_nothing_current; then`,
		`elif env -u SAFE_TARGET safe target "$BLOC_VAULT_TARGET" >/dev/null 2>&1; then`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("expected secrets-provider script to contain %q\ngot:\n%s", want, script)
		}
	}

	for _, reject := range []string{
		"2>/dev/null | grep",
		"yq ",
		"awk ",
	} {
		if strings.Contains(script, reject) {
			t.Errorf("secrets-provider script must not contain %q\ngot:\n%s", reject, script)
		}
	}

	// The rewrite that pins deployments to inception must sit behind the gate.
	gate := strings.Index(script, `if [ "$INCEPTION_ACTIVE" != yes ]; then`)
	rewrite := strings.Index(script, `genesis secrets-provider "$INCEPTION_TARGET"`)

	if gate < 0 || rewrite < 0 || gate > rewrite {
		t.Errorf("expected the inception rewrite to follow the gate (gate=%d rewrite=%d)", gate, rewrite)
	}
}

// The gate and the restore call helpers the script defines. Defining one
// twice made shellcheck report the gate's call as a call to a function that
// is only defined later, so the script defines each helper once, ahead of
// every call.
func TestGenerateGenesisSecretsProvidersScript_DefinesEachHelperOnce(t *testing.T) {
	t.Parallel()

	script := NewOCFPManager("pve", &config.Config{Name: "ocfp-lab-example"}, nil).
		GenerateGenesisSecretsProvidersScript(context.Background())

	for _, helper := range []string{"ocfp_current_safe_target", "ocfp_safe_has_target", "ocfp_safe_nothing_current"} {
		definition := helper + "() {"
		assert.Equal(t, 1, strings.Count(script, definition), "definitions of %s", helper)

		defined := strings.Index(script, definition)
		firstCall := strings.Index(script, "$("+helper+")")

		if firstCall < 0 {
			firstCall = strings.Index(script, helper+` "$`)
		}

		if firstCall < 0 {
			firstCall = strings.Index(script, "! "+helper+";")
		}

		assert.Greater(t, firstCall, defined, "%s is called before it is defined", helper)
	}

	shellcheck, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck is not available")
	}

	path := filepath.Join(t.TempDir(), "secrets-providers.sh")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/bash\nset -euo pipefail\n"+script), 0o600))

	out, err := exec.CommandContext(t.Context(), shellcheck, "-s", "bash", "-f", "gcc", "--include=SC2218", path).CombinedOutput()
	require.NoError(t, err, string(out))
}

// TestGenerateOCFPConfigureScript_DoesNotReinvokeConfigure guards against the
// script re-entering the command that produced it. `ocfp configure` provisions
// the bastion, and provisioning generates and runs this script, so a trailing
// `ocfp configure ...` call made the two invoke each other without bound: a
// fresh process roughly every 53 seconds, 51 of them alive after 22 minutes,
// none exiting, and `ocfp init bastion` never returning.
func TestGenerateOCFPConfigureScript_DoesNotReinvokeConfigure(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Name: "ocfp-lab-example",
	}
	om := NewOCFPManager("pve", cfg, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	if strings.Contains(script, "configure deployments") {
		t.Errorf("configure script calls `ocfp configure deployments`, which re-enters bastion provisioning\nScript:\n%s", script)
	}

	if strings.Contains(script, "OCFP_CLI_PATH} configure") {
		t.Errorf("configure script invokes `ocfp configure`, which re-enters bastion provisioning\nScript:\n%s", script)
	}
}

// TestGenerateOCFPConfigureScript_RepoInitGitIdentity pins that genesis
// repo-init always gets a git author identity on its own invocation, taken
// from bastion.git.user when both keys are set and otherwise derived from the
// bloc name, with a warning only in the fallback case. An apostrophe in the
// configured name proves the single-quote escaping.
func TestGenerateOCFPConfigureScript_RepoInitGitIdentity(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		user         config.GitUser
		wantName     string
		wantEmail    string
		wantFallback bool
	}{
		{
			name:      "configured identity",
			user:      config.GitUser{Name: "Sinéad O'Connor", Email: "sinead@example.com"},
			wantName:  `REPO_INIT_GIT_NAME='Sinéad O'\''Connor'`,
			wantEmail: `REPO_INIT_GIT_EMAIL='sinead@example.com'`,
		},
		{
			name:         "no identity configured",
			user:         config.GitUser{},
			wantName:     `REPO_INIT_GIT_NAME='ocfp bastion (ocfp-cf1-lab)'`,
			wantEmail:    `REPO_INIT_GIT_EMAIL='ocfp-bastion@ocfp-cf1-lab.invalid'`,
			wantFallback: true,
		},
		{
			name:         "name without email falls back as a whole",
			user:         config.GitUser{Name: "Only Name"},
			wantName:     `REPO_INIT_GIT_NAME='ocfp bastion (ocfp-cf1-lab)'`,
			wantEmail:    `REPO_INIT_GIT_EMAIL='ocfp-bastion@ocfp-cf1-lab.invalid'`,
			wantFallback: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{Name: "ocfp-cf1-lab"}
			cfg.Bastion.Git.User = tc.user
			om := NewOCFPManager("pve", cfg, nil)
			script := om.GenerateOCFPConfigureScript(context.Background())
			lines, lineOf := repoInitScriptLines(script)

			for _, want := range []string{tc.wantName, tc.wantEmail} {
				if !strings.Contains(script, want) {
					t.Errorf("configure script missing %q\nscript:\n%s", want, script)
				}
			}

			invocation := `GIT_AUTHOR_NAME="${REPO_INIT_GIT_NAME}" GIT_AUTHOR_EMAIL="${REPO_INIT_GIT_EMAIL}" genesis repo-init`
			if lineOf(invocation) < 0 {
				t.Errorf("repo-init is not invoked with the exported identity\nscript:\n%s", script)
			}

			for i, line := range lines {
				trimmed := strings.TrimSpace(line)
				// The one git config allowed names the file of the deployment
				// repository that init is making.
				ownConfig := strings.HasPrefix(trimmed, `git config --file "${repo}/config" `)
				if strings.HasPrefix(trimmed, "export GIT_AUTHOR") || (strings.HasPrefix(trimmed, "git config") && !ownConfig) {
					t.Errorf("line %d leaks the repo-init identity beyond the genesis invocation: %s", i+1, line)
				}
			}

			warnLine := lineOf(`log_warning 'Bloc config has no bastion.git.user`)
			if tc.wantFallback != (warnLine >= 0) {
				t.Errorf("fallback warning present = %v, want %v\nscript:\n%s", warnLine >= 0, tc.wantFallback, script)
			}

			if tc.wantFallback && warnLine > lineOf(invocation) {
				t.Errorf("fallback warning at line %d must precede the repo-init loop", warnLine)
			}
		})
	}
}

// TestShellSingleQuote pins the bash single-quote escaping used for values
// that reach the configure script from operator config.
func TestShellSingleQuote(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"":               `''`,
		"plain":          `'plain'`,
		"O'Connor":       `'O'\''Connor'`,
		`$HOME "x" \n`:   `'$HOME "x" \n'`,
		"two ' quotes '": `'two '\'' quotes '\'''`,
	}

	for in, want := range cases {
		if got := shellSingleQuote(in); got != want {
			t.Errorf("shellSingleQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

// TestGenerateOCFPConfigureScript_KitClonesWithoutDeploymentsURL verifies the
// kit checkouts are cloned for every dev-mode deployment even when no
// deployments repository is configured, over HTTPS from genesis-community,
// and that the clone loop is not wrapped in a GLOBAL_DEPLOYMENTS_URL guard.
func TestGenerateOCFPConfigureScript_KitClonesWithoutDeploymentsURL(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Name: "ocfp-cf1-lab"}
	om := NewOCFPManager("pve", cfg, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	required := []string{
		`[openbao]="https://github.com/genesis-community/openbao-genesis-kit.git"`,
		`[bosh]="https://github.com/genesis-community/bosh-genesis-kit.git"`,
		`git clone --quiet ${KIT_BRANCH:+-b "$KIT_BRANCH"} "$KIT_REPO" "$KIT_DIR"`,
		`is not a git checkout; leaving it in place`,
		`ln -s "$KIT_DIR" "$DEV_LINK"`,
	}

	for _, s := range required {
		if !strings.Contains(script, s) {
			t.Errorf("expected configure script to contain %q\nscript:\n%s", s, script)
		}
	}

	if strings.Contains(script, "Setup dev kits when using global deployments repository") {
		t.Errorf("kit clones are still gated on the deployments repository\nscript:\n%s", script)
	}

	if strings.Contains(script, "git@github.com:genesis-community") {
		t.Errorf("kit clones still use SSH, which needs a key the bastion does not have\nscript:\n%s", script)
	}

	cloneIdx := strings.Index(script, `git clone --quiet ${KIT_BRANCH:+-b "$KIT_BRANCH"}`)
	guardIdx := strings.Index(script, `if [ -n "$GLOBAL_DEPLOYMENTS_URL" ]; then`)
	guardEnd := strings.Index(script[guardIdx:], "\nfi\n") + guardIdx

	if cloneIdx > guardIdx && cloneIdx < guardEnd {
		t.Errorf("kit clone sits inside the GLOBAL_DEPLOYMENTS_URL guard\nscript:\n%s", script)
	}
}

// TestGenerateOCFPConfigureScript_KitRepoAndBranchOverrides verifies a
// per-deployment kit_repo and kit_branch reach the generated script.
func TestGenerateOCFPConfigureScript_KitRepoAndBranchOverrides(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Name: "ocfp-cf1-lab"}
	cfg.Deployments = config.NewDeploymentSettings("", map[string]*config.DeploymentEntry{
		"concourse": {Raw: map[string]interface{}{"kit_branch": "github-oauth-teams"}},
		"jumpbox":   {Raw: map[string]interface{}{"kit_repo": "https://example.invalid/jumpbox-genesis-kit.git", "kit_branch": "wireguard"}},
	})
	om := NewOCFPManager("pve", cfg, nil)
	script := om.GenerateOCFPConfigureScript(context.Background())

	required := []string{
		`[concourse]="github-oauth-teams"`,
		`[jumpbox]="https://example.invalid/jumpbox-genesis-kit.git"`,
		`[jumpbox]="wireguard"`,
		`[bosh]=""`,
	}

	for _, s := range required {
		if !strings.Contains(script, s) {
			t.Errorf("expected configure script to contain %q\nscript:\n%s", s, script)
		}
	}
}
