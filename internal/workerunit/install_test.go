//go:build unix

package workerunit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// installReady gives the harness's bastion a prepared enrollment, makes
// its worker directory, and stages r as attempt 1.
func (h *harness) installReady(r testRelease) {
	h.t.Helper()

	h.prepared()
	h.makeWorkerDir()
	h.stage(r, "1")
}

func (h *harness) installStatus() InstallStatus {
	h.t.Helper()

	var st InstallStatus

	require.NoError(h.t, json.Unmarshal(h.read(InstallStatusPath), &st))

	return st
}

func workerUnit(t testing.TB) string {
	t.Helper()

	name, err := UnitName(testBloc)
	require.NoError(t, err)

	return name
}

// requireNothingInstalled checks that a refused install left no binary,
// no raised floor, no hand-over, and no started worker, and kept what
// prepare made.
func (h *harness) requireNothingInstalled() {
	h.t.Helper()

	assert.False(h.t, h.exists(BinaryPath), "no binary is installed")
	assert.False(h.t, h.exists(enroll.TrustDir+"/"+enroll.FloorsFile), "no floor is raised")
	assert.False(h.t, h.exists(workerDirPath(h.t)+"/"+handoverDir), "nothing is handed over")
	assert.True(h.t, h.exists(PendingDir+"/"+workerSeedFile), "the pending directory is kept")
	assert.NotContains(h.t, h.sys.callList(), "systemctl enable --now "+workerUnit(h.t))
	assert.NotContains(h.t, h.sys.callList(), "userdel "+ServiceUser)
}

func TestInstall_InstallsAndRemovesTheEnrollment(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	r := newRelease(t, releaseSpec{})
	h.installReady(r)

	pending := map[string][]byte{}
	for _, name := range []string{workerSeedFile, attestationFile, signatureFile} {
		pending[name] = h.read(PendingDir + "/" + name)
	}

	out, err := h.host.Install(context.Background(), r.roots, testArch)
	require.NoError(t, err)
	assert.Equal(t, "1.4.0", out.Version)
	assert.False(t, out.Already)

	assert.Equal(t, r.binaries[testArch], h.read(BinaryPath))
	assert.Equal(t, os.FileMode(0o755), h.mode(BinaryPath).Perm())
	assert.False(t, h.exists("/usr/local/bin/"+binaryNew))

	floors, err := enroll.ParseFloors(h.read(enroll.TrustDir + "/" + enroll.FloorsFile))
	require.NoError(t, err)
	assert.Equal(t, "1.4.0", floors.Installed)
	assert.Equal(t, "1.2.0", floors.Minimum)
	assert.Equal(t, r.set.Revocation, h.read(enroll.TrustDir+"/"+enroll.RevocationFile))

	hand := workerDirPath(t) + "/" + handoverDir
	assert.Equal(t, os.FileMode(0o700), h.mode(hand).Perm())

	for name, want := range pending {
		assert.Equal(t, want, h.read(hand+"/"+name), name)
		assert.Equal(t, os.FileMode(0o600), h.mode(hand+"/"+name).Perm(), name)
	}

	assert.Equal(t, testAddressRaw(t)+"\n", string(h.read(hand+"/"+enrollmentFile)))
	assert.False(t, h.exists(workerDirPath(t)+"/"+caFile), "an address with a pin but no saved root hands over no ca.pem")

	calls := h.sys.callList()
	assert.Contains(t, calls, "systemctl enable --now "+workerUnit(t))
	assert.Contains(t, calls, "userdel "+ServiceUser)

	for _, d := range []string{PendingDir, StateDir, AwaitRootDir} {
		assert.False(t, h.exists(d), "%s is gone after the install", d)
	}

	for _, u := range []string{EnrollUnit, InstallPathUnit, InstallServiceUnit, ConfigurePathUnit, ConfigureServiceUnit} {
		assert.False(t, h.exists(unitsDir+"/"+u), "%s is removed", u)
	}

	st := h.installStatus()
	assert.True(t, st.Done)
	assert.Equal(t, "1", st.Attempt)
	assert.Empty(t, st.Code)

	again, err := h.host.Install(context.Background(), r.roots, testArch)
	require.NoError(t, err)
	assert.True(t, again.Already)
	assert.Equal(t, "1.4.0", again.Version)
}

// The install refuses at each link of the chain of keys, and at the
// binary's digest, before it changes anything.
func TestInstall_RefusesEachLinkOfTheChain(t *testing.T) {
	t.Parallel()

	other := seededKey(99)

	cases := map[string]struct {
		spec   releaseSpec
		floor  string
		mangle func(r *testRelease)
		code   string
	}{
		"statement not signed by a root": {spec: releaseSpec{statementKey: other}, code: enroll.CodeSignatureInvalid},
		"revoked signing key":            {spec: releaseSpec{revoked: []uint64{7}}, code: enroll.CodeSigningKeyRevoked},
		"manifest not signed by the key": {spec: releaseSpec{manifestKey: other}, code: enroll.CodeSignatureInvalid},
		"window longer than allowed": {
			spec: releaseSpec{from: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), to: time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)},
			code: enroll.CodeSigningKeyWindowInvalid,
		},
		"expired signature": {
			spec: releaseSpec{from: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), to: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
			code: enroll.CodeSignatureExpired,
		},
		"version below the installed floor": {floor: "2.0.0", code: enroll.CodeVersionBelowFloor},
		"binary that does not match its digest": {
			mangle: func(r *testRelease) {
				b := slices.Clone(r.binaries[testArch])
				b[500] ^= 0xff
				r.binaries[testArch] = b
			},
			code: enroll.CodeDigestMismatch,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			r := newRelease(t, tc.spec)

			if tc.mangle != nil {
				tc.mangle(&r)
			}

			h.installReady(r)

			if tc.floor != "" {
				b, err := enroll.EncodeFloors(enroll.Floors{Installed: tc.floor})
				require.NoError(t, err)
				h.write(enroll.TrustDir+"/"+enroll.FloorsFile, string(b), 0o644)
			}

			_, err := h.host.Install(context.Background(), r.roots, testArch)
			require.Error(t, err)
			assert.Equal(t, tc.code, enroll.CodeOf(err), err.Error())

			assert.False(t, h.exists(BinaryPath))
			assert.False(t, h.exists(workerDirPath(t)+"/"+handoverDir))
			assert.True(t, h.exists(PendingDir+"/"+workerSeedFile))
			assert.NotContains(t, h.sys.callList(), "systemctl enable --now "+workerUnit(t))

			if tc.floor == "" {
				assert.False(t, h.exists(enroll.TrustDir+"/"+enroll.FloorsFile), "a refused set raises no floor")
			}

			st := h.installStatus()
			assert.False(t, st.Done)
			assert.Equal(t, "1", st.Attempt)
			assert.Equal(t, tc.code, st.Code)
		})
	}
}

func TestInstall_NoBinaryForTheArch(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	r := newRelease(t, releaseSpec{})
	h.installReady(r)

	_, err := h.host.Install(context.Background(), r.roots, "riscv64")
	require.ErrorIs(t, err, errNoBinary)
	h.requireNothingInstalled()
}

// The service's ca.pem reaches the worker only when it is the root the
// address pins.
func TestInstall_CAFile(t *testing.T) {
	t.Parallel()

	pinned, pin := testCA(t, "pinned")
	stranger, _ := testCA(t, "stranger")

	t.Run("a copy that does not match the pin is refused", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		r := newRelease(t, releaseSpec{})
		h.installReady(r)
		h.write(EnrollmentPath, addressWithPin(t, pin)+"\n", 0o644)
		h.write(StateDir+"/"+caFile, string(stranger), 0o644)

		_, err := h.host.Install(context.Background(), r.roots, testArch)
		require.Error(t, err)
		h.requireNothingInstalled()
		assert.Equal(t, stranger, h.read(StateDir+"/"+caFile), "the refused copy is left in place")
		assert.Contains(t, h.log.String(), StateDir+"/"+caFile)
	})

	t.Run("the pinned root is handed to the worker", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		r := newRelease(t, releaseSpec{})
		h.installReady(r)
		h.write(EnrollmentPath, addressWithPin(t, pin)+"\n", 0o644)
		h.write(StateDir+"/"+caFile, string(pinned), 0o644)

		_, err := h.host.Install(context.Background(), r.roots, testArch)
		require.NoError(t, err)
		assert.Equal(t, pinned, h.read(workerDirPath(t)+"/"+caFile))
		assert.Equal(t, os.FileMode(0o600), h.mode(workerDirPath(t)+"/"+caFile).Perm())
	})
}

// An install cut short picks up where it stopped, and the rerun finishes
// it without redoing a finished step's change.
func TestInstall_ResumesAfterAnInterruption(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	r := newRelease(t, releaseSpec{})
	h.installReady(r)

	start := "systemctl enable --now " + workerUnit(t)
	h.sys.failOn[start] = errors.New("the system is shutting down")

	_, err := h.host.Install(context.Background(), r.roots, testArch)
	require.Error(t, err)

	assert.True(t, h.exists(BinaryPath), "the binary step finished")
	assert.True(t, h.exists(workerDirPath(t)+"/"+handoverDir+"/"+workerSeedFile), "the hand-over step finished")

	var prog installProgress
	require.NoError(t, json.Unmarshal(h.read(PendingDir+"/"+progressFile), &prog))
	assert.Equal(t, []string{stepBinary, stepFloors, stepHandover}, prog.Done)
	assert.Equal(t, "1.4.0", prog.Version)

	delete(h.sys.failOn, start)

	out, err := h.host.Install(context.Background(), r.roots, testArch)
	require.NoError(t, err)
	assert.Equal(t, "1.4.0", out.Version)
	assert.False(t, h.exists(PendingDir))
	assert.True(t, h.installStatus().Done)
}

// Removing the enrollment is itself resumable: a rerun after the worker
// started, with the service user already gone, still finishes.
func TestInstall_ResumesTheRemoval(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	r := newRelease(t, releaseSpec{})
	h.installReady(r)

	h.sys.failOn["systemctl daemon-reload"] = errors.New("the bus is gone")

	_, err := h.host.Install(context.Background(), r.roots, testArch)
	require.Error(t, err)
	assert.True(t, h.exists(PendingDir), "the pending directory goes last")

	delete(h.sys.failOn, "systemctl daemon-reload")

	_, err = h.host.Install(context.Background(), r.roots, testArch)
	require.NoError(t, err)
	assert.False(t, h.exists(PendingDir))
}

// Each staged file the install reads is held to the file rules: a link,
// a directory, an oversize file, or one another user owns is refused
// with a log line naming it, and left in place.
func TestInstall_RefusesPlantedStagedFiles(t *testing.T) {
	t.Parallel()

	// Each break of the rules is planted at a different staged file, so
	// every kind and every sort of file is covered without the whole
	// cross product.
	names := []string{readyFile, enroll.ManifestFile, stagedBinary, enroll.StatementSigFile}

	for i, kind := range plantKinds {
		name := names[i%len(names)]

		t.Run(name+"/"+kind, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			r := newRelease(t, releaseSpec{})
			h.installReady(r)

			abs := StagingDir + "/" + name
			left := h.plant(kind, abs)

			_, err := h.host.Install(context.Background(), r.roots, testArch)
			h.requireRefused(err, abs)
			left()
			h.requireNothingInstalled()
		})
	}
}

func TestInstall_RefusesABrokenWorkerDirectory(t *testing.T) {
	t.Parallel()

	cases := map[string]func(h *harness){
		"missing": func(h *harness) { require.NoError(t, os.Remove(h.path(workerDirPath(t)))) },
		"link": func(h *harness) {
			p := h.path(workerDirPath(t))
			require.NoError(t, os.Remove(p))
			require.NoError(t, os.Symlink(h.path("/etc/bloc-worker"), p))
		},
		"writable by others": func(h *harness) { require.NoError(t, os.Chmod(h.path(workerDirPath(t)), 0o777)) },
		"planted hand-over link": func(h *harness) {
			require.NoError(t, os.Symlink(h.path("/etc/bloc-worker"), h.path(workerDirPath(t)+"/"+handoverDir)))
		},
	}

	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			r := newRelease(t, releaseSpec{})
			h.installReady(r)
			breakIt(h)

			_, err := h.host.Install(context.Background(), r.roots, testArch)
			require.ErrorIs(t, err, enroll.ErrFileRule)
			assert.Contains(t, h.log.String(), workerDirPath(t))
			assert.NotContains(t, h.sys.callList(), "systemctl enable --now "+workerUnit(t))
			assert.False(t, h.exists("/etc/bloc-worker/"+workerSeedFile), "nothing is written through a link")
		})
	}
}

// The install job never runs on a set the service has not marked ready.
func TestInstall_NeedsTheReadyFile(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	r := newRelease(t, releaseSpec{})
	h.installReady(r)
	require.NoError(t, os.Remove(h.path(StagingDir+"/"+readyFile)))

	_, err := h.host.Install(context.Background(), r.roots, testArch)
	require.ErrorIs(t, err, ErrMissing)
	h.requireNothingInstalled()

	h.write(StagingDir+"/"+readyFile, "not a number\n", 0o644)

	_, err = h.host.Install(context.Background(), r.roots, testArch)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "attempt"))
	h.requireNothingInstalled()
}
