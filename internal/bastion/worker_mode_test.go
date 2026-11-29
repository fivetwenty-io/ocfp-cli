package bastion

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNarrowMode_SelectsTheWorkerMode(t *testing.T) {
	t.Parallel()

	for _, onBastion := range []bool{true, false} {
		m := newMinimalManager(newBaseConfig("bloc1", "aws"))
		m.options = &ProvisioningOptions{WorkerOnly: true}

		name, run := m.narrowMode(onBastion)
		assert.Equal(t, narrowModeWorker, name)
		assert.NotNil(t, run)
	}
}

// A bastion that a full init has already provisioned skips every phase,
// worker_service among them, so --worker from a workstation must set up
// the enrollment without stopping at the provisioned marker, and must not
// touch the marker either.
func TestRunModeOrPhases_WorkerRunsOnAProvisionedBastion(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)
	h := newWorkerHarness(t, workerProbe(true), false).withAddress(address)
	h.m.options.WorkerOnly = true

	require.NoError(t, h.m.runModeOrPhases(context.Background()))
	assert.Equal(t, freshEnrollSteps, h.mock.steps, "the enrollment and nothing else")

	for _, cmd := range h.mock.commands {
		assert.NotContains(t, cmd, ProvisionedMarkerPath, "a narrow mode must not consult or change the provisioned marker")
	}

	assert.Positive(t, h.logs.FilterMessageSnippet("Bloc worker enrollment set up").Len())
	assertNoAddress(t, h, address, nil)
}

// On the bastion itself, --worker runs the same enrollment and nothing
// else.
func TestLocalExecutor_WorkerOnlyRunsOnlyThatPhase(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)
	h := newWorkerHarness(t, workerProbe(true), false).withAddress(address)
	h.m.options.WorkerOnly = true
	h.m.progress = &ProvisioningProgress{Checkpoints: map[string]bool{}}

	le := &LocalExecutor{config: h.m.config, options: h.m.options, log: newTestLogger()}

	require.NoError(t, le.run(context.Background(), h.m))
	assert.Equal(t, freshEnrollSteps, h.mock.steps)
	assertNoAddress(t, h, address, nil)
}

// A dry run of --worker checks the address on this machine and reaches
// nothing on the bastion, and it refuses what the real run would refuse.
func TestRunModeOrPhases_WorkerDryRunChangesNothing(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)
	h := newWorkerHarness(t, workerProbe(true), true).withAddress(address)
	h.m.options.WorkerOnly = true

	require.NoError(t, h.m.runModeOrPhases(context.Background()))
	assert.Empty(t, h.mock.steps, "a dry run reaches nothing on the bastion")
	assert.Positive(t, h.logs.FilterMessageSnippet("DRY RUN: Would set up the bloc worker's enrollment").Len())
	assert.Positive(t, h.logs.FilterMessageSnippet(dryRunFinishedMessage).Len())
	assert.Zero(t, h.logs.FilterMessageSnippet("enrollment set up").Len(), "a dry run never claims the work is done")
	assertNoAddress(t, h, address, nil)

	none := newWorkerHarness(t, workerProbe(true), true)
	none.m.options.WorkerOnly = true

	require.ErrorIs(t, none.m.runModeOrPhases(context.Background()), ErrWorkerModeNoAddress)
	assert.Zero(t, none.peers.Load(), "a dry run asks no other bastion")
}
