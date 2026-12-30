//go:build unix

package workerunit

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
)

// testArchive is where a retire at testNow archives the test bloc.
const testArchive = RetiredRoot + "/" + testBloc + "-20261201T120000Z"

// installed gives the harness's bastion an installed worker whose
// directory holds what the bootstrap and the worker put there, and an
// owner record beside it.
func (h *harness) installed() testRelease {
	h.t.Helper()

	r := newRelease(h.t, releaseSpec{})
	h.installReady(r)

	_, err := h.host.Install(context.Background(), r.roots, testArch)
	require.NoError(h.t, err)

	dir := workerDirPath(h.t)
	h.write(dir+"/"+recordFile, `{"host":"127.0.0.1"}`+"\n", 0o600)
	h.write(dir+"/"+loopbackKey, "the loopback key\n", 0o600)
	h.write(dir+"/"+knownHostsFile, "127.0.0.1 ssh-ed25519 AAAA\n", 0o600)
	h.write(dir+"/"+spoolDir+"/job-1", "a job's spool\n", 0o600)
	h.write(dir+"/credentials", "the worker's credential\n", 0o600)
	h.write(ownerrecord.DefaultDir+"/"+ownerrecord.RecordFile, "the signed owner record\n", 0o640)
	h.write(ownerrecord.DefaultDir+"/"+ownerrecord.LockFile, "", 0o640)

	return r
}

func TestRetire_RetiresTheInstalledWorker(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()

	plan, err := h.host.PlanRetire()
	require.NoError(t, err)
	assert.True(t, plan.Installed())
	assert.Equal(t, Retiring{Bloc: testBloc, Version: "1.4.0", Unit: workerUnit(t)}, plan)

	calls := len(h.sys.callList())

	out, err := h.host.Retire(context.Background())
	require.NoError(t, err)
	assert.False(t, out.NotInstalled)
	assert.Equal(t, testArchive, out.Archive)
	assert.Equal(t, "1.4.0", out.Version)
	assert.Equal(t, []string{"systemctl disable --now " + workerUnit(t)}, h.sys.callList()[calls:])

	dir := workerDirPath(t)
	moved := testArchive + "/" + retiredWorker

	assert.Equal(t, os.FileMode(0o700), h.mode(RetiredRoot).Perm())
	assert.Equal(t, os.FileMode(0o700), h.mode(testArchive).Perm())

	assert.Equal(t, "the worker's credential\n", string(h.read(moved+"/credentials")))
	assert.True(t, h.exists(moved+"/"+handoverDir+"/"+workerSeedFile), "the handed-over key is archived")
	assert.Equal(t, "a job's spool\n", string(h.read(moved+"/"+spoolDir+"/job-1")))
	assert.Equal(t, "the signed owner record\n", string(h.read(testArchive+"/"+retiredOwner+"/"+ownerrecord.RecordFile)))
	assert.Equal(t, testAddressRaw(t)+"\n", string(h.read(testArchive+"/"+retiredEtc+"/"+enrollmentFile)))
	assert.True(t, h.exists(testArchive+"/"+retiredEtc+"/install-status.json"))

	assert.Equal(t, os.FileMode(0o700), h.mode(dir).Perm(), "the worker directory is made again")
	assert.Equal(t, "the loopback key\n", string(h.read(dir+"/"+loopbackKey)), "the loopback key goes back")
	assert.True(t, h.exists(dir+"/"+knownHostsFile))
	assert.True(t, h.exists(dir+"/"+recordFile), "the bastion record goes back")
	assert.Equal(t, os.FileMode(0o700), h.mode(dir+"/"+spoolDir).Perm(), "the spool is made again, empty")
	assert.False(t, h.exists(dir+"/"+spoolDir+"/job-1"))
	assert.False(t, h.exists(dir+"/credentials"))
	assert.False(t, h.exists(dir+"/"+handoverDir))

	assert.False(t, h.exists(ownerrecord.DefaultDir+"/"+ownerrecord.RecordFile), "the owner record is archived")
	assert.True(t, h.exists(ownerrecord.DefaultDir+"/"+ownerrecord.LockFile), "the lock file stays")
	assert.False(t, h.exists(EnrollmentPath))
	assert.False(t, h.exists(InstallStatusPath))
	assert.False(t, h.exists(BinaryPath))
	assert.False(t, h.exists(RetiringPath), "the marker goes once the retire finishes")
	assert.Equal(t, testBloc+"\n", string(h.read(BlocPath)), "the bloc name stays")

	floors, err := enroll.ParseFloors(h.read(enroll.TrustDir + "/" + enroll.FloorsFile))
	require.NoError(t, err)
	assert.Equal(t, "1.4.0", floors.Installed, "no floor falls")

	for _, p := range []string{dir, ownerrecord.DefaultDir + "/" + ownerrecord.RecordFile, EnrollmentPath, InstallStatusPath} {
		assert.Contains(t, out.Archived, p)
	}

	assert.Contains(t, out.Removed, BinaryPath)
	assert.NotContains(t, h.log.String(), "the worker's credential")
	assert.NotContains(t, h.log.String(), "the signed owner record")

	var b bytes.Buffer
	require.NoError(t, PrintRetired(&b, out))
	assert.Contains(t, b.String(), testArchive)
	assert.Contains(t, b.String(), workerUnit(t))
	assert.NotContains(t, b.String(), "the worker's credential")
}

// After a retire, configure takes a new address and a new worker
// installs into the worker directory retire made again.
func TestRetire_TheBastionEnrollsAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	r := h.installed()

	_, err := h.host.Retire(context.Background())
	require.NoError(t, err)

	shown, err := Show(h.host.Layout)
	require.ErrorIs(t, err, ErrNotConfigured, "show finds no worker and no address")
	assert.Empty(t, shown.Installed)

	_, err = h.host.Configure(context.Background(), testAddressRaw(t))
	require.NoError(t, err)
	assert.True(t, h.exists(PendingDir))

	h.stage(r, "1")

	out, err := h.host.Install(context.Background(), r.roots, testArch)
	require.NoError(t, err)
	assert.False(t, out.Already)
	assert.True(t, h.exists(workerDirPath(t)+"/"+handoverDir+"/"+workerSeedFile))
}

// After a retire, await starts the waiting service, where before it
// changed nothing.
func TestRetire_AwaitWaitsAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()

	_, err := h.host.Retire(context.Background())
	require.NoError(t, err)

	ca, _ := testCA(t, "deployment")

	out, err := h.host.Await(context.Background(), testRoute, testToken, ca)
	require.NoError(t, err)
	assert.False(t, out.Configured)
	assert.Contains(t, h.sys.callList(), "systemctl enable --now "+ConfigurePathUnit)
}

func TestRetire_NothingInstalledChangesNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	out, err := h.host.Retire(context.Background())
	require.NoError(t, err)
	assert.True(t, out.NotInstalled)
	assert.Empty(t, h.sys.callList())
	assert.True(t, h.exists(EnrollmentPath))
	assert.False(t, h.exists(RetiredRoot))

	h = newHarness(t)
	h.installed()

	_, err = h.host.Retire(context.Background())
	require.NoError(t, err)

	calls := len(h.sys.callList())

	again, err := h.host.Retire(context.Background())
	require.NoError(t, err)
	assert.True(t, again.NotInstalled)
	assert.Len(t, h.sys.callList(), calls, "a second retire touches no unit")
}

// A worker the unit can't stop is left as it was.
func TestRetire_AStopThatFailsChangesNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()
	h.sys.failOn["systemctl disable --now "+workerUnit(t)] = errors.New("the bus is gone")

	_, err := h.host.Retire(context.Background())
	require.Error(t, err)

	assert.True(t, h.exists(workerDirPath(t)+"/credentials"))
	assert.True(t, h.exists(BinaryPath))
	assert.True(t, h.exists(EnrollmentPath))
	assert.False(t, h.exists(RetiredRoot))
	assert.False(t, h.exists(RetiringPath))
}

// A retire cut short finishes into the same archive when it runs again.
func TestRetire_ResumesIntoTheSameArchive(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()

	check := h.plant("directory", InstallStatusPath)

	_, err := h.host.Retire(context.Background())
	h.requireRefused(err, InstallStatusPath)
	check()
	assert.True(t, h.exists(RetiringPath))
	assert.True(t, h.exists(BinaryPath), "the binary goes last")
	assert.True(t, h.exists(testArchive+"/"+retiredWorker+"/credentials"))

	require.NoError(t, os.Remove(h.path(InstallStatusPath)))

	plan, err := h.host.PlanRetire()
	require.NoError(t, err)
	assert.True(t, plan.Resuming)

	out, err := h.host.Retire(context.Background())
	require.NoError(t, err)
	assert.Equal(t, testArchive, out.Archive)
	assert.False(t, h.exists(BinaryPath))
	assert.False(t, h.exists(RetiringPath))
	assert.True(t, h.exists(testArchive+"/"+retiredWorker+"/credentials"))
	assert.False(t, h.exists(testArchive+"/"+retiredWorker+"/"+retiredWorker), "nothing is archived twice")
	assert.Equal(t, "the loopback key\n", string(h.read(workerDirPath(t)+"/"+loopbackKey)))
}

// A worker whose install job has not finished is not retired, because
// the job still holds its pending keys.
func TestRetire_RefusesAnUnfinishedInstall(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	r := newRelease(t, releaseSpec{})
	h.installReady(r)
	h.sys.failOn["systemctl daemon-reload"] = errors.New("the bus is gone")

	_, err := h.host.Install(context.Background(), r.roots, testArch)
	require.Error(t, err)
	require.True(t, h.exists(BinaryPath))

	calls := len(h.sys.callList())

	_, err = h.host.Retire(context.Background())
	require.ErrorIs(t, err, ErrInstallUnfinished)
	assert.Len(t, h.sys.callList(), calls)
	assert.False(t, h.exists(RetiredRoot))
}

// requireRetireRefused runs a retire that must be refused before it touches
// the bastion, and returns the refusal.
func (h *harness) requireRetireRefused() error {
	h.t.Helper()

	files, calls := h.snapshot(), h.sys.callList()

	out, err := h.host.Retire(context.Background())
	require.Error(h.t, err)
	assert.Equal(h.t, Retired{}, out)
	assert.Equal(h.t, files, h.snapshot(), "a refused retire changes no file")
	assert.Equal(h.t, calls, h.sys.callList(), "a refused retire touches no unit")

	return err
}

// A job goes on without its worker, so a retire beside one would move the
// job's spool away, and the next worker could be sent the same job again.
func TestRetire_RefusesARunningJob(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()
	h.host.upgrade.lockWait = 50 * time.Millisecond

	free, err := h.ownerDir().RLock(context.Background())
	require.NoError(t, err)

	err = h.requireRetireRefused()
	require.ErrorIs(t, err, ErrWorkerBusy)
	assert.Equal(t, "the worker is running a job, so nothing changed; "+
		"run 'sudo ocfp worker retire' again when the job has ended", err.Error())

	h.host.upgrade.lockWait = time.Minute

	require.NoError(t, free())

	_, err = h.host.Retire(context.Background())
	require.NoError(t, err)
	assert.False(t, h.exists(BinaryPath), "it retires the worker once the job has ended")
}

// The job lock is held until the retire is done, so no job starts between
// the check and the moves.
func TestRetire_KeepsJobsOutWhileItRuns(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()

	store, stops := h.ownerDir(), 0

	h.sys.onSystemctl = func(context.Context, ...string) error {
		stops++

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		_, lerr := store.RLock(ctx)
		require.ErrorIs(t, lerr, context.DeadlineExceeded, "a job got in")

		return nil
	}

	_, err := h.host.Retire(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, stops)

	free, err := store.RLock(context.Background())
	require.NoError(t, err, "the lock is free again")
	require.NoError(t, free())
}

// An upgrade holds the lock a job holds, and the refusal names the upgrade.
func TestRetire_RefusesARunningUpgrade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()
	h.host.upgrade.lockWait = 50 * time.Millisecond

	unlock, err := lockDir(h.path(EtcDir))
	require.NoError(t, err)

	defer unlock()

	free, err := h.ownerDir().LockQuiet(context.Background(), os.Getuid())
	require.NoError(t, err)

	defer func() { _ = free() }()

	err = h.requireRetireRefused()
	require.ErrorIs(t, err, ErrUpgradeRunning)
	assert.Equal(t, "an upgrade of the worker is running, so nothing changed; "+
		"run 'sudo ocfp worker retire' again when the upgrade has ended", err.Error())
}

// A lock that can't be read might be a running job's.
func TestRetire_RefusesALockItCannotRead(t *testing.T) {
	t.Parallel()

	for name, spoil := range map[string]func(h *harness){
		"a lock that is a directory": func(h *harness) {
			lock := h.path(ownerrecord.DefaultDir + "/" + ownerrecord.LockFile)
			require.NoError(h.t, os.Remove(lock))
			require.NoError(h.t, os.Mkdir(lock, 0o700))
		},
		"a lock directory others can write": func(h *harness) {
			require.NoError(h.t, os.Chmod(h.path(ownerrecord.DefaultDir), 0o777)) // #nosec G302 -- the unsafe mode under test
		},
		"a worker directory that is a file": func(h *harness) {
			require.NoError(h.t, os.RemoveAll(h.path(workerDirPath(h.t))))
			h.write(workerDirPath(h.t), "not a directory\n", 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.installed()
			spoil(h)

			err := h.requireRetireRefused()
			require.NotErrorIs(t, err, ErrWorkerBusy)
			assert.Contains(t, err.Error(), "checking for a running job, so nothing changed")
		})
	}
}

// A retire that stopped partway may have moved the worker's directory
// already. It still finds whose jobs to wait for.
func TestRetire_AnUnfinishedRetireWaitsForTheJobToo(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()
	h.host.upgrade.lockWait = 50 * time.Millisecond

	h.write(RetiringPath, `{"archive":"`+testArchive+`","version":"1.4.0"}`+"\n", 0o600)
	require.NoError(t, os.MkdirAll(h.path(testArchive), 0o700))
	require.NoError(t, os.Chmod(h.path(RetiredRoot), 0o700)) // #nosec G302 -- the mode retire gives it

	for _, d := range []string{retiredOwner, retiredEtc} {
		require.NoError(t, os.Mkdir(h.path(testArchive+"/"+d), 0o700))
	}

	require.NoError(t, os.Rename(h.path(workerDirPath(t)), filepath.Join(h.path(testArchive), retiredWorker)))

	free, err := h.ownerDir().RLock(context.Background())
	require.NoError(t, err)

	require.ErrorIs(t, h.requireRetireRefused(), ErrWorkerBusy)
	require.NoError(t, free())

	out, err := h.host.Retire(context.Background())
	require.NoError(t, err)
	assert.Equal(t, testArchive, out.Archive)
	assert.False(t, h.exists(RetiringPath))
}

// giveToJobsUser makes dir and its files those of a user that jobs run
// as. The test's own user is one, except root, which no job runs as. A run
// as root gives them to nobody, as a bastion gives them to the operator.
func (h *harness) giveToJobsUser(dir string) {
	h.t.Helper()

	if os.Getuid() != 0 {
		return
	}

	const nobody = 65534

	entries, err := os.ReadDir(h.path(dir))
	require.NoError(h.t, err)

	for _, e := range entries {
		require.NoError(h.t, os.Chown(filepath.Join(h.path(dir), e.Name()), nobody, nobody))
	}

	require.NoError(h.t, os.Chown(h.path(dir), nobody, nobody))
}

// With no worker directory, the owner record's directory says whose jobs
// to wait for, and with neither there is no job to wait for.
func TestRetire_WithNoWorkerDirectory(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()
	h.host.upgrade.lockWait = 50 * time.Millisecond
	require.NoError(t, os.RemoveAll(h.path(workerDirPath(t))))

	free, err := h.ownerDir().RLock(context.Background())
	require.NoError(t, err)
	// The job holds its lock already, so the change of owner, which makes
	// the directory look as a bastion's does, leaves the lock held.
	h.giveToJobsUser(ownerrecord.DefaultDir)

	require.ErrorIs(t, h.requireRetireRefused(), ErrWorkerBusy)
	require.NoError(t, free())

	_, err = h.host.Retire(context.Background())
	require.NoError(t, err)
	assert.False(t, h.exists(BinaryPath))

	h = newHarness(t)
	h.installed()
	require.NoError(t, os.RemoveAll(h.path(workerDirPath(t))))
	require.NoError(t, os.RemoveAll(h.path(ownerrecord.DefaultDir)))

	_, err = h.host.Retire(context.Background())
	require.NoError(t, err)
	assert.False(t, h.exists(BinaryPath))
	assert.False(t, h.exists(ownerrecord.DefaultDir), "retire makes no owner record directory")
}

// A marker that names an archive outside the retired root is refused.
func TestRetire_RefusesAMarkerOutsideTheArchive(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.installed()
	h.write(RetiringPath, `{"archive":"/etc","version":"1.4.0"}`+"\n", 0o600)

	_, err := h.host.Retire(context.Background())
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), RetiringPath), err.Error())
	assert.True(t, h.exists(workerDirPath(t)+"/credentials"))
}

// The rename moves a link as a link, and never replaces what is there.
func TestRenameNoFollow(t *testing.T) {
	t.Parallel()

	from, to := t.TempDir(), t.TempDir()
	target := from + "/target"
	require.NoError(t, os.WriteFile(target, []byte("target"), 0o600))
	require.NoError(t, os.Symlink(target, from+"/link"))

	require.NoError(t, renameNoFollow(from, "link", to, "link"))

	fi, err := os.Lstat(to + "/link")
	require.NoError(t, err)
	assert.Equal(t, os.ModeSymlink, fi.Mode()&os.ModeSymlink)
	assert.Equal(t, []byte("target"), mustRead(t, target))

	require.NoError(t, os.WriteFile(to+"/taken", []byte("kept"), 0o600))
	require.Error(t, renameNoFollow(from, "target", to, "taken"))
	assert.Equal(t, []byte("kept"), mustRead(t, to+"/taken"))
	assert.Equal(t, []byte("target"), mustRead(t, target))

	require.Error(t, renameNoFollow(from, "../x", to, "x"))
}
