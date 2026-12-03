//go:build unix

package workerunit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// fakeClock is the service's clock and its sleep. Each sleep moves the
// clock on, and runs the hook, which stands in for what happens on the
// bastion while the service waits.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
	hook   func()
	limit  int
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.sleeps = append(c.sleeps, d)
	n := len(c.sleeps)
	hook := c.hook
	c.mu.Unlock()

	if c.limit > 0 && n > c.limit {
		return errors.New("the test's sleep limit ran out")
	}

	if hook != nil {
		hook()
	}

	return ctx.Err()
}

// fakeBus answers each ask with the next scripted answer, the last one
// repeating, and serves one release.
type fakeBus struct {
	t       *testing.T
	answers []enroll.Answer
	asks    int
	opens   int
	// openErr fails the next opens with these errors, in turn.
	openErr  []error
	release  *fakeRelease
	seed     []byte
	requests map[string]bool
}

func (b *fakeBus) Ask(_ context.Context, l Link, body []byte, request string) (enroll.Answer, error) {
	b.asks++

	require.Equal(b.t, b.seed, l.Seed, "the service connects with the install key's seed")
	require.NotEmpty(b.t, body)

	b.requests[request] = true

	i := min(b.asks-1, len(b.answers)-1)
	a := b.answers[i]
	a.Request = request

	return a, nil
}

func (b *fakeBus) OpenRelease(_ context.Context, _ Link, worker, credential string) (Release, error) {
	b.opens++

	require.Equal(b.t, "w-0001", worker)
	require.Equal(b.t, "the install credential", credential)

	if len(b.openErr) > 0 {
		err := b.openErr[0]
		b.openErr = b.openErr[1:]

		return nil, err
	}

	return b.release, nil
}

type fakeRelease struct {
	r        testRelease
	refusal  *enroll.ReleaseRefusal
	chunks   int
	statuses []enroll.StatusRequest
	// lose fails the read of a chunk index as a closed connection does,
	// as many times as it holds for that index.
	lose map[int]int
	// limited refuses the read of a chunk index as over the rate limit,
	// as many times as it holds for that index.
	limited   map[int]int
	manifests int
	// now, when set, stamps each chunk read in chunkAt.
	now     func() time.Time
	chunkAt []time.Time
}

func (f *fakeRelease) Manifest(context.Context) (enroll.ManifestAnswer, error) {
	f.manifests++

	if f.refusal != nil {
		return enroll.ManifestAnswer{Refusal: f.refusal}, nil
	}

	set := f.r.set

	return enroll.ManifestAnswer{Set: &set}, nil
}

func (f *fakeRelease) Chunk(_ context.Context, r enroll.ChunkRequest) (enroll.ChunkAnswer, error) {
	f.chunks++

	if f.now != nil {
		f.chunkAt = append(f.chunkAt, f.now())
	}

	if f.lose[r.Index] > 0 {
		f.lose[r.Index]--

		return enroll.ChunkAnswer{}, busError(nil, nats.ErrConnectionClosed)
	}

	if f.limited[r.Index] > 0 {
		f.limited[r.Index]--

		return enroll.ChunkAnswer{Refusal: &enroll.ReleaseRefusal{Code: enroll.CodeReleaseRateLimited}}, nil
	}

	data := f.r.binaries[r.Arch]
	off := r.Index * testChunk

	return enroll.ChunkAnswer{
		Version: r.Version, Arch: r.Arch, Index: r.Index,
		Chunk: data[off:min(off+testChunk, len(data))],
	}, nil
}

func (f *fakeRelease) Status(_ context.Context, r enroll.StatusRequest) (enroll.StatusAnswer, error) {
	f.statuses = append(f.statuses, r)

	return enroll.StatusAnswer{}, nil
}

func (f *fakeRelease) Close() {}

// readRecorder records every path the service reads.
type readRecorder struct {
	mu    sync.Mutex
	paths []string
}

func (r *readRecorder) Read(dir, name string, limit int64) ([]byte, error) {
	r.mu.Lock()
	r.paths = append(r.paths, filepath.Join(dir, name))
	r.mu.Unlock()

	return enroll.ReadNoFollow(dir, name, limit)
}

// requireNeverRead checks the service read none of the root-only
// files: the pending directory, the host private key, and root's await
// copies.
func (r *readRecorder) requireNeverRead(t *testing.T, h *harness) {
	t.Helper()

	r.mu.Lock()
	defer r.mu.Unlock()

	require.NotEmpty(t, r.paths)

	for _, p := range r.paths {
		for _, banned := range []string{PendingDir, HostPrivateKeyPath, AwaitRootDir, "/etc/ssh"} {
			assert.False(t, strings.HasPrefix(p, h.path(banned)), "the service read %s", p)
		}

		assert.NotEqual(t, workerSeedFile, filepath.Base(p), "the service read the worker key's seed")
	}
}

func approved(at time.Time) enroll.Answer {
	exp := at.Add(10 * time.Minute)

	return enroll.Answer{
		State: enroll.StateApproved, Verdict: enroll.VerdictMatch, WorkerID: "w-0001",
		Credential: "the install credential", ExpiresAt: &exp,
	}
}

type serviceRig struct {
	h     *harness
	r     testRelease
	bus   *fakeBus
	rel   *fakeRelease
	clock *fakeClock
	reads *readRecorder
	svc   *Service
}

// newServiceRig prepares a bastion and a service whose bus answers with
// answers, and whose sleeps run the install job once a download is
// staged, as the install path unit would.
func newServiceRig(t *testing.T, answers ...enroll.Answer) *serviceRig {
	t.Helper()

	h := newHarness(t)
	h.prepared()
	h.makeWorkerDir()

	rig := &serviceRig{h: h, r: newRelease(t, releaseSpec{}), reads: &readRecorder{}}
	rig.rel = &fakeRelease{r: rig.r}
	rig.clock = &fakeClock{now: testNow, limit: 200}
	rig.bus = &fakeBus{
		t: t, answers: answers, release: rig.rel,
		seed: []byte(strings.TrimSpace(string(h.read(StateDir + "/" + installSeedFile)))), requests: map[string]bool{},
	}
	rig.svc = &Service{
		Layout: h.host.Layout, Bus: rig.bus, Roots: rig.r.roots, Arch: testArch,
		Now: rig.clock.Now, Sleep: rig.clock.Sleep, Log: h.log, Read: rig.reads.Read,
		Rand: func() float64 { return 0.5 },
	}

	return rig
}

// installOnReady runs the install job when the staged ready file names
// an attempt the job has not run yet.
func (rig *serviceRig) installOnReady(t *testing.T) {
	t.Helper()

	ran := map[string]bool{}

	rig.clock.hook = func() {
		b, err := os.ReadFile(rig.h.path(StagingDir + "/" + readyFile))
		if err != nil || ran[string(b)] {
			return
		}

		ran[string(b)] = true

		_, _ = rig.h.host.Install(context.Background(), rig.r.roots, testArch)
	}
}

func TestService_EnrollsAndInstalls(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t,
		enroll.Answer{State: enroll.StatePending},
		enroll.Answer{State: enroll.StateRefused, Refusal: &enroll.Refusal{Code: enroll.CodePendingFull}},
		approved(testNow.Add(time.Minute)),
	)
	rig.installOnReady(t)

	require.NoError(t, rig.svc.Run(context.Background()))
	assert.Equal(t, 0, ExitStatus(nil))

	assert.Equal(t, 3, rig.bus.asks)
	assert.Len(t, rig.bus.requests, 1, "every ask sends the one prepared request")
	assert.Equal(t, 4, rig.rel.chunks, "the binary is read in its four chunks")
	require.NotEmpty(t, rig.rel.statuses)
	assert.Equal(t, time.UTC, rig.rel.statuses[0].Clock.Location())

	assert.Equal(t, rig.r.binaries[testArch], rig.h.read(BinaryPath))
	assert.Contains(t, rig.h.sys.callList(), "systemctl enable --now "+workerUnit(t))
	assert.False(t, rig.h.exists(PendingDir))
	assert.False(t, rig.h.exists(StateDir))

	rig.reads.requireNeverRead(t, rig.h)
}

// A refused install stages the download again with a new attempt, which
// triggers the job again.
func TestService_StagesAgainAfterARefusedInstall(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))

	first := true

	rig.clock.hook = func() {
		b, err := os.ReadFile(rig.h.path(StagingDir + "/" + readyFile))
		if err != nil {
			return
		}

		attempt := strings.TrimSpace(string(b))
		if first && attempt == "1" {
			first = false

			require.NoError(t, writeStatusFile(rig.h.path(InstallStatusPath),
				InstallStatus{Attempt: "1", Code: enroll.CodeDigestMismatch, At: testNow}))

			return
		}

		if attempt == "2" && rig.h.exists(PendingDir) {
			_, _ = rig.h.host.Install(context.Background(), rig.r.roots, testArch)
		}
	}

	require.NoError(t, rig.svc.Run(context.Background()))
	assert.Equal(t, 2, rig.bus.asks)
	assert.True(t, rig.h.exists(BinaryPath))
	assert.Equal(t, "2", rig.h.installStatus().Attempt)
}

func TestService_StopsWhenRemoved(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, enroll.Answer{State: enroll.StatePending}, enroll.Answer{State: enroll.StateRemoved})

	err := rig.svc.Run(context.Background())
	require.ErrorIs(t, err, ErrRemoved)
	assert.Equal(t, ExitStopped, ExitStatus(err))
	assert.Equal(t, 2, rig.bus.asks)
	assert.Equal(t, PhaseRemoved, rig.svc.status.Phase)
}

func TestService_StopsWhenAlreadyEnrolled(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, enroll.Answer{State: enroll.StateRefused, Refusal: &enroll.Refusal{Code: enroll.CodeAlreadyEnrolled}})

	require.NoError(t, rig.svc.Run(context.Background()))
	assert.Equal(t, 1, rig.bus.asks)
}

func TestService_StopsWhenTheWorkerIsRevoked(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))
	rig.rel.refusal = &enroll.ReleaseRefusal{Code: enroll.CodeWorkerRevoked}

	err := rig.svc.Run(context.Background())
	require.ErrorIs(t, err, ErrRemoved)
	assert.Equal(t, ExitStopped, ExitStatus(err))
	assert.False(t, rig.h.exists(StagingDir+"/"+readyFile))
}

func TestService_NotConfigured(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))
	require.NoError(t, os.Remove(rig.h.path(EnrollmentPath)))

	err := rig.svc.Run(context.Background())
	require.ErrorIs(t, err, ErrNotConfigured)
	assert.Equal(t, ExitNotConfigured, ExitStatus(err))
	assert.Equal(t, 0, rig.bus.asks)
}

// A refused credential asks again at once for a fresh one, and a second
// refusal in a row waits out the backoff first.
func TestService_AsksAgainWhenTheCredentialIsRefused(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))
	rig.bus.openErr = []error{ErrCredentialRefused, ErrCredentialRefused}
	rig.installOnReady(t)

	require.NoError(t, rig.svc.Run(context.Background()))
	assert.Equal(t, 3, rig.bus.asks)
	assert.Equal(t, 3, rig.bus.opens)
	require.GreaterOrEqual(t, len(rig.clock.sleeps), 2)
	assert.Equal(t, time.Duration(0), rig.clock.sleeps[0], "the first refusal asks again at once")
	assert.Positive(t, rig.clock.sleeps[1], "the second refusal in a row backs off")
}

// The service refuses a manifest set that does not verify, and never
// stages it.
func TestService_RefusesASetThatDoesNotVerify(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))
	rig.rel.r = newRelease(t, releaseSpec{manifestKey: seededKey(99)})
	rig.clock.limit = 5

	err := rig.svc.Run(context.Background())
	require.Error(t, err)
	assert.False(t, rig.h.exists(StagingDir+"/"+readyFile))
	assert.Equal(t, enroll.CodeSignatureInvalid, rig.svc.status.Code)
}

// A release read whose connection the bus closed connects again at once
// under the same credential, and the fetch goes on from the chunk it
// lost, with no wait and no new ask.
func TestService_ConnectsAgainWhenTheBusClosesTheRead(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))
	rig.rel.lose = map[int]int{2: 1}
	rig.installOnReady(t)

	require.NoError(t, rig.svc.Run(context.Background()))
	assert.Equal(t, 1, rig.bus.asks, "the credential the read holds serves it again")
	assert.Equal(t, 2, rig.bus.opens, "the read connects again")
	assert.Equal(t, 5, rig.rel.chunks, "the fetch reads the lost chunk again and no other")
	assert.NotContains(t, rig.clock.sleeps, retryWait(), "the read connects again without the fetch backoff")
	assert.Equal(t, rig.r.binaries[testArch], rig.h.read(BinaryPath))
}

// A second closed connection in a row waits out the fetch backoff
// before it connects again, so a bus that closes every connection is
// never asked in a tight loop.
func TestService_BacksOffWhenTheBusClosesTheReadAgain(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))
	rig.rel.lose = map[int]int{1: 2}
	rig.installOnReady(t)

	require.NoError(t, rig.svc.Run(context.Background()))
	assert.Equal(t, 1, rig.bus.asks)
	assert.Equal(t, 3, rig.bus.opens)
	assert.Contains(t, rig.clock.sleeps, retryWait(), "the second loss in a row backs off")
}

// retryWait is the fetch backoff's first wait under the rig's jitter.
func retryWait() time.Duration {
	b := enroll.FetchBackoff()
	b.Rand = func() float64 { return 0.5 }

	return b.Next()
}

// The service paces its chunk reads under the managing system's limit
// of sixteen a second for each worker.
func TestService_PacesTheChunkReads(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))
	rig.rel.now = rig.clock.Now
	rig.installOnReady(t)

	require.NoError(t, rig.svc.Run(context.Background()))
	require.Len(t, rig.rel.chunkAt, 4)

	for i := 1; i < len(rig.rel.chunkAt); i++ {
		gap := rig.rel.chunkAt[i].Sub(rig.rel.chunkAt[i-1])
		assert.GreaterOrEqual(t, gap, time.Second/16, "chunk %d followed chunk %d too soon", i, i-1)
	}
}

// A chunk the rate limit held back is read again after a backoff that
// doubles, under the same manifest, and the fetch goes on from it.
func TestService_BacksOffARateLimitedChunk(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))
	rig.rel.limited = map[int]int{1: 2}
	rig.installOnReady(t)

	require.NoError(t, rig.svc.Run(context.Background()))
	assert.Equal(t, 1, rig.rel.manifests, "a rate-limited chunk never starts the read over")
	assert.Equal(t, 6, rig.rel.chunks, "the held-back chunk is read three times and the others once")
	assert.Equal(t, rig.r.binaries[testArch], rig.h.read(BinaryPath))

	var waits []time.Duration

	for _, d := range rig.clock.sleeps {
		if d >= 500*time.Millisecond && d < installPoll {
			waits = append(waits, d)
		}
	}

	require.Len(t, waits, 2)
	assert.Less(t, waits[0], waits[1], "the second wait is longer")
	assert.Less(t, waits[1], retryWait(), "the chunk is read again sooner than the whole read")
}

// The install job stops the enrollment service with `systemctl disable
// --now` once it has installed the worker. The service then ends with
// no error, so it exits 0 and systemd records the unit as stopped, not
// failed.
func TestService_EndsCleanlyWhenTheInstallStopsIt(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, approved(testNow))
	rig.installOnReady(t)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	install := rig.clock.hook
	rig.clock.hook = func() {
		install()

		if !rig.h.exists(PendingDir) {
			cancel()
		}
	}

	err := rig.svc.Run(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, ExitStatus(err))
	assert.Equal(t, rig.r.binaries[testArch], rig.h.read(BinaryPath))
}

// A stop on request while the request waits for a person ends the
// service with no error as well, because nothing failed.
func TestService_EndsCleanlyWhenStoppedWhilePending(t *testing.T) {
	t.Parallel()

	rig := newServiceRig(t, enroll.Answer{State: enroll.StatePending})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	rig.clock.hook = cancel

	err := rig.svc.Run(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, rig.bus.asks)
	assert.Contains(t, rig.h.log.String(), "stopped on request")
}
