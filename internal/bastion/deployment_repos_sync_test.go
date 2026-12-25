package bastion

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A provisioned bastion never reaches ocfp_configure, so the sync has to send
// the script that repairs its deployment repositories.
func TestSyncDeploymentRepos_SendsTheScript(t *testing.T) {
	t.Parallel()

	mock := &dropInMockSSHClient{}
	m := dropInManager("pve", mock, false)

	m.syncDeploymentRepos(context.Background())
	require.Len(t, mock.commands, 1)
	assert.Contains(t, mock.commands[0], "ocfp_init_deployment_repo")
}

func TestSyncDeploymentRepos_FailureOnlyWarns(t *testing.T) {
	t.Parallel()

	mock := &dropInMockSSHClient{installErr: errors.New("exit status 1")}
	m := dropInManager("pve", mock, false)

	m.syncDeploymentRepos(context.Background())
	assert.Len(t, mock.commands, 1)
}

func TestSyncDeploymentRepos_DryRunTouchesNothing(t *testing.T) {
	t.Parallel()

	mock := &dropInMockSSHClient{}
	m := dropInManager("pve", mock, true)

	m.syncDeploymentRepos(context.Background())
	assert.Empty(t, mock.commands)
}

// The repair runs before init looks for the provisioned marker, which ends
// the run on the very bastions that need it.
func TestSyncAndRun_RepairsTheRepositoriesOnAProvisionedBastion(t *testing.T) {
	t.Parallel()

	mock := &bootUnitMockSSHClient{whoami: "ubuntu\n/home/ubuntu\n"}
	m := bootUnitManager(mock, false)

	require.NoError(t, m.syncAndRun(context.Background()))

	repaired, marker := -1, -1

	for i, cmd := range mock.commands {
		if repaired < 0 && strings.Contains(cmd, "ocfp_init_deployment_repo") {
			repaired = i
		}

		if strings.Contains(cmd, ProvisionedMarkerPath) {
			marker = i
		}
	}

	require.GreaterOrEqual(t, repaired, 0, "the repair never ran")
	assert.Greater(t, marker, repaired)
}
