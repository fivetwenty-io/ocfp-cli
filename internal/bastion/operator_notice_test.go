package bastion

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
)

// noticeSSHClient answers every script with the same output and error.
type noticeSSHClient struct {
	ocfpCLIMockSSHClient

	result ssh.CommandResult
	err    error
}

func (c *noticeSSHClient) ExecuteCommand(_ context.Context, _ string) (*ssh.CommandResult, error) {
	result := c.result

	return &result, c.err
}

// What a script marks for the operator is printed, and nothing else of its
// output is. The same notice is printed once, however many scripts give it.
func TestExecuteScript_PrintsEachNoticeOnce(t *testing.T) {
	m, mock, out := busyManager(func(cmd string) string {
		if strings.Contains(cmd, "second") {
			return "ocfp-operator: One.\nocfp-operator: Three.\n"
		}

		return "[WARNING] a detail\nocfp-operator: One.\nocfp-operator: Two.\nocfp-operator: One.\n"
	})

	require.NoError(t, m.executeScript(context.Background(), "echo first", "first"))
	assert.Equal(t, "One.\nTwo.\n", out.String())

	require.NoError(t, m.executeScript(context.Background(), "echo second", "second"))
	assert.Equal(t, "One.\nTwo.\nThree.\n", out.String())
	assert.Len(t, mock.commands, 2)
}

// A script that fails had its reasons to warn too. Its notices are printed,
// and its error doesn't repeat them.
func TestExecuteScript_PrintsTheNoticesOfAScriptThatFails(t *testing.T) {
	m, _, out := busyManager(nil)
	m.sshClient = &noticeSSHClient{
		result: ssh.CommandResult{ExitCode: 1, Stdout: "ocfp-operator: One.\nthe reason\n"},
		err:    errors.New("exit status 1"),
	}

	err := m.executeScript(context.Background(), "false", "failing")
	require.ErrorContains(t, err, "the reason")
	assert.NotContains(t, err.Error(), "ocfp-operator")
	assert.Equal(t, "One.\n", out.String())

	m.sshClient = &dropInMockSSHClient{installErr: errors.New("exit status 1")}
	require.Error(t, m.executeScript(context.Background(), "false", "failing"))
}

// The configure phase and the start of every init look at the same
// directories, so an init that runs both says it once.
func TestDeploymentRepos_SaysOnceThatNoOCFPCanCheckTheFiles(t *testing.T) {
	releaseSource(t)
	stampVersion(t, "0.9.9")

	m, _, out := busyManager(func(cmd string) string {
		if strings.Contains(cmd, "ocfp_init_deployment_repo") {
			return "ocfp-envfiles: none\n"
		}

		return ""
	})

	m.syncDeploymentRepos(context.Background())
	require.NoError(t, m.runOCFPConfigure(context.Background()))
	assert.Equal(t, 1, strings.Count(out.String(), "Some deployment directories"), out.String())
}
