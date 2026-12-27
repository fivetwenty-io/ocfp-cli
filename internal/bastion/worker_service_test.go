package bastion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

const (
	workerBloc = "ocfp-lab-drgao"

	workerHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl root@bastion"
)

// testEnrollment is the enrollment address vector the open package ships.
func testEnrollment(t *testing.T) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("..", "..", "enroll", "testdata", "address.txt"))
	require.NoError(t, err)

	return strings.TrimSpace(string(b))
}

// otherEnrollment is a valid address for another org.
func otherEnrollment(t *testing.T) string {
	t.Helper()

	a, err := enroll.ParseAddress(testEnrollment(t))
	require.NoError(t, err)

	a.Org = "another-org"

	s, err := a.Encode()
	require.NoError(t, err)

	return s
}

// addressPayload is the part of an address after its host, which no
// command, log line, or error may hold.
func addressPayload(address string) string {
	_, payload, _ := strings.Cut(address, "#")

	return payload
}

type workerTransfer struct {
	remote string
	body   []byte
	opts   ssh.TransferOptions
}

// workerMockSSHClient answers the enrollment's commands by name. The
// probe reports what the test sets, prepare and show print what the test
// sets, and so does the update of the worker's files.
type workerMockSSHClient struct {
	t        *testing.T
	probes   []string
	prepared string
	// enroll, when set, prints what prepare does in place of prepared.
	enroll    func() string
	shows     []string
	updated   string
	fail      string
	stderr    string
	names     map[string]string
	commands  []string
	steps     []string
	transfers []workerTransfer
}

func newWorkerMock(t *testing.T, probe string) *workerMockSSHClient {
	t.Helper()

	mock := &workerMockSSHClient{
		t: t, probes: []string{probe}, names: map[string]string{},
		stderr: "sudo: a password is required",
	}

	parsed, err := workerunit.ParseProbe(probe)
	if err != nil {
		parsed = workerunit.Probe{User: "ubuntu", Group: "ubuntu", Home: "/home/ubuntu"}
	}

	add := func(name string, cmd string, err error) {
		require.NoError(t, err, name)

		mock.names[cmd] = name
	}

	cmd, err := workerunit.ProbeCommand(workerBloc)
	add("probe", cmd, err)
	cmd, err = workerunit.UpdateCommand(workerBloc, parsed)
	add("update", cmd, err)
	cmd, err = workerunit.EnrollCommand(workerBloc, true)
	add("enroll", cmd, err)
	cmd, err = workerunit.EnrollCommand(workerBloc, false)
	add("enroll without an address", cmd, err)
	add("show", workerunit.ShowCommand(), nil)

	return mock
}

func (c *workerMockSSHClient) Connect(_ context.Context) error { return nil }

func (c *workerMockSSHClient) TransferFile(_ context.Context, local, remote string, opts ssh.TransferOptions) error {
	body, err := os.ReadFile(local)
	require.NoError(c.t, err)

	c.transfers = append(c.transfers, workerTransfer{remote: remote, body: body, opts: opts})
	c.steps = append(c.steps, "transfer "+filepath.Base(remote))

	return nil
}

func (c *workerMockSSHClient) ExecuteCommand(_ context.Context, cmd string) (*ssh.CommandResult, error) {
	c.commands = append(c.commands, cmd)

	name, ok := c.names[cmd]
	if !ok {
		name = "unknown"
	}

	c.steps = append(c.steps, name)

	if name == c.fail {
		return &ssh.CommandResult{ExitCode: 1, Stderr: c.stderr}, errors.New("exit status 1")
	}

	switch {
	case name == "probe":
		probe := c.probes[0]
		if len(c.probes) > 1 {
			c.probes = c.probes[1:]
		}

		return &ssh.CommandResult{Stdout: probe}, nil
	case strings.HasPrefix(name, "enroll"):
		if c.enroll != nil {
			c.prepared = c.enroll()
		}

		return &ssh.CommandResult{Stdout: workerunit.ChangeMarker + " bloc\n" + c.prepared + "\n"}, nil
	case name == "show":
		show := `{"prepared":{"bloc":"","request":"","fingerprint":"","confirmation":"","link":""},` +
			`"status":{"phase":"pending","answers":1,"at":"2026-11-29T10:00:00Z"}}`
		if len(c.shows) > 0 {
			show, c.shows = c.shows[0], c.shows[1:]
		}

		return &ssh.CommandResult{Stdout: show + "\n"}, nil
	case name == "update":
		return &ssh.CommandResult{Stdout: c.updated}, nil
	default:
		return &ssh.CommandResult{}, nil
	}
}

func (c *workerMockSSHClient) CreateTunnel(_ context.Context, _, _ int) error { return nil }

func (c *workerMockSSHClient) Close() error { return nil }

// workerProbe is what a bastion prints, with or without an ocfp that has
// 'worker enroll'.
func workerProbe(enrollCLI bool) string {
	return workerProbeWith(enrollCLI, workerunit.SigningRootsShipped, workerDigest)
}

// workerProbeWith is the probe's output for a bastion whose ocfp names
// roots and has digest.
func workerProbeWith(enrollCLI bool, roots, digest string) string {
	return workerProbeCLI(enrollCLI, true, roots, digest)
}

// workerProbeCLI is the probe's output for a bastion whose ocfp has, or
// lacks, 'worker enroll' and 'worker when-idle'.
func workerProbeCLI(enrollCLI, idleCLI bool, roots, digest string) string {
	cli, idle := "no", "no"
	if enrollCLI {
		cli = "yes"
	}

	if idleCLI {
		idle = "yes"
	}

	return strings.Join([]string{
		"Welcome to the bastion",
		"user=ubuntu",
		"group=ubuntu",
		"home=/home/ubuntu",
		"enroll_cli=" + cli,
		"idle_cli=" + idle,
		"host_key=" + workerHostKey,
		"signing_roots=" + roots,
		"ocfp_digest=" + digest,
		"",
	}, "\n")
}

// workerDigest and otherDigest are sha256 digests of two ocfp builds.
const (
	workerDigest = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	otherDigest  = "60303ae22b998861bce3b28f33eec1be758a213c86c93c076dbe9f558c11c752"
)

const (
	testFingerprint  = "SHA256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU"
	testConfirmation = "K7QX-2MRP"
	testLink         = "https://console.example.com/#/blocs/ocfp-lab-drgao/workers?request=r-0123"
)

// preparedJSON is what prepare prints for a prepared request.
func preparedJSON(t *testing.T) string {
	t.Helper()

	b, err := json.Marshal(workerunit.Shown{Prepared: workerunit.Prepared{
		Bloc: workerBloc, RequestID: "r-0123", Fingerprint: testFingerprint,
		Confirmation: testConfirmation, Link: testLink, Signed: true,
	}})
	require.NoError(t, err)

	return string(b)
}

// shownWith is what show prints once the service has had answers.
func shownWith(t *testing.T, st *workerunit.ServiceStatus) string {
	t.Helper()

	b, err := json.Marshal(workerunit.Shown{Status: st})
	require.NoError(t, err)

	return string(b)
}

type workerHarness struct {
	m      *Manager
	mock   *workerMockSSHClient
	out    *bytes.Buffer
	logs   *observer.ObservedLogs
	env    map[string]string
	src    *enrollmentSources
	peers  atomic.Int32
	own    []workerunit.Candidate
	sleeps atomic.Int32
	cli    atomic.Int32
	want   ocfpWant
}

func newWorkerHarness(t *testing.T, probe string, dryRun bool) *workerHarness {
	t.Helper()

	core, logs := observer.New(zapcore.DebugLevel)
	out := &bytes.Buffer{}
	mock := newWorkerMock(t, probe)
	mock.prepared = preparedJSON(t)

	m := newMinimalManager(newBaseConfig(workerBloc, "pve"))
	m.log = zap.New(core).Sugar()
	m.sshClient = mock
	m.options = &ProvisioningOptions{DryRun: dryRun, ProgressOut: out}

	h := &workerHarness{
		m: m, mock: mock, out: out, logs: logs, env: map[string]string{},
		want: ocfpWant{Roots: workerunit.SigningRootsShipped},
	}
	h.src = &enrollmentSources{
		getenv:       func(k string) string { return h.env[k] },
		dataHome:     t.TempDir(),
		userSettings: filepath.Join(t.TempDir(), "config.yml"),
		peers: func(context.Context) []workerunit.Candidate {
			h.peers.Add(1)

			return nil
		},
		own: func(context.Context) []workerunit.Candidate {
			return h.own
		},
		updateCLI: func(context.Context) error {
			h.cli.Add(1)

			return nil
		},
		wantCLI: func(context.Context) (ocfpWant, error) {
			return h.want, nil
		},
		sleep: func(context.Context, time.Duration) error {
			h.sleeps.Add(1)

			return nil
		},
		answerWait: 5,
	}
	m.enrollment = h.src

	return h
}

// withAddress sets the address the way the command on the bloc's Workers
// tab does, in the environment.
func (h *workerHarness) withAddress(address string) *workerHarness {
	h.env[config.EnvWorkerEnrollment] = address

	return h
}

// record keeps address as the workstation's record for bloc.
func (h *workerHarness) record(t *testing.T, bloc, address string) {
	t.Helper()

	require.NoError(t, workerunit.WriteRecord(h.src.dataHome, bloc, address))
}

// assertNoAddress checks that the address reached no command, log line,
// or error. Only the uploaded file and the operator's own record hold it.
func assertNoAddress(t *testing.T, h *workerHarness, address string, err error) {
	t.Helper()

	payload := addressPayload(address)
	require.NotEmpty(t, payload)

	for _, cmd := range h.mock.commands {
		assert.NotContains(t, cmd, payload)
	}

	for _, entry := range h.logs.All() {
		line := entry.Message

		for k, v := range entry.ContextMap() {
			line += " " + k + "=" + jsonString(t, v)
		}

		assert.NotContains(t, line, payload)
	}

	assert.NotContains(t, h.out.String(), payload)

	if err != nil {
		assert.NotContains(t, err.Error(), payload)
	}
}

func jsonString(t *testing.T, v any) string {
	t.Helper()

	b, err := json.Marshal(v)
	require.NoError(t, err)

	return string(b)
}

// freshEnrollSteps are the steps the enrollment takes on a bastion with
// an address and an ocfp that has 'worker enroll'.
var freshEnrollSteps = []string{
	"probe",
	"update",
	"transfer .enrollment.upload",
	"enroll",
	"show",
}

func TestPhaseLists_InstallTheWorkerAfterTheBootUnitAndBeforeTheHealthCheck(t *testing.T) {
	t.Parallel()

	m := newMinimalManager(newBaseConfig("bloc1", "aws"))

	for list, names := range map[string][]string{
		"sequential": sequentialPhaseNameOrder(m),
		"parallel":   parallelModePhaseNameOrder(m),
		"local":      localPhaseNameOrder(m),
	} {
		worker := indexOf(names, "worker_service")
		require.NotEqual(t, -1, worker, "%s list is missing worker_service", list)
		assert.Less(t, indexOf(names, "vault_boot_unit"), worker, "%s list installs the worker after vault_boot_unit", list)
		assert.Less(t, worker, indexOf(names, "health_check"), "%s list installs the worker before health_check", list)
		assert.Less(t, indexOf(names, "genesis_secrets_providers"), worker,
			"%s list installs the worker once ocfp is configured", list)
	}
}

func TestEnrollWorker_FreshBastion(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)
	h := newWorkerHarness(t, workerProbe(true), false).withAddress(address)
	h.mock.shows = []string{shownWith(t, &workerunit.ServiceStatus{Phase: workerunit.PhasePending, Answers: 1})}

	err := h.m.installWorkerService(context.Background())
	require.NoError(t, err)
	assert.Equal(t, freshEnrollSteps, h.mock.steps)

	require.Len(t, h.mock.transfers, 1)
	tr := h.mock.transfers[0]
	upload, err := workerunit.EnrollmentUploadPath(workerBloc)
	require.NoError(t, err)
	assert.Equal(t, upload, tr.remote)
	assert.Equal(t, address+"\n", string(tr.body))
	assert.True(t, tr.opts.Secret, "the address travels only as a file, never in a command line")
	assert.True(t, tr.opts.Verify)

	out := h.out.String()
	for _, want := range []string{testFingerprint, testConfirmation, testLink, "waiting for a person to approve it"} {
		assert.Contains(t, out, want)
	}

	kept, err := os.ReadFile(filepath.Join(h.src.dataHome, workerBloc, workerunit.RecordFile))
	require.NoError(t, err)
	assert.Equal(t, address+"\n", string(kept), "the workstation keeps a record of the address it wrote")

	assert.Zero(t, h.cli.Load(), "an ocfp that has 'worker enroll' is not replaced")
	assertNoAddress(t, h, address, nil)
}

// The bootstrap waits a short while for the service's first answer and
// prints it, and it says so when none came in time.
func TestEnrollWorker_WaitsForTheFirstAnswer(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false).withAddress(testEnrollment(t))
	empty := shownWith(t, nil)
	h.mock.shows = []string{empty, empty, shownWith(t, &workerunit.ServiceStatus{
		Phase: workerunit.PhaseRejected, Answers: 1,
	})}

	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.Equal(t, int32(2), h.sleeps.Load())
	assert.Equal(t, 3, countOf(h.mock.steps, "show"))
	assert.Contains(t, h.out.String(), "rejected")

	quiet := newWorkerHarness(t, workerProbe(true), false).withAddress(testEnrollment(t))
	quiet.mock.shows = slices.Repeat([]string{empty}, quiet.src.answerWait)

	require.NoError(t, quiet.m.installWorkerService(context.Background()))
	assert.Equal(t, quiet.src.answerWait, countOf(quiet.mock.steps, "show"), "it stops waiting at its limit")
	assert.Contains(t, quiet.out.String(), "has not had an answer yet")
}

func countOf(steps []string, name string) int {
	n := 0

	for _, s := range steps {
		if s == name {
			n++
		}
	}

	return n
}

// With no address anywhere, the full bootstrap still sets the enrollment
// up, leaves the service stopped, and says where the address comes from.
func TestEnrollWorker_NoAddressLeavesTheServiceStopped(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false)
	h.mock.prepared = `{"prepared":{"bloc":"","request":"","fingerprint":"","confirmation":"","link":""},"noAddress":true}`

	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.Equal(t, []string{"probe", "update", "enroll without an address"}, h.mock.steps)
	assert.Empty(t, h.mock.transfers)
	assert.Equal(t, int32(1), h.peers.Load(), "the other bastions are asked")

	out := h.out.String()
	assert.Contains(t, out, config.EnvWorkerEnrollment)
	assert.Contains(t, out, "bastion.worker.enrollment")
	assert.Contains(t, out, "Workers tab")
	assert.NotContains(t, out, "registration")
	assert.Contains(t, out, "'ocfp init bastion --bloc "+h.m.config.Name+" --worker'",
		"a full init skips a provisioned bastion, so it would not start the service")
	assert.Equal(t, 1, strings.Count(strings.TrimSpace(out), "\n")+1, "one line says where the address comes from")
	assert.NotContains(t, strings.ToLower(out), "bundle")
}

// --worker asks for the enrollment by name, so with no address it
// refuses with a reason, reaches nothing on the bastion, and never falls
// back to a bundle.
func TestWorkerMode_NoAddressRefuses(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false)
	h.m.options.WorkerOnly = true

	err := h.m.runModeOrPhases(context.Background())
	require.ErrorIs(t, err, ErrWorkerModeNoAddress)
	assert.Contains(t, err.Error(), config.EnvWorkerEnrollment)
	assert.Contains(t, err.Error(), "bastion.worker.enrollment")
	assert.Contains(t, err.Error(), "Workers tab")
	assert.NotContains(t, err.Error(), "registration")
	assert.NotContains(t, strings.ToLower(err.Error()), "bundle")
	assert.Empty(t, h.mock.steps, "a refused --worker reaches nothing on the bastion")
	assert.Empty(t, h.mock.transfers)
}

// More than one address means the workstation serves more than one org,
// so the bootstrap refuses to guess.
func TestEnrollWorker_RefusesAmbiguousRecords(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false)
	h.record(t, "ocfp-lab-one", testEnrollment(t))
	h.record(t, "ocfp-lab-two", otherEnrollment(t))

	err := h.m.installWorkerService(context.Background())
	require.ErrorIs(t, err, workerunit.ErrEnrollmentAmbiguous)
	assert.Empty(t, h.mock.steps)
	assertNoAddress(t, h, testEnrollment(t), err)
	assertNoAddress(t, h, otherEnrollment(t), err)
}

// One address that only another bastion holds is used, named by its host
// and the bastion that gave it, and recorded for the next bloc.
func TestEnrollWorker_UsesAndRecordsAPeersAddress(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)
	h := newWorkerHarness(t, workerProbe(true), false)
	h.src.peers = func(context.Context) []workerunit.Candidate {
		return []workerunit.Candidate{{Source: workerunit.SourcePeer, Bloc: "ocfp-lab-one", Raw: address}}
	}

	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.Equal(t, freshEnrollSteps, h.mock.steps)

	a, err := enroll.ParseAddress(address)
	require.NoError(t, err)
	assert.Contains(t, h.out.String(), a.UIHost)
	assert.Contains(t, h.out.String(), "ocfp-lab-one")

	kept, err := os.ReadFile(filepath.Join(h.src.dataHome, workerBloc, workerunit.RecordFile))
	require.NoError(t, err)
	assert.Equal(t, address+"\n", string(kept))
	assertNoAddress(t, h, address, nil)
}

func TestEnrollWorker_RefusesABadSetting(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false).withAddress("https://console.example.com/not-an-address")

	err := h.m.installWorkerService(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), config.EnvWorkerEnrollment)
	assert.Empty(t, h.mock.steps)
}

// A bastion whose worker is installed keeps it, and the bootstrap says
// the enrollment is finished.
func TestEnrollWorker_AnInstalledWorkerIsLeftAlone(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false).withAddress(testEnrollment(t))
	h.mock.prepared = `{"prepared":{"bloc":"","request":"","fingerprint":"","confirmation":"","link":""},"installed":"1.4.0"}`

	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.NotContains(t, h.mock.steps, "show")
	assert.Contains(t, h.out.String(), "1.4.0")
	assert.Contains(t, h.out.String(), "finished")
}

// A bastion whose ocfp predates 'worker enroll' gets the current ocfp
// first, and the bootstrap refuses when it still has none.
func TestEnrollWorker_UpdatesAnOCFPWithNoEnroll(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(false), false).withAddress(testEnrollment(t))
	h.mock.probes = []string{workerProbe(false), workerProbe(true)}

	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.Equal(t, int32(1), h.cli.Load())
	assert.Equal(t, append([]string{"probe"}, freshEnrollSteps...), h.mock.steps)

	stuck := newWorkerHarness(t, workerProbe(false), false).withAddress(testEnrollment(t))

	err := stuck.m.installWorkerService(context.Background())
	require.ErrorIs(t, err, errNoEnrollCLI)
	assert.Equal(t, []string{"probe", "probe"}, stuck.mock.steps, "nothing changes on the bastion")
}

// A bastion whose ocfp trusts other roots than the bloc's trust, or is
// another build than the one the bloc build installs, gets that ocfp
// first, even when it has 'worker enroll'.
func TestEnrollWorker_ReplacesAnOCFPThatDiffers(t *testing.T) {
	t.Parallel()

	lab := ocfpWant{Roots: workerunit.SigningRootsTest, Digest: workerDigest}

	cases := []struct {
		name   string
		want   ocfpWant
		before string
		after  string
	}{
		{
			"a test-root ocfp on a release bloc", ocfpWant{Roots: workerunit.SigningRootsShipped},
			workerProbeWith(true, workerunit.SigningRootsTest, otherDigest),
			workerProbeWith(true, workerunit.SigningRootsShipped, otherDigest),
		},
		{
			"a shipped ocfp on a test bloc", lab,
			workerProbeWith(true, workerunit.SigningRootsShipped, otherDigest),
			workerProbeWith(true, workerunit.SigningRootsTest, workerDigest),
		},
		{
			"another lab build on a test bloc", lab,
			workerProbeWith(true, workerunit.SigningRootsTest, otherDigest),
			workerProbeWith(true, workerunit.SigningRootsTest, workerDigest),
		},
		{
			"an ocfp that names no roots on a release bloc", ocfpWant{Roots: workerunit.SigningRootsShipped},
			workerProbeWith(true, "", otherDigest),
			workerProbeWith(true, "", otherDigest),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newWorkerHarness(t, tc.before, false).withAddress(testEnrollment(t))
			h.want = tc.want
			h.mock.probes = []string{tc.before, tc.after}

			require.NoError(t, h.m.installWorkerService(context.Background()))
			assert.Equal(t, int32(1), h.cli.Load())
			assert.Equal(t, append([]string{"probe", "probe"}, freshEnrollSteps[1:]...), h.mock.steps)
		})
	}
}

// A bastion whose ocfp matches the one the bloc build installs keeps it.
func TestEnrollWorker_KeepsAnOCFPThatMatches(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbeWith(true, workerunit.SigningRootsTest, workerDigest), false).
		withAddress(testEnrollment(t))
	h.want = ocfpWant{Roots: workerunit.SigningRootsTest, Digest: workerDigest}

	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.Zero(t, h.cli.Load())
}

// The bootstrap refuses, before anything on the bastion changes, when the
// update leaves an ocfp that still differs, or when the bloc build can't
// settle which ocfp it installs.
func TestEnrollWorker_RefusesAnOCFPThatStillDiffers(t *testing.T) {
	t.Parallel()

	lab := workerProbeWith(true, workerunit.SigningRootsTest, otherDigest)

	h := newWorkerHarness(t, lab, false).withAddress(testEnrollment(t))
	h.want = ocfpWant{Roots: workerunit.SigningRootsTest, Digest: workerDigest}

	err := h.m.installWorkerService(context.Background())
	require.Error(t, err)
	assert.Equal(t, CodeOCFPCLITrustMismatch, sigchain.CodeOf(err))
	assert.Contains(t, err.Error(), "digest")
	assert.Equal(t, []string{"probe", "probe"}, h.mock.steps, "nothing changes on the bastion")

	shipped := newWorkerHarness(t, lab, false).withAddress(testEnrollment(t))

	err = shipped.m.installWorkerService(context.Background())
	require.Error(t, err)
	assert.Equal(t, CodeOCFPCLITrustMismatch, sigchain.CodeOf(err))
	assert.Contains(t, err.Error(), "test signing roots")

	unsettled := newWorkerHarness(t, lab, false).withAddress(testEnrollment(t))
	unsettled.src.wantCLI = func(context.Context) (ocfpWant, error) {
		return ocfpWant{}, &sigchain.Error{Code: CodeOCFPCLILabCheckoutMissing, Detail: "no checkout"}
	}

	err = unsettled.m.installWorkerService(context.Background())
	require.Error(t, err)
	assert.Equal(t, CodeOCFPCLILabCheckoutMissing, sigchain.CodeOf(err))
	assert.Zero(t, unsettled.cli.Load())
	assert.Equal(t, []string{"probe"}, unsettled.mock.steps)
}

// With a job running, a full init leaves the worker as it was, goes on
// with the rest of its work, and says why and what to run later.
func TestEnrollWorker_ARunningJobLeavesTheWorkerAlone(t *testing.T) {
	t.Parallel()

	for busy, why := range map[string]string{
		workerunit.BusyLine(workerunit.ErrWorkerBusy): "The bloc worker wasn't updated, because it is running a job. " +
			"Run 'ocfp init bastion --bloc " + workerBloc + " --worker' when the job has ended.\n",
		workerunit.BusyLine(workerunit.ErrUpgradeRunning): "The bloc worker wasn't updated, because an upgrade of it is running. " +
			"Run 'ocfp init bastion --bloc " + workerBloc + " --worker' when the upgrade has ended.\n",
	} {
		h := newWorkerHarness(t, workerProbe(true), false).withAddress(testEnrollment(t))
		h.mock.updated = busy + "\n"

		require.NoError(t, h.m.installWorkerService(context.Background()), "the rest of the init goes on")
		assert.Equal(t, []string{"probe", "update"}, h.mock.steps, "nothing else reaches the worker")
		assert.Empty(t, h.mock.transfers)
		assert.Equal(t, why, h.out.String())
		assert.Equal(t, 1, h.logs.FilterMessageSnippet("The bloc worker wasn't updated").Len())

		_, err := os.Stat(filepath.Join(h.src.dataHome, workerBloc, workerunit.RecordFile))
		require.ErrorIs(t, err, os.ErrNotExist, "the address did not reach the bastion, so no record says that it did")
	}
}

// --worker asks for nothing but the worker's setup, so beside a running
// job it fails with the same words.
func TestWorkerMode_ARunningJobRefuses(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false).withAddress(testEnrollment(t))
	h.m.options.WorkerOnly = true
	h.mock.updated = workerunit.BusyLine(workerunit.ErrWorkerBusy) + "\n"

	err := h.m.runModeOrPhases(context.Background())
	require.ErrorIs(t, err, errWorkerNotUpdated)
	assert.Contains(t, err.Error(), "because it is running a job")
	assert.Contains(t, err.Error(), "when the job has ended")
	assert.Equal(t, []string{"probe", "update"}, h.mock.steps)
}

// A check for a running job that fails is no answer, so the init fails as
// an upgrade does and says what the bastion said.
func TestEnrollWorker_AnUnreadableLockFails(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false).withAddress(testEnrollment(t))
	h.mock.fail = "update"
	h.mock.stderr = "checking for a running job, so nothing changed: the store is unsafe"

	err := h.m.installWorkerService(context.Background())
	require.Error(t, err)
	require.NotErrorIs(t, err, errWorkerNotUpdated)
	assert.Contains(t, err.Error(), h.mock.stderr)
	assert.Equal(t, []string{"probe", "update"}, h.mock.steps)
}

// A bastion whose ocfp can't check for a running job gets the current
// ocfp first, and the bootstrap refuses when it still can't.
func TestEnrollWorker_UpdatesAnOCFPWithNoWhenIdle(t *testing.T) {
	t.Parallel()

	old := workerProbeCLI(true, false, workerunit.SigningRootsShipped, workerDigest)

	h := newWorkerHarness(t, old, false).withAddress(testEnrollment(t))
	h.mock.probes = []string{old, workerProbe(true)}

	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.Equal(t, int32(1), h.cli.Load())
	assert.Equal(t, append([]string{"probe"}, freshEnrollSteps...), h.mock.steps)

	stuck := newWorkerHarness(t, old, false).withAddress(testEnrollment(t))

	err := stuck.m.installWorkerService(context.Background())
	require.ErrorIs(t, err, errNoWhenIdleCLI)
	assert.Equal(t, []string{"probe", "probe"}, stuck.mock.steps, "nothing changes on the bastion")
}

func TestEnrollWorker_AFailedStepReportsItsOutput(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)
	h := newWorkerHarness(t, workerProbe(true), false).withAddress(address)
	h.mock.fail = "enroll"

	err := h.m.installWorkerService(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sudo: a password is required")
	assertNoAddress(t, h, address, err)
}

func TestEnrollWorker_RefusesABastionWithNoEd25519HostKey(t *testing.T) {
	t.Parallel()

	probe := strings.Replace(workerProbe(true), "host_key="+workerHostKey, "host_key=", 1)
	h := newWorkerHarness(t, probe, false).withAddress(testEnrollment(t))

	err := h.m.installWorkerService(context.Background())
	require.ErrorIs(t, err, workerunit.ErrNoHostKey)
	assert.Equal(t, []string{"probe"}, h.mock.steps, "nothing is changed on a bastion that cannot sign")
}

// A dry run finds and checks the address on this machine, asks no other
// bastion, and reaches nothing on this one.
func TestEnrollWorker_DryRunChangesNothing(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)
	h := newWorkerHarness(t, workerProbe(true), true).withAddress(address)

	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.Empty(t, h.mock.steps)
	assert.Zero(t, h.peers.Load())
	assert.Positive(t, h.logs.FilterMessageSnippet("DRY RUN: Would set up the bloc worker's enrollment").Len())
	assertNoAddress(t, h, address, nil)

	_, err := os.Stat(filepath.Join(h.src.dataHome, workerBloc, workerunit.RecordFile))
	require.ErrorIs(t, err, os.ErrNotExist, "a dry run keeps no record")

	bad := newWorkerHarness(t, workerProbe(true), true).withAddress("https://console.example.com/not-an-address")
	require.Error(t, bad.m.installWorkerService(context.Background()), "a dry run refuses an address the real run would")

	named := newWorkerHarness(t, workerProbe(true), true).withAddress(address)
	named.m.config.Name = "drybloc"
	named.m.options.WorkerOnly = true
	require.Error(t, named.m.runModeOrPhases(context.Background()), "a dry run refuses a bloc name the real run would")
}

// A bloc whose name can't enroll a worker skips the enrollment in a full
// bootstrap, and --worker, which asks for it by name, refuses.
func TestEnrollWorker_SkipsABlocNameThatCannotEnroll(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false).withAddress(testEnrollment(t))
	h.m.config.Name = "bloc1"

	require.NoError(t, h.m.installWorkerService(context.Background()))
	assert.Empty(t, h.mock.steps)
	assert.Contains(t, h.out.String(), "skipped")

	h.m.options.WorkerOnly = true
	require.Error(t, h.m.runModeOrPhases(context.Background()))
	assert.Empty(t, h.mock.steps)
}

func TestDryRunStep_ChecksTheEnrollment(t *testing.T) {
	t.Parallel()

	m := newMinimalManager(newBaseConfig(workerBloc, "pve"))
	assert.NotNil(t, m.dryRunStep("worker_service"))
}

// The peer read asks every other bloc's bastion once, each under its own
// time limit, and passes over one that can't be read.
func TestCollectPeers(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)

	var (
		mu    sync.Mutex
		asked []string
	)

	read := func(ctx context.Context, bloc string) (string, error) {
		_, ok := ctx.Deadline()
		require.True(t, ok, "each bastion is read under a time limit")

		mu.Lock()
		asked = append(asked, bloc)
		mu.Unlock()

		switch bloc {
		case "ocfp-lab-down":
			return "", errors.New("no route to host")
		case "ocfp-lab-empty":
			return "", nil
		default:
			return address, nil
		}
	}

	m := newMinimalManager(newBaseConfig(workerBloc, "pve"))
	names := []string{"ocfp-lab-down", workerBloc, "ocfp-lab-empty", "ocfp-lab-one", "ocfp-lab-two"}

	got := m.collectPeers(context.Background(), names, read)

	slices.Sort(asked)
	assert.Equal(t, []string{"ocfp-lab-down", "ocfp-lab-empty", "ocfp-lab-one", "ocfp-lab-two"}, asked, "never this bloc's own")
	assert.Equal(t, []workerunit.Candidate{
		{Source: workerunit.SourcePeer, Bloc: "ocfp-lab-one", Raw: address},
		{Source: workerunit.SourcePeer, Bloc: "ocfp-lab-two", Raw: address},
	}, got)
}

func TestPeerAddress(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)

	got, err := peerAddress("Welcome to the bastion\n" + address + "\n\n")
	require.NoError(t, err)
	assert.Equal(t, address, got)

	got, err = peerAddress("")
	require.NoError(t, err)
	assert.Empty(t, got)

	_, err = peerAddress(strings.Repeat("x", enroll.MaxAddress+1))
	require.Error(t, err)
}

// With no config file to list blocs from, there are no peers to ask.
func TestConfigPeers_NoSourcePath(t *testing.T) {
	t.Parallel()

	m := newMinimalManager(newBaseConfig(workerBloc, "pve"))
	assert.Empty(t, m.configPeers(context.Background()))
}

// With no flag, variable, config, record, or other bastion naming an
// address, --worker uses the enrollment file its own bastion holds.
func TestWorkerMode_UsesOwnBastionAddress(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)

	h := newWorkerHarness(t, workerProbe(true), false)
	h.m.options.WorkerOnly = true
	h.own = []workerunit.Candidate{{Source: workerunit.SourceOwnBastion, Bloc: workerBloc, Raw: address}}

	require.NoError(t, h.m.runModeOrPhases(context.Background()))
	assert.Len(t, h.mock.transfers, 1, "the address is uploaded as a file")
	assertNoAddress(t, h, address, nil)
}

// A configured address still beats the bastion's own file.
func TestWorkerMode_SettingBeatsOwnBastionAddress(t *testing.T) {
	t.Parallel()

	address := testEnrollment(t)

	h := newWorkerHarness(t, workerProbe(true), false).withAddress(address)
	h.m.options.WorkerOnly = true
	h.own = []workerunit.Candidate{{Source: workerunit.SourceOwnBastion, Bloc: workerBloc, Raw: "not-an-address"}}

	require.NoError(t, h.m.runModeOrPhases(context.Background()))
}

// The refusal names the environment variable and the config key.
func TestWorkerMode_NoAddressRefusalNamesSettings(t *testing.T) {
	t.Parallel()

	h := newWorkerHarness(t, workerProbe(true), false)
	h.m.options.WorkerOnly = true

	err := h.m.runModeOrPhases(context.Background())
	require.ErrorIs(t, err, ErrWorkerModeNoAddress)
	assert.Contains(t, err.Error(), config.EnvWorkerEnrollment)
	assert.Contains(t, err.Error(), workerunit.EnrollmentPath)
}
