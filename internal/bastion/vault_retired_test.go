package bastion

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultboot"
)

const retiredTestBloc = "ocfp-lab-drgao"

// retiredBastion is a bastion whose retire record is a real file under
// stateHome. It runs the command that reads the record, and records and
// answers every other command as bootUnitMockSSHClient does.
type retiredBastion struct {
	*bootUnitMockSSHClient

	stateHome string
	reads     int
	readErr   error
}

func (b *retiredBastion) ExecuteCommand(ctx context.Context, cmd string) (*ssh.CommandResult, error) {
	if !strings.Contains(cmd, vaultboot.RetireRecordName) {
		return b.bootUnitMockSSHClient.ExecuteCommand(ctx, cmd)
	}

	b.reads++

	if b.readErr != nil {
		return &ssh.CommandResult{ExitCode: 255}, b.readErr
	}

	run := exec.CommandContext(ctx, "bash", "-c", cmd) //nolint:gosec // the command under test
	run.Env = []string{"PATH=" + os.Getenv("PATH"), "OCFP_HOME=" + b.stateHome}

	out, err := run.Output()

	return &ssh.CommandResult{Stdout: string(out)}, err
}

// retiredRun is a manager on a retiredBastion, with what it logs at info
// and above.
func retiredRun(t *testing.T, options ProvisioningOptions) (*Manager, *retiredBastion, *observer.ObservedLogs) {
	t.Helper()

	bastion := &retiredBastion{
		bootUnitMockSSHClient: &bootUnitMockSSHClient{whoami: "ubuntu\n/home/ubuntu\n"},
		stateHome:             t.TempDir(),
	}

	core, logs := observer.New(zapcore.InfoLevel)

	m := bootUnitManager(bastion.bootUnitMockSSHClient, false)
	m.sshClient = bastion
	m.options = &options
	m.log = zap.New(core).Sugar()

	return m, bastion, logs
}

// retire writes the retire record that holds body.
func (b *retiredBastion) retire(t *testing.T, body string) {
	t.Helper()

	dir := filepath.Join(b.stateHome, "vault", retiredTestBloc+"-mgmt")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, vaultboot.RetireRecordName), []byte(body), 0o600))
}

// retiredLines are the logged lines that say why init skipped the vault.
func retiredLines(logs *observer.ObservedLogs) []string {
	var out []string

	for _, e := range logs.All() {
		if strings.Contains(e.Message, "retired") {
			out = append(out, e.Message)
		}
	}

	return out
}

func TestRetiredBloc_InitLeavesTheInceptionVaultDown(t *testing.T) {
	t.Parallel()

	m, bastion, logs := retiredRun(t, ProvisioningOptions{})
	bastion.retire(t, `{"stopped_at":"2026-12-24T10:00:00Z","matched":9,"differing":0}`)

	require.NoError(t, m.installVaultBootUnit(context.Background()))
	require.NoError(t, m.setupVaultInception(context.Background()))

	assert.Empty(t, bastion.commands, "no unit is enabled and no vault is started")
	require.Len(t, retiredLines(logs), 1, "one line says why, for both steps")
	assert.Contains(t, retiredLines(logs)[0], "2026-12-24T10:00:00Z")
	assert.Contains(t, retiredLines(logs)[0], retiredTestBloc)
}

// A resumed init can skip vault_boot_unit from its checkpoint, so
// vault_inception reads the record for itself.
func TestRetiredBloc_InceptionReadsTheRecordItself(t *testing.T) {
	t.Parallel()

	m, bastion, logs := retiredRun(t, ProvisioningOptions{})
	bastion.retire(t, `{}`)

	require.NoError(t, m.setupVaultInception(context.Background()))
	assert.Empty(t, bastion.commands)
	assert.Len(t, retiredLines(logs), 1)
}

func TestRetiredBloc_VaultBootUnitModeEnablesNothing(t *testing.T) {
	t.Parallel()

	m, bastion, logs := retiredRun(t, ProvisioningOptions{VaultBootUnitOnly: true})
	bastion.retire(t, `{"stopped_at":"2026-12-24T10:00:00Z"}`)

	require.NoError(t, m.runVaultBootUnitOnlyMode(context.Background()))
	assert.Empty(t, bastion.commands)
	assert.Len(t, retiredLines(logs), 1)

	for _, e := range logs.All() {
		assert.NotContains(t, e.Message, "installed and enabled", "nothing claims the unit was installed")
	}
}

func TestRetiredBloc_AnUnreadableRecordStartsNothing(t *testing.T) {
	t.Parallel()

	for name, step := range map[string]func(*Manager, context.Context) error{
		"vault_boot_unit": (*Manager).installVaultBootUnit,
		"vault_inception": (*Manager).setupVaultInception,
		"mode":            (*Manager).runVaultBootUnitOnlyMode,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			m, bastion, _ := retiredRun(t, ProvisioningOptions{})
			bastion.retire(t, "not a record")

			err := step(m, context.Background())

			var unreadable *vaultboot.RetireRecordError

			require.ErrorAs(t, err, &unreadable)
			assert.Contains(t, err.Error(), vaultboot.RetireRecordName, "the message names the file")
			assert.Contains(t, err.Error(), "nothing was started")
			assert.Empty(t, bastion.commands)

			var final finalStepError

			require.ErrorAs(t, err, &final)
			assert.True(t, final.FinalStep(), "a retry reads the same record")
		})

		t.Run(name+" with no answer", func(t *testing.T) {
			t.Parallel()

			m, bastion, _ := retiredRun(t, ProvisioningOptions{})
			bastion.readErr = errors.New("connection reset")

			require.ErrorIs(t, step(m, context.Background()), bastion.readErr)
			assert.Empty(t, bastion.commands)
		})
	}
}

func TestBlocNeverRetired_InitStartsTheInceptionVaultAsBefore(t *testing.T) {
	t.Parallel()

	m, bastion, logs := retiredRun(t, ProvisioningOptions{})

	require.NoError(t, m.runVaultBootUnitOnlyMode(context.Background()))
	require.Len(t, bastion.commands, 3, "one support check, one probe for the operator, one install")

	require.NoError(t, m.setupVaultInception(context.Background()))
	require.Len(t, bastion.commands, 4)
	assert.Contains(t, bastion.commands[3], "INCEPTION_ARGS=(vault inception)")
	assert.Empty(t, retiredLines(logs))
}

func TestRetiredBloc_DryRunReadsNothing(t *testing.T) {
	t.Parallel()

	m, bastion, _ := retiredRun(t, ProvisioningOptions{DryRun: true})
	bastion.retire(t, `{}`)

	require.NoError(t, m.installVaultBootUnit(context.Background()))
	require.NoError(t, m.setupVaultInception(context.Background()))
	assert.Zero(t, bastion.reads, "a dry run never connects")
	assert.Empty(t, bastion.commands)
}
