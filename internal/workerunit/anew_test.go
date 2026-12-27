//go:build unix

package workerunit

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// The calls a new request makes once it is signed: it stops what could use
// or install the old one, and then starts the service with the new one.
var (
	stopCalls  = []string{"systemctl stop " + InstallPathUnit + " " + EnrollUnit, "systemctl stop " + InstallServiceUnit}
	startCalls = []string{
		"systemctl enable --now " + InstallPathUnit, "systemctl enable " + EnrollUnit, "systemctl restart " + EnrollUnit,
	}
	backCalls = []string{"systemctl start " + InstallPathUnit + " " + EnrollUnit}
)

// noOld fails a test in which a new request says that it drops an old one.
func noOld(t *testing.T) func(string) {
	t.Helper()

	return func(old string) { t.Errorf("a new request says that it drops %q", old) }
}

// pendingRequest is the signed request the pending directory holds.
func (h *harness) pendingRequest() (enroll.Request, enroll.Attestation) {
	h.t.Helper()

	r := enroll.Request{
		Attestation: h.read(PendingDir + "/" + attestationFile),
		Signature:   string(h.read(PendingDir + "/" + signatureFile)),
	}

	a, err := enroll.ParseAttestation(r.Attestation)
	require.NoError(h.t, err)
	require.NoError(h.t, enroll.VerifyRequest(r, a))

	return r, a
}

// enrollFiles are the enrollment's files and what they hold, so a test can
// show that a refusal changed none of them.
func (h *harness) enrollFiles() map[string]string {
	h.t.Helper()

	out := map[string]string{}

	for _, dir := range []string{EtcDir, StateDir, unitsDir} {
		err := filepath.WalkDir(h.path(dir), func(p string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}

			if err != nil || !d.Type().IsRegular() {
				return err
			}

			out[p] = string(mustRead(h.t, p))

			return nil
		})
		require.NoError(h.t, err)
	}

	return out
}

// requireNowhere checks that no file below the bastion's root, and no log
// line, holds secret.
func (h *harness) requireNowhere(what, secret string) {
	h.t.Helper()

	require.NotEmpty(h.t, secret)
	require.NotContains(h.t, h.log.String(), secret, "%s is in the log", what)

	require.NoError(h.t, filepath.WalkDir(h.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}

		assert.NotContains(h.t, string(mustRead(h.t, p)), secret, "%s is in %s", what, p)

		return nil
	}))
}

func (h *harness) seeds() (worker, install string) {
	h.t.Helper()

	return strings.TrimSpace(string(h.read(PendingDir + "/" + workerSeedFile))),
		strings.TrimSpace(string(h.read(PendingDir + "/" + installSeedFile)))
}

// A person removed the worker or rejected the request before anything was
// installed. The old request can't be answered in another way, and a new
// one has its own id and keys and is the only one the service sends.
func TestSetupAnew_AfterARemovalAndARejection(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, phase string
		state       enroll.State
	}{
		{"removed", PhaseRemoved, enroll.StateRemoved},
		{"rejected", PhaseRejected, enroll.StateRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			rig := newServiceRig(t, enroll.Answer{State: tc.state})
			h := rig.h
			rig.clock.limit = 1

			require.Error(t, rig.svc.Run(ctx), "the service stops for good, or the test's sleeps run out")

			shown, err := Show(h.host.Layout)
			require.NoError(t, err)
			require.NotNil(t, shown.Status)
			require.Equal(t, tc.phase, shown.Status.Phase)
			assert.Contains(t, StatusSentence(shown.Status), "'sudo ocfp worker enroll prepare --start --anew'")

			oldReq, oldAtt := h.pendingRequest()
			oldWorker, oldInstall := h.seeds()

			// A rerun of the bootstrap keeps the request, so only a new one
			// helps.
			kept, err := h.host.Setup(ctx, true)
			require.NoError(t, err)
			require.Equal(t, oldReq.ID(), kept.RequestID)

			calls := len(h.sys.callList())

			var dropped []string

			out, err := h.host.SetupAnew(ctx, func(old string) { dropped = append(dropped, old) })
			require.NoError(t, err)
			assert.Equal(t, []string{oldReq.ID()}, dropped)

			req, att := h.pendingRequest()
			assert.Equal(t, req.ID(), out.RequestID)
			assert.True(t, out.Signed)
			assert.NotEqual(t, oldReq.ID(), req.ID())
			assert.NotEqual(t, oldAtt.WorkerKey, att.WorkerKey)
			assert.NotEqual(t, oldAtt.InstallKey, att.InstallKey)
			assert.Equal(t, oldAtt.HostKey, att.HostKey, "the bastion keeps its host key")
			assert.Equal(t, oldAtt.Bloc, att.Bloc)

			assert.Equal(t, slices.Concat([]string{"sign " + filepath.Base(HostPrivateKeyPath)}, stopCalls, startCalls),
				h.sys.callList()[calls:])

			h.requireNowhere("the old worker key", oldWorker)
			h.requireNowhere("the old install key", oldInstall)

			worker, install := h.seeds()
			for _, seed := range []string{worker, install} {
				assert.NotContains(t, h.log.String(), seed)
			}

			assert.Equal(t, fs.FileMode(0o600), h.mode(PendingDir+"/"+workerSeedFile).Perm())
			assert.Equal(t, fs.FileMode(0o600), h.mode(PendingDir+"/"+installSeedFile).Perm())
			assert.Equal(t, fs.FileMode(0o600), h.mode(StateDir+"/"+installSeedFile).Perm())

			shown, err = Show(h.host.Layout)
			require.NoError(t, err)
			assert.Equal(t, req.ID(), shown.RequestID)
			assert.Nil(t, shown.Status, "the old request's status says nothing about the new one")

			// The service asks with the new request, and the worker installs
			// with the new key.
			rig.bus.answers = []enroll.Answer{{State: enroll.StatePending}, approved(testNow)}
			rig.bus.asks, rig.bus.requests = 0, map[string]bool{}
			rig.bus.seed = []byte(install)
			rig.clock.limit = 200
			rig.installOnReady(t)

			require.NoError(t, rig.svc.Run(ctx))
			assert.Equal(t, map[string]bool{req.ID(): true}, rig.bus.requests)
			assert.Equal(t, worker, strings.TrimSpace(string(h.read(workerDirPath(t)+"/"+handoverDir+"/"+workerSeedFile))))
			assert.False(t, h.exists(PendingDir))
		})
	}
}

// With no old request there is nothing to drop and nothing to say.
func TestSetupAnew_WithNoOldRequest(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	out, err := h.host.SetupAnew(context.Background(), noOld(t))
	require.NoError(t, err)

	req, _ := h.pendingRequest()
	assert.Equal(t, req.ID(), out.RequestID)
	assert.Subset(t, h.sys.callList(), startCalls)
	assert.NotContains(t, strings.Join(h.sys.callList(), "\n"), "systemctl stop", "no unit is there to stop")
}

// The sentence about the old request comes before the service stops, and
// the service stops before a file changes.
func TestSetupAnew_StopsTheServiceFirst(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.prepared()

	before := h.enrollFiles()
	calls := len(h.sys.callList())
	stops := 0

	h.sys.onSystemctl = func(_ context.Context, args ...string) error {
		if args[0] == "stop" {
			stops++

			assert.Equal(t, before, h.enrollFiles(), "a file changed before the service stopped")
		}

		return nil
	}

	said := false

	_, err := h.host.SetupAnew(context.Background(), func(string) {
		said = true

		assert.Equal(t, []string{"sign " + filepath.Base(HostPrivateKeyPath)}, h.sys.callList()[calls:])
	})
	require.NoError(t, err)
	assert.True(t, said)
	assert.Equal(t, 2, stops)
}

// A new request that can't be signed leaves the old one as it was, and the
// service goes on with it.
func TestSetupAnew_AFailedSigningChangesNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.prepared()

	before := h.enrollFiles()
	calls := len(h.sys.callList())
	signing := "sign " + filepath.Base(HostPrivateKeyPath)
	h.sys.failOn[signing] = errors.New("no such key")

	_, err := h.host.SetupAnew(context.Background(), noOld(t))
	require.ErrorContains(t, err, "signing the attestation")
	assert.Equal(t, before, h.enrollFiles())
	assert.Equal(t, []string{signing}, h.sys.callList()[calls:], "the service is never touched")

	delete(h.sys.failOn, signing)

	old, _ := h.pendingRequest()
	kept, err := h.host.Prepare(context.Background())
	require.NoError(t, err)
	assert.False(t, kept.Signed)
	assert.Equal(t, old.ID(), kept.RequestID, "the old request is still usable")
}

// A service that doesn't stop keeps its old request.
func TestSetupAnew_AFailedStopPutsTheServiceBack(t *testing.T) {
	t.Parallel()

	for _, call := range stopCalls {
		t.Run(call, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.prepared()

			before := h.enrollFiles()
			h.sys.failOn[call] = errors.New("timed out")

			_, err := h.host.SetupAnew(context.Background(), func(string) {})
			require.ErrorContains(t, err, "timed out")
			require.ErrorContains(t, err, "the old request is kept")
			assert.Equal(t, before, h.enrollFiles())
			assert.Equal(t, backCalls, h.sys.callList()[len(h.sys.callList())-1:])
		})
	}
}

// A file that breaks the rules is found before the service stops, so the
// old request and its service stay as they were.
func TestSetupAnew_RefusesABrokenFileFirst(t *testing.T) {
	t.Parallel()

	for _, abs := range []string{
		PendingDir + "/" + workerSeedFile, PendingDir + "/" + progressFile,
		StateDir + "/" + installSeedFile, StateDir + "/" + attestationFile,
	} {
		t.Run(abs, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.prepared()
			still := h.plant("link", abs)

			_, err := h.host.SetupAnew(context.Background(), noOld(t))
			h.requireRefused(err, abs)
			still()
			assert.NotContains(t, strings.Join(h.sys.callList(), "\n"), "systemctl stop")
		})
	}
}

// A failure after the old request is gone says to run the command again,
// and the next run finishes.
func TestSetupAnew_ACutShortRunFinishesNextTime(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.prepared()

	restart := "systemctl restart " + EnrollUnit
	h.sys.failOn[restart] = errors.New("timed out")

	_, err := h.host.SetupAnew(context.Background(), func(string) {})
	require.ErrorContains(t, err, "run 'sudo ocfp worker enroll prepare --start --anew' again")

	delete(h.sys.failOn, restart)

	out, err := h.host.SetupAnew(context.Background(), func(string) {})
	require.NoError(t, err)

	req, _ := h.pendingRequest()
	assert.Equal(t, req.ID(), out.RequestID)
}

// An installed worker keeps the bastion's enrollment, and the refusal names
// the retire that ends it. After the retire, a new address enrolls anew.
func TestSetupAnew_RefusesAnInstalledWorker(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := newHarness(t)
	h.installed()

	before := h.enrollFiles()
	calls := len(h.sys.callList())

	_, err := h.host.SetupAnew(ctx, noOld(t))
	require.ErrorIs(t, err, ErrWorkerInstalled)
	assert.Contains(t, err.Error(), "1.4.0")
	requireInOrder(t, err.Error(), "'sudo ocfp worker retire'", "the bloc's Workers tab")
	assert.Equal(t, before, h.enrollFiles())
	assert.Len(t, h.sys.callList(), calls)

	_, err = h.host.Retire(ctx)
	require.NoError(t, err)

	_, err = h.host.SetupAnew(ctx, noOld(t))
	require.ErrorIs(t, err, ErrNotConfigured, "the retire archived the address, so the Workers tab's command comes next")

	_, err = h.host.Configure(ctx, testAddressRaw(t))
	require.NoError(t, err)
	h.pendingRequest()
}

// An install that stopped after the worker took its place has to finish
// before the worker can retire.
func TestSetupAnew_RefusesAnUnfinishedInstall(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()
	h.write(PendingDir+"/"+progressFile, "{}", 0o600)

	calls := len(h.sys.callList())

	_, err := h.host.SetupAnew(context.Background(), noOld(t))
	require.ErrorIs(t, err, ErrInstallUnfinished)
	requireInOrder(t, err.Error(), "'sudo ocfp worker enroll install'", "retire", "the bloc's Workers tab")
	assert.Len(t, h.sys.callList(), calls)
}

// An install that finishes while the units stop wins, and nothing replaces
// what it installed.
func TestSetupAnew_AnInstallThatFinishesFirstWins(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := newHarness(t)
	r := newRelease(t, releaseSpec{})
	h.installReady(r)

	h.sys.onSystemctl = func(_ context.Context, args ...string) error {
		if args[0] == "stop" && args[1] == InstallServiceUnit {
			_, err := h.host.Install(ctx, r.roots, testArch)
			require.NoError(t, err)
		}

		return nil
	}

	_, err := h.host.SetupAnew(ctx, func(string) {})
	require.ErrorIs(t, err, ErrWorkerInstalled)
	assert.False(t, h.exists(PendingDir))
	assert.NotContains(t, h.sys.callList(), backCalls[0], "the install removed the units")
}

func TestSetupAnew_WithNoAddress(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	require.NoError(t, os.Remove(h.path(EnrollmentPath)))

	_, err := h.host.SetupAnew(context.Background(), noOld(t))
	require.ErrorIs(t, err, ErrNotConfigured)
	assert.Empty(t, h.sys.callList())
	assert.False(t, h.exists(PendingDir))
	assert.False(t, h.exists(unitsDir+"/"+EnrollUnit))
}

func TestSetupAnew_OneAtATime(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.prepared()

	before := h.enrollFiles()

	unlock, err := lockDir(h.path(EtcDir))
	require.NoError(t, err)

	_, err = h.host.SetupAnew(context.Background(), noOld(t))
	require.ErrorIs(t, err, ErrAnewRunning)
	assert.Equal(t, before, h.enrollFiles())
	assert.Empty(t, h.sys.callList())

	unlock()

	_, err = h.host.SetupAnew(context.Background(), func(string) {
		_, err := lockDir(h.path(EtcDir))
		assert.ErrorIs(t, err, ErrUpgradeRunning, "the lock is held until the new request is in place")
	})
	require.NoError(t, err)
}

// No unit, timer, or bootstrap command ever asks for a new request.
func TestAnew_NothingAsksForItOnItsOwn(t *testing.T) {
	t.Parallel()

	for _, u := range enrollUnits {
		assert.NotContains(t, u.text, "anew", u.name)
	}

	for _, address := range []bool{true, false} {
		cmd, err := EnrollCommand(testBloc, address)
		require.NoError(t, err)
		assert.Contains(t, cmd, "worker enroll prepare --start --json")
		assert.NotContains(t, cmd, "anew")
	}
}

func TestDroppedSentence(t *testing.T) {
	t.Parallel()

	s := DroppedSentence("r-0123")
	assert.Contains(t, s, "r-0123")
	assert.Contains(t, s, "drop")
	assert.Contains(t, s, "approved")
	assert.Contains(t, s, "remove that worker in the bloc's workers panel")
}

// SetupShown is what the bootstrap prints: the prepared request, the
// installed worker, or that there is no address yet.
func TestSetupShown(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	h := newHarness(t)
	shown, err := h.host.SetupShown(ctx, true)
	require.NoError(t, err)
	assert.True(t, shown.Signed)

	none := newHarness(t)
	require.NoError(t, os.Remove(none.path(EnrollmentPath)))
	shown, err = none.host.SetupShown(ctx, true)
	require.NoError(t, err)
	assert.Equal(t, Shown{NoAddress: true}, shown)

	done := newHarness(t)
	done.installed()

	before := done.enrollFiles()
	shown, err = done.host.SetupShown(ctx, true)
	require.NoError(t, err)
	assert.Equal(t, Shown{Installed: "1.4.0"}, shown)
	assert.Equal(t, before, done.enrollFiles())

	var b bytes.Buffer
	require.NoError(t, PrintShown(&b, shown))
	assert.Contains(t, b.String(), "finished")
	requireInOrder(t, b.String(), "removed", "'sudo ocfp worker retire'", "the bloc's Workers tab")
}

func requireInOrder(t *testing.T, s string, parts ...string) {
	t.Helper()

	at := 0

	for _, p := range parts {
		i := strings.Index(s[at:], p)
		require.GreaterOrEqual(t, i, 0, "%q is not in %q after the parts before it", p, s)

		at += i + len(p)
	}
}
