package bastion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
)

// deployFake stands in for the bloc build's session on the bastion. It
// answers the env file lookup from lookup, and each deploy from deploys by
// environment name, and it records every command it was sent. No test
// here runs a real genesis or reaches a host.
type deployFake struct {
	mu       sync.Mutex
	commands []string
	// lookup is the lookup's output, and lookupErr its error.
	lookup    string
	lookupErr error
	// deploys holds each environment's deploy result. A missing entry
	// deploys cleanly with no output.
	deploys map[string]deployFakeResult
}

type deployFakeResult struct {
	exitCode int
	output   string
	err      error
	noResult bool
}

func (f *deployFake) Connect(context.Context) error { return nil }

func (f *deployFake) TransferFile(context.Context, string, string, ssh.TransferOptions) error {
	return nil
}

func (f *deployFake) CreateTunnel(context.Context, int, int) error { return nil }

func (f *deployFake) Close() error { return nil }

func (f *deployFake) ExecuteCommand(_ context.Context, cmd string) (*ssh.CommandResult, error) {
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	f.mu.Unlock()

	if strings.Contains(cmd, declaredEnvLookupMark) {
		if f.lookupErr != nil {
			return nil, f.lookupErr
		}

		return &ssh.CommandResult{Command: cmd, Stdout: f.lookup}, nil
	}

	for env, result := range f.deploys {
		if !strings.Contains(cmd, "genesis '"+env+"' deploy") {
			continue
		}

		if result.noResult {
			return nil, result.err
		}

		return &ssh.CommandResult{Command: cmd, ExitCode: result.exitCode, Stdout: result.output}, result.err
	}

	return &ssh.CommandResult{Command: cmd}, nil
}

func (f *deployFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.commands...)
}

// deploysSent returns the environments a deploy command was sent for, in
// the order they were sent.
func (f *deployFake) deploysSent() []string {
	var envs []string

	for _, cmd := range f.sent() {
		_, rest, ok := strings.Cut(cmd, "genesis '")
		if !ok {
			continue
		}

		env, _, _ := strings.Cut(rest, "'")
		envs = append(envs, env)
	}

	return envs
}

// lookupLines builds the lookup's output: for each environment, how many
// repositories hold its env file and the last one found.
func lookupLines(rows ...[3]string) string {
	var b strings.Builder

	for _, row := range rows {
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", declaredEnvLookupMark, row[0], row[1], row[2])
	}

	return b.String()
}

// deployManager returns a Manager whose bloc declares envs, whose session
// is fake, and whose logs land in the returned observer.
func deployManager(t *testing.T, envs []string, fake *deployFake) (*Manager, *observer.ObservedLogs) {
	t.Helper()

	core, logs := observer.New(zapcore.DebugLevel)

	cfg := newBaseConfig("decl", "aws")
	cfg.Bastion.Deploy = envs

	m := newMinimalManager(cfg)
	m.log = zap.New(core).Sugar()
	m.options = &ProvisioningOptions{}
	m.sshClient = fake
	m.errorHandler = NewErrorHandler()
	retryQuickly(m)

	return m, logs
}

func assertDeployCode(t *testing.T, err error, code, env string) {
	t.Helper()

	var refusal *DeclaredDeployError

	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, code, refusal.Code)
	assert.Equal(t, env, refusal.Env)
	assert.True(t, strings.HasPrefix(err.Error(), code+": "), err.Error())
}

func TestDeclaredDeploymentsRefuseBadNamesBeforeAnythingRuns(t *testing.T) {
	t.Parallel()

	bad := []string{
		"",
		"-mgmt",
		"--yes",
		"lab/mgmt",
		"../mgmt",
		"lab mgmt",
		"lab\tmgmt",
		"lab\nmgmt",
		"lab;mgmt",
		"lab$mgmt",
		"lab`id`",
		"lab|mgmt",
		"lab&mgmt",
		"lab>mgmt",
		"lab'mgmt",
		`lab"mgmt`,
		"lab*",
		"lab(mgmt)",
		"lab..mgmt",
		"..",
		".",
		".hidden",
		"lab-mgmt\\",
		strings.Repeat("a", maxDeclaredEnvName+1),
	}

	for _, name := range bad {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			t.Parallel()

			fake := &deployFake{}
			m, _ := deployManager(t, []string{"lab-ocf", name, "lab-core"}, fake)

			err := m.deployDeclaredEnvironments(t.Context())

			assertDeployCode(t, err, CodeDeclaredDeployNameInvalid, name)
			assert.Empty(t, fake.sent(), "a bad name refuses before anything reaches the bastion")
		})
	}
}

func TestDeclaredDeploymentsAcceptGenesisNames(t *testing.T) {
	t.Parallel()

	good := []string{"lab-mgmt", "lab.ocf", "lab_core", "A1", "a", strings.Repeat("a", maxDeclaredEnvName)}

	envs, err := checkDeclaredDeployments(good)
	require.NoError(t, err)
	assert.Equal(t, good, envs)
}

func TestDeclaredDeploymentsRefuseARepeatedName(t *testing.T) {
	t.Parallel()

	fake := &deployFake{}
	m, _ := deployManager(t, []string{"lab-mgmt", "lab-ocf", "lab-mgmt"}, fake)

	err := m.deployDeclaredEnvironments(t.Context())

	assertDeployCode(t, err, CodeDeclaredDeployNameInvalid, "lab-mgmt")
	assert.Empty(t, fake.sent())
}

func TestDeclaredDeploymentsEmptyListIsANoOp(t *testing.T) {
	t.Parallel()

	for _, envs := range [][]string{nil, {}} {
		fake := &deployFake{}
		m, logs := deployManager(t, envs, fake)

		require.NoError(t, m.deployDeclaredEnvironments(t.Context()))
		assert.Empty(t, fake.sent(), "no list means nothing reaches the bastion")

		entries := logs.All()
		require.Len(t, entries, 1, "an empty list logs one line")
		assert.Equal(t, zapcore.InfoLevel, entries[0].Level)
	}
}

func TestDeclaredDeploymentsDeployInListOrder(t *testing.T) {
	t.Parallel()

	envs := []string{"lab-mgmt", "lab-ocf", "lab-core"}
	fake := &deployFake{
		lookup: lookupLines(
			[3]string{"lab-mgmt", "1", "bosh"},
			[3]string{"lab-ocf", "1", "cf"},
			[3]string{"lab-core", "1", "core"},
		),
		deploys: map[string]deployFakeResult{
			"lab-ocf": {output: "deploy output that must stay on the bastion\n"},
		},
	}
	m, logs := deployManager(t, envs, fake)

	require.NoError(t, m.deployDeclaredEnvironments(t.Context()))

	sent := fake.sent()
	require.Len(t, sent, 4, "one lookup, then one deploy per environment")
	assert.Contains(t, sent[0], declaredEnvLookupMark, "the lookup runs before any deploy")
	assert.Equal(t, envs, fake.deploysSent())

	repos := map[string]string{"lab-mgmt": "bosh", "lab-ocf": "cf", "lab-core": "core"}

	for i, env := range envs {
		cmd := sent[i+1]
		assert.True(t, strings.HasPrefix(cmd, brewShellEnvSetup), "the deploy puts linuxbrew on PATH inline: %s", cmd)
		assert.Contains(t, cmd, `cd -- "${DEPLOYMENTS_DIR:-$HOME/ocfp/deployments}"/'`+repos[env]+"'")
		assert.Contains(t, cmd, "GENESIS_FIX_ON_DEPLOY=never genesis '"+env+"' deploy --yes --redact")
		assert.True(t, strings.HasSuffix(cmd, "2>&1"), "the deploy's output is one stream: %s", cmd)
	}

	for _, entry := range logs.All() {
		for _, field := range entry.Context {
			assert.NotContains(t, fmt.Sprint(field.Interface, field.String), "must stay on the bastion",
				"a successful deploy's output never reaches ocfp's logs")
		}
	}
}

func TestDeclaredDeploymentsLookupChecksEveryEnvFirst(t *testing.T) {
	t.Parallel()

	cmd := declaredEnvLookupCommand([]string{"lab-mgmt", "lab-ocf"})
	assert.Contains(t, cmd, `"${DEPLOYMENTS_DIR:-$HOME/ocfp/deployments}"`)
	assert.Contains(t, cmd, "for env in 'lab-mgmt' 'lab-ocf'; do")
	assert.Contains(t, cmd, `[ -d "${dir}.genesis" ]`, "only a deployment repository counts")
	assert.Contains(t, cmd, `[ -f "${dir}${env}.yml" ]`)
	assert.NotContains(t, cmd, "genesis ", "the lookup runs no genesis command")
}

func TestDeclaredDeploymentsRefuseAMissingEnvFile(t *testing.T) {
	t.Parallel()

	fake := &deployFake{lookup: lookupLines(
		[3]string{"lab-mgmt", "1", "bosh"},
		[3]string{"lab-ocf", "0", ""},
		[3]string{"lab-core", "1", "core"},
	)}
	m, _ := deployManager(t, []string{"lab-mgmt", "lab-ocf", "lab-core"}, fake)

	err := m.deployDeclaredEnvironments(t.Context())

	assertDeployCode(t, err, CodeDeclaredDeployEnvFileMissing, "lab-ocf")
	assert.Contains(t, err.Error(), "lab-ocf.yml", "the refusal names the file")
	assert.Empty(t, fake.deploysSent(), "a missing env file refuses before any deploy starts")
}

func TestDeclaredDeploymentsRefuseAnEnvFileInTwoRepositories(t *testing.T) {
	t.Parallel()

	fake := &deployFake{lookup: lookupLines(
		[3]string{"lab-mgmt", "2", "bosh"},
	)}
	m, _ := deployManager(t, []string{"lab-mgmt"}, fake)

	err := m.deployDeclaredEnvironments(t.Context())

	assertDeployCode(t, err, CodeDeclaredDeployEnvFileAmbiguous, "lab-mgmt")
	assert.Empty(t, fake.deploysSent())
}

func TestDeclaredDeploymentsRefuseALookupTheyCannotRead(t *testing.T) {
	t.Parallel()

	envs := []string{"lab-mgmt", "lab-ocf"}
	ok := [3]string{"lab-mgmt", "1", "bosh"}

	cases := map[string]*deployFake{
		"session error":   {lookupErr: errors.New("session closed")},
		"no output":       {lookup: ""},
		"one row short":   {lookup: lookupLines(ok)},
		"extra row":       {lookup: lookupLines(ok, [3]string{"lab-ocf", "1", "cf"}, [3]string{"lab-x", "1", "cf"})},
		"rows reordered":  {lookup: lookupLines([3]string{"lab-ocf", "1", "cf"}, ok)},
		"count not a num": {lookup: lookupLines(ok, [3]string{"lab-ocf", "one", "cf"})},
		"repo with slash": {lookup: lookupLines(ok, [3]string{"lab-ocf", "1", "../cf"})},
		"repo with quote": {lookup: lookupLines(ok, [3]string{"lab-ocf", "1", "c'f"})},
		"repo is empty":   {lookup: lookupLines(ok, [3]string{"lab-ocf", "1", ""})},
		"short row":       {lookup: declaredEnvLookupMark + "\tlab-mgmt\t1\n" + lookupLines([3]string{"lab-ocf", "1", "cf"})},
	}

	for name, fake := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			m, _ := deployManager(t, envs, fake)

			err := m.deployDeclaredEnvironments(t.Context())

			var refusal *DeclaredDeployError

			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, CodeDeclaredDeployLookupFailed, refusal.Code)
			assert.Empty(t, fake.deploysSent())
		})
	}
}

func TestDeclaredDeploymentsLookupIgnoresOtherLines(t *testing.T) {
	t.Parallel()

	fake := &deployFake{lookup: "a login banner\n" + lookupLines([3]string{"lab-mgmt", "1", "bosh"}) + "trailing noise\n"}
	m, _ := deployManager(t, []string{"lab-mgmt"}, fake)

	require.NoError(t, m.deployDeclaredEnvironments(t.Context()))
	assert.Equal(t, []string{"lab-mgmt"}, fake.deploysSent())
}

func TestDeclaredDeploymentsStopAtTheFirstFailure(t *testing.T) {
	t.Parallel()

	var output strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&output, "deploy line %03d\n", i)
	}

	fake := &deployFake{
		lookup: lookupLines(
			[3]string{"lab-mgmt", "1", "bosh"},
			[3]string{"lab-ocf", "1", "cf"},
			[3]string{"lab-core", "1", "core"},
		),
		deploys: map[string]deployFakeResult{
			"lab-ocf": {exitCode: 1, output: output.String(), err: errors.New("command failed with exit code 1")},
		},
	}
	m, logs := deployManager(t, []string{"lab-mgmt", "lab-ocf", "lab-core"}, fake)

	err := m.deployDeclaredEnvironments(t.Context())

	assertDeployCode(t, err, CodeDeclaredDeployFailed, "lab-ocf")
	assert.Contains(t, err.Error(), "lab-ocf")
	assert.NotContains(t, err.Error(), "deploy line", "the refusal carries no deploy output")
	assert.Equal(t, []string{"lab-mgmt", "lab-ocf"}, fake.deploysSent(), "no environment after the failure is attempted")

	tail := failedDeployTail(t, logs)
	lines := strings.Split(tail, "\n")
	assert.Len(t, lines, declaredDeployTailLines)
	assert.LessOrEqual(t, declaredDeployTailLines, 40, "the tail is never more than 40 lines")
	assert.Equal(t, "deploy line 061", lines[0])
	assert.Equal(t, "deploy line 100", lines[len(lines)-1])
	assert.NotContains(t, tail, "deploy line 060")
}

func TestDeclaredDeploymentsBoundEachTailLine(t *testing.T) {
	t.Parallel()

	fake := &deployFake{
		lookup: lookupLines([3]string{"lab-mgmt", "1", "bosh"}),
		deploys: map[string]deployFakeResult{
			"lab-mgmt": {exitCode: 2, output: strings.Repeat("x", 10*declaredDeployTailLineMax) + "\nlast\n"},
		},
	}
	m, logs := deployManager(t, []string{"lab-mgmt"}, fake)

	err := m.deployDeclaredEnvironments(t.Context())
	assertDeployCode(t, err, CodeDeclaredDeployFailed, "lab-mgmt")

	for line := range strings.SplitSeq(failedDeployTail(t, logs), "\n") {
		assert.LessOrEqual(t, len(line), declaredDeployTailLineMax+len("…"))
	}
}

func TestDeclaredDeploymentsRedactTheTail(t *testing.T) {
	t.Parallel()

	fake := &deployFake{
		lookup: lookupLines([3]string{"lab-mgmt", "1", "bosh"}),
		deploys: map[string]deployFakeResult{
			"lab-mgmt": {exitCode: 1, output: "export VAULT_TOKEN='hvs.notarealtokenvalue123456'\nfailed\n"},
		},
	}
	m, logs := deployManager(t, []string{"lab-mgmt"}, fake)

	err := m.deployDeclaredEnvironments(t.Context())
	assertDeployCode(t, err, CodeDeclaredDeployFailed, "lab-mgmt")
	assert.NotContains(t, failedDeployTail(t, logs), "hvs.notarealtokenvalue123456")
}

func TestDeclaredDeploymentsRefuseASessionFailure(t *testing.T) {
	t.Parallel()

	fake := &deployFake{
		lookup: lookupLines([3]string{"lab-mgmt", "1", "bosh"}, [3]string{"lab-ocf", "1", "cf"}),
		deploys: map[string]deployFakeResult{
			"lab-mgmt": {noResult: true, err: errors.New("session closed")},
		},
	}
	m, _ := deployManager(t, []string{"lab-mgmt", "lab-ocf"}, fake)

	err := m.deployDeclaredEnvironments(t.Context())

	assertDeployCode(t, err, CodeDeclaredDeployFailed, "lab-mgmt")
	assert.Equal(t, []string{"lab-mgmt"}, fake.deploysSent())
}

// A failed deploy ends the step at once. The retry handler retries any
// error it can't classify, so without this a failure would deploy the
// list again from its first environment.
func TestDeclaredDeploymentsFailureIsNeverRetried(t *testing.T) {
	t.Parallel()

	fake := &deployFake{
		lookup: lookupLines([3]string{"lab-mgmt", "1", "bosh"}, [3]string{"lab-ocf", "1", "cf"}),
		deploys: map[string]deployFakeResult{
			"lab-ocf": {exitCode: 1, output: "failed\n"},
		},
	}
	m, _ := deployManager(t, []string{"lab-mgmt", "lab-ocf"}, fake)

	err := m.runStepWithRetry(t.Context(), declaredDeploymentsPhase, m.deployDeclaredEnvironments)

	assertDeployCode(t, err, CodeDeclaredDeployFailed, "lab-ocf")
	assert.Equal(t, []string{"lab-mgmt", "lab-ocf"}, fake.deploysSent(), "each environment was sent once")

	calls := 0
	err = m.runStepWithRetry(t.Context(), "other", func(context.Context) error {
		calls++

		return errors.New("something unclassified")
	})
	require.Error(t, err)
	assert.Equal(t, m.errorHandler.maxRetries, calls, "any other error keeps its retries")
}

func TestDeclaredDeploymentsDryRunChecksNamesAndSendsNothing(t *testing.T) {
	t.Parallel()

	fake := &deployFake{}
	m, _ := deployManager(t, []string{"lab-mgmt"}, fake)
	m.options.DryRun = true

	require.NoError(t, m.deployDeclaredEnvironments(t.Context()))
	assert.Empty(t, fake.sent())

	bad, _ := deployManager(t, []string{"lab/mgmt"}, fake)
	bad.options.DryRun = true

	assertDeployCode(t, bad.deployDeclaredEnvironments(t.Context()), CodeDeclaredDeployNameInvalid, "lab/mgmt")
	assert.NotNil(t, m.dryRunStep(declaredDeploymentsPhase), "a dry run checks the list")
	assert.Empty(t, fake.sent())
}

// The phase runs after the host key record and before the workstation
// vault's teardown, which stays last, in every list that holds it.
func TestDeclaredDeploymentsPhaseOrder(t *testing.T) {
	t.Parallel()

	m := newMinimalManager(newBaseConfig("decl", "aws"))

	for label, names := range map[string][]string{
		"sequential": sequentialPhaseNameOrder(m),
		"parallel":   parallelModePhaseNameOrder(m),
		"local":      localPhaseNameOrder(m),
	} {
		deploy := indexOf(names, declaredDeploymentsPhase)
		require.GreaterOrEqual(t, deploy, 0, "%s list holds the phase", label)
		assert.Greater(t, deploy, indexOf(names, "bastion_host_key"), label)
		assert.Greater(t, deploy, indexOf(names, "health_check"), label)

		if teardown := indexOf(names, "local_vault_teardown"); teardown >= 0 {
			assert.Equal(t, teardown-1, deploy, "%s: the deploy comes right before the teardown", label)
		} else {
			assert.Equal(t, len(names)-1, deploy, "%s: the deploy comes last", label)
		}
	}
}

func TestDeclaredDeployShellWord(t *testing.T) {
	t.Parallel()

	assert.Equal(t, `'lab-mgmt'`, deployShellWord("lab-mgmt"))
	assert.Equal(t, `'it'\''s'`, deployShellWord("it's"))
}

// failedDeployTail returns the one logged tail of a failed deploy.
func failedDeployTail(t *testing.T, logs *observer.ObservedLogs) string {
	t.Helper()

	var tails []string

	for _, entry := range logs.All() {
		for _, field := range entry.Context {
			if field.Key == "output_tail" {
				tails = append(tails, field.String)
			}
		}
	}

	require.Len(t, tails, 1, "a failed deploy logs one tail")

	return tails[0]
}

// declaredDeployFiles are the files that declare and deploy the bloc's
// Genesis environments: the bloc config's list and its test, the deploy
// step and its test, and the step lists. Paths are relative to the
// repository root.
var declaredDeployFiles = []string{
	"internal/bastion/deploy_list.go",
	"internal/bastion/deploy_list_test.go",
	"internal/bastion/init.go",
	"internal/bastion/modes.go",
	"internal/config/config.go",
	"internal/config/config_test.go",
}

// TestDeclaredDeployFilesNameNoManagingProduct keeps the managing
// system's product name out of the declared deployment files, in their
// paths and their text, in any case. The name is spelled from its code
// points, so this file doesn't hold it.
func TestDeclaredDeployFilesNameNoManagingProduct(t *testing.T) {
	t.Parallel()

	name := string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})
	root := filepath.Join("..", "..")

	for _, rel := range declaredDeployFiles {
		if strings.Contains(strings.ToLower(rel), name) {
			t.Errorf("%s names the managing system's product in its path", rel)
		}

		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) // #nosec G304 -- a fixed list of repository files
		if err != nil {
			t.Errorf("reading %s: %v", rel, err)

			continue
		}

		for i, line := range strings.Split(string(data), "\n") {
			if strings.Contains(strings.ToLower(line), name) {
				t.Errorf("%s:%d names the managing system's product", rel, i+1)
			}
		}
	}
}
