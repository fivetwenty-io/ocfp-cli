package bastion

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/provision"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// busyBastion answers a swap with the busy line for err, and names roots as
// the signing roots of the ocfp it keeps.
func busyBastion(err error, roots string) func(string) string {
	return func(cmd string) string {
		switch {
		case strings.Contains(cmd, "ocfp_swap "):
			return "some output\n" + workerunit.BusyLine(err) + "\n"
		case strings.Contains(cmd, "signing_roots="):
			return "signing_roots=" + roots + "\nocfp_digest=" + strings.Repeat("a", 64) + "\n"
		default:
			return ""
		}
	}
}

// swapSource is one of the two sources of the bastion's ocfp.
type swapSource struct {
	name string
	env  func(*testing.T)
}

func swapSources() []swapSource {
	return []swapSource{
		{"a release", func(t *testing.T) {
			t.Helper()
			t.Setenv("OCFP_CLI_SOURCE", "")
			t.Setenv("OCFP_BINARY_PATH", "")
			t.Setenv("OCFP_CLI_VERSION", "0.1.0")
		}},
		{"an upload", func(t *testing.T) {
			t.Helper()
			t.Setenv("OCFP_CLI_SOURCE", "local")
			t.Setenv("OCFP_BINARY_PATH", buildProbeBinary(t, false, ""))
		}},
	}
}

func busyManager(answer func(string) string) (*Manager, *ocfpCLIMockSSHClient, *bytes.Buffer) {
	out := &bytes.Buffer{}
	mock := &ocfpCLIMockSSHClient{binaryPresent: true, answer: answer}
	m := newOCFPCLIManager(newBaseConfig(workerBloc, "pve"), mock)
	m.options.ProgressOut = out

	return m, mock, out
}

// Beside a running job, a full init keeps the installed ocfp, says why and
// what to run later, and goes on.
func TestSetupOCFPCLI_ARunningJobKeepsTheInstalledOCFP(t *testing.T) {
	for _, src := range swapSources() {
		t.Run(src.name, func(t *testing.T) {
			src.env(t)

			for busy, want := range map[error]string{
				workerunit.ErrWorkerBusy: "The bastion's ocfp wasn't replaced, because the bloc worker is running a job. " +
					"Init goes on with the ocfp that is there. " +
					"Run 'ocfp init bastion --bloc " + workerBloc + " --ocfp' when the job has ended.\n",
				workerunit.ErrUpgradeRunning: "The bastion's ocfp wasn't replaced, because an upgrade of the bloc worker is running. " +
					"Init goes on with the ocfp that is there. " +
					"Run 'ocfp init bastion --bloc " + workerBloc + " --ocfp' when the upgrade has ended.\n",
			} {
				m, mock, out := busyManager(busyBastion(busy, workerunit.SigningRootsShipped))

				require.NoError(t, m.setupOCFPCLI(context.Background()))
				assert.Equal(t, want, out.String())
				assert.NotContains(t, strings.Join(mock.commands, "\n"), "completion bash",
					"the completions belong to the ocfp that wasn't installed")
			}
		})
	}
}

// The --ocfp mode has nothing else to do, so beside a running job it fails
// with the same words.
func TestOCFPOnlyMode_ARunningJobRefuses(t *testing.T) {
	for _, src := range swapSources() {
		t.Run(src.name, func(t *testing.T) {
			src.env(t)

			m, _, _ := busyManager(busyBastion(workerunit.ErrWorkerBusy, workerunit.SigningRootsShipped))
			m.options.OCFPOnly = true

			err := m.runModeOrPhases(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "because the bloc worker is running a job; run 'ocfp init bastion --bloc "+
				workerBloc+" --ocfp' again when the job has ended")
		})
	}
}

// Init never goes on with an ocfp that trusts other roots than the bloc
// needs, whatever kept the new one out.
func TestSetupOCFPCLI_NeverKeepsAnOCFPWithOtherRoots(t *testing.T) {
	for _, src := range swapSources() {
		t.Run(src.name, func(t *testing.T) {
			src.env(t)

			m, _, _ := busyManager(busyBastion(workerunit.ErrWorkerBusy, workerunit.SigningRootsTest))

			err := m.setupOCFPCLI(context.Background())
			require.Error(t, err)
			assert.Equal(t, CodeOCFPCLITrustMismatch, sigchain.CodeOf(err))
			assert.Contains(t, err.Error(), "test signing roots")
			assert.Contains(t, err.Error(), "when the job has ended")
		})
	}
}

// The worker's setup asks for an ocfp that has its commands, and beside a
// running job it gets the reason back.
func TestSetupWorkerOCFPCLI_AsksForTheWorkersCommands(t *testing.T) {
	for _, src := range swapSources() {
		t.Run(src.name, func(t *testing.T) {
			src.env(t)

			m, mock, out := busyManager(busyBastion(workerunit.ErrWorkerBusy, workerunit.SigningRootsShipped))

			err := m.sources().updateCLI(context.Background())

			var busy *ocfpBusyError
			require.ErrorAs(t, err, &busy)
			assert.Equal(t, workerunit.BusyJob, busy.reason)
			assert.Empty(t, out.String(), "the worker's setup says it in its own words")
			assert.Regexp(t, `ocfp_swap "[^"]+" \S+ yes`, strings.Join(mock.commands, "\n"))

			m, mock, _ = busyManager(nil)
			require.NoError(t, m.setupOCFPCLI(context.Background()))
			assert.Regexp(t, `ocfp_swap "[^"]+" \S+ no`, strings.Join(mock.commands, "\n"))
		})
	}
}

// Two inits at once upload to different files.
func TestUploadOCFPBinary_NeverSharesItsUpload(t *testing.T) {
	bin := buildProbeBinary(t, false, "")
	t.Setenv("OCFP_CLI_SOURCE", "local")
	t.Setenv("OCFP_BINARY_PATH", bin)

	m, mock, _ := busyManager(nil)
	require.NoError(t, m.setupOCFPCLI(context.Background()))
	require.NoError(t, m.setupOCFPCLI(context.Background()))

	require.Len(t, mock.remotes, 2)
	assert.NotEqual(t, mock.remotes[0], mock.remotes[1])

	digest, err := calculateFileSHA256(bin)
	require.NoError(t, err)

	joined := strings.Join(mock.commands, "\n")
	for _, want := range append(mock.remotes, digest) {
		assert.Contains(t, joined, want)
	}
}

// A rename that isn't synced is reported, and it is no failure.
func TestSwapOCFP_WarnsWhenTheRenameIsNotSynced(t *testing.T) {
	m, _, logs := releaseInstallManager(false)
	m.sshClient = &ocfpCLIMockSSHClient{answer: func(string) string { return provision.OCFPUnsyncedMarker + "\n" }}

	require.NoError(t, m.swapOCFP(context.Background(), "true", "x"))
	assert.Equal(t, 1, logs.FilterMessageSnippet("couldn't sync the change to disk").Len())
}

// Beside a running job, the bastion's ocfp isn't replaced for the worker's
// setup, so a full init leaves the worker alone and goes on, and --worker
// fails.
func TestEnrollWorker_ARunningJobKeepsTheOCFP(t *testing.T) {
	t.Parallel()

	old := workerProbeCLI(true, false, workerunit.SigningRootsShipped, workerDigest)
	rig := func() *workerHarness {
		h := newWorkerHarness(t, old, false).withAddress(testEnrollment(t))
		h.src.updateCLI = func(context.Context) error { return &ocfpBusyError{reason: workerunit.BusyJob} }

		return h
	}

	h := rig()
	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.Equal(t, []string{"probe"}, h.mock.steps)
	assert.Contains(t, h.out.String(), "The bloc worker wasn't updated, because it is running a job.")

	h = rig()
	h.m.options.WorkerOnly = true
	err := h.m.runModeOrPhases(context.Background())
	require.ErrorIs(t, err, errWorkerNotUpdated)
	assert.Equal(t, []string{"probe"}, h.mock.steps)
}
