//go:build unix

package workerunit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
)

// upgradeBench is a bastion with an enrolled worker at 1.4.0, a directory
// that holds the release 1.5.0, and a stand-in for systemd that runs
// whatever binary is in place.
type upgradeBench struct {
	*harness

	old, next testRelease
	from      string
	// mute names the binaries whose worker never reports a connection.
	mute map[string]bool
	runs int
	// ran is the binary of the worker's current run.
	ran string
}

// nextBinary is the worker binary of a release other than the enrolled one.
func nextBinary(version string) []byte {
	return []byte(strings.Repeat("the worker "+version+"\n", 40))
}

// newerRelease is a signed release whose binary differs from the old one.
func newerRelease(t testing.TB, spec releaseSpec) testRelease {
	t.Helper()

	spec.binaries = map[string][]byte{testArch: nextBinary(spec.version), "arm64": nextBinary(spec.version + " arm64")}

	return newRelease(t, spec)
}

// lay writes r into a directory as a release's download holds it, with each
// binary under the name the manifest gives it.
func (r testRelease) lay(t testing.TB) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "release")
	require.NoError(t, os.Mkdir(dir, 0o755))

	for name, b := range r.files() {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), b, 0o644))
	}

	for arch, b := range r.binaries {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "bloc-worker-linux-"+arch), b, 0o644))
	}

	return dir
}

// enrolledTemplate is a bastion whose worker installed() installed once for
// the package. Each upgrade test copies it, for the same reason a prepared
// bastion is copied.
var enrolledTemplate struct {
	sync.Once
	root string
	err  error
}

// enrolled gives h's bastion the template's enrolled worker.
func (h *harness) enrolled() testRelease {
	h.t.Helper()

	enrolledTemplate.Do(func() {
		base := newHarness(h.t)
		base.installed()

		if enrolledTemplate.root, enrolledTemplate.err = os.MkdirTemp("", "workerunit-enrolled-"); enrolledTemplate.err == nil {
			enrolledTemplate.err = copyTree(base.root, enrolledTemplate.root)
		}
	})

	require.NoError(h.t, enrolledTemplate.err)
	require.NoError(h.t, copyTree(enrolledTemplate.root, h.root))
	h.makeWorkerDir()

	return newRelease(h.t, releaseSpec{})
}

func newUpgradeBench(t *testing.T) *upgradeBench {
	t.Helper()

	b := &upgradeBench{harness: newHarness(t), mute: map[string]bool{}}
	b.old = b.enrolled()
	b.next = newerRelease(t, releaseSpec{version: "1.5.0", minimum: "1.3.0"})
	b.from = b.next.lay(t)

	b.host.upgrade = upgradeBounds{
		lockWait: time.Minute, start: time.Minute,
		connect: 60 * time.Millisecond, poll: 5 * time.Millisecond,
	}
	b.sys.onSystemctl = b.systemctl
	b.ran = string(b.read(BinaryPath))

	return b
}

// systemctl starts the binary in place as the worker, which then reports
// its connection as the worker does.
func (b *upgradeBench) systemctl(_ context.Context, args ...string) error {
	if args[0] != "restart" {
		return nil
	}

	b.runs++
	run := fmt.Sprintf("%032x", b.runs)
	b.sys.mu.Lock()
	b.sys.invocation = run
	b.sys.mu.Unlock()

	b.ran = string(b.read(BinaryPath))
	version := b.versionOf(b.ran)

	if version != "1.4.0" && !b.mute[version] {
		b.report(version, run)
	}

	return nil
}

func (b *upgradeBench) report(version, run string) {
	p := workerDirPath(b.t) + "/" + connectedFile
	b.write(p, fmt.Sprintf(`{"version":%q,"invocation":%q}`+"\n", version, run), 0o600)
	require.NoError(b.t, os.Chown(b.path(p), testWorkerUID(), -1))
}

func (b *upgradeBench) versionOf(binary string) string {
	for _, v := range []string{"1.5.0", "1.6.0"} {
		if binary == string(nextBinary(v)) {
			return v
		}
	}

	require.Equal(b.t, string(b.old.binaries[testArch]), binary, "the binary is not whole")

	return "1.4.0"
}

func (b *upgradeBench) run(from string) (Upgraded, error) {
	return b.host.Upgrade(context.Background(), b.next.roots, testArch, from)
}

func (b *upgradeBench) floors() enroll.Floors {
	b.t.Helper()

	st, err := enroll.ReadTrust(b.path(enroll.TrustDir))
	require.NoError(b.t, err)

	return st.Floors
}

// requireSettled checks that the bastion runs version from a whole binary,
// that the floors name it, and that no upgrade left anything behind.
func (b *upgradeBench) requireSettled(version string) {
	b.t.Helper()

	assert.Equal(b.t, version, b.versionOf(string(b.read(BinaryPath))), "the binary in place")
	assert.Equal(b.t, version, b.versionOf(b.ran), "the binary the worker runs")
	assert.Equal(b.t, version, b.floors().Installed)
	assert.Equal(b.t, os.FileMode(0o755), b.mode(BinaryPath))

	for _, p := range []string{BinaryPrevPath, UpgradingPath, filepath.Dir(BinaryPath) + "/" + binaryNew} {
		assert.False(b.t, b.exists(p), "%s is left behind", p)
	}
}

// snapshot is every file under the bastion's root with its content.
func (b *upgradeBench) snapshot() map[string]string {
	b.t.Helper()

	out := map[string]string{}

	require.NoError(b.t, filepath.WalkDir(b.root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		out[p] = string(mustRead(b.t, p))

		return nil
	}))

	return out
}

// requireUntouched runs f and checks that it changed no file and called no
// system tool.
func (b *upgradeBench) requireUntouched(f func()) {
	b.t.Helper()

	files, calls := b.snapshot(), b.sys.callList()

	f()

	assert.Equal(b.t, files, b.snapshot(), "a refused upgrade changes no file")
	assert.Equal(b.t, calls, b.sys.callList(), "a refused upgrade runs nothing")
}

func TestUpgrade_ReplacesTheWorkerAndKeepsItsEnrollment(t *testing.T) {
	t.Parallel()

	b := newUpgradeBench(t)
	dir := workerDirPath(t)
	before := b.snapshot()
	calls := len(b.sys.callList())

	out, err := b.run(b.from)
	require.NoError(t, err)
	assert.Equal(t, Upgraded{Version: "1.5.0", From: "1.4.0"}, out)
	b.requireSettled("1.5.0")
	assert.Equal(t, "1.3.0", b.floors().Minimum)
	assert.Equal(t, []string{"systemctl restart " + workerUnit(t)}, b.sys.callList()[calls:])

	after := b.snapshot()
	for p, content := range before {
		if strings.HasPrefix(p, b.path(dir)) || strings.HasPrefix(p, b.path(EtcDir)) {
			assert.Equal(t, content, after[p], "%s changed", p)
		}
	}

	b.requireUntouched(func() {
		out, err := b.run(b.from)
		require.NoError(t, err)
		assert.Equal(t, Upgraded{Version: "1.5.0", Already: true}, out)
	})
}

// The floors rise only once the new worker has connected, and the lock that
// keeps jobs out is held until then.
func TestUpgrade_HoldsJobsOutUntilTheWorkerConnected(t *testing.T) {
	t.Parallel()

	b := newUpgradeBench(t)
	store := ownerrecord.NewDirStore(b.path(ownerrecord.DefaultDir))

	var steps []string

	b.host.reached = func(step string) {
		steps = append(steps, step)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		_, err := store.RLock(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded, "a job got in at %q", step)

		if step != "raised" && step != "unmarked" {
			assert.Equal(t, "1.4.0", b.floors().Installed, "the floors rose by %q", step)
		}
	}

	_, err := b.run(b.from)
	require.NoError(t, err)
	assert.Equal(t, []string{"kept", "marked", "swapped", "restarted", "connected", "raised", "unmarked"}, steps)

	free, err := store.RLock(context.Background())
	require.NoError(t, err)
	require.NoError(t, free())
}

func TestUpgrade_RefusesARunningJob(t *testing.T) {
	t.Parallel()

	b := newUpgradeBench(t)

	free, err := ownerrecord.NewDirStore(b.path(ownerrecord.DefaultDir)).RLock(context.Background())
	require.NoError(t, err)

	b.host.upgrade.lockWait = 50 * time.Millisecond

	b.requireUntouched(func() {
		_, err := b.run(b.from)
		require.ErrorIs(t, err, ErrWorkerBusy)
	})

	b.host.upgrade.lockWait = time.Minute

	require.NoError(t, free())

	_, err = b.run(b.from)
	require.NoError(t, err)
	b.requireSettled("1.5.0")
}

// A bastion that has no owner record yet can run no job.
func TestUpgrade_NeedsNoOwnerRecord(t *testing.T) {
	t.Parallel()

	b := newUpgradeBench(t)
	require.NoError(t, os.RemoveAll(b.path(ownerrecord.DefaultDir)))

	_, err := b.run(b.from)
	require.NoError(t, err)
	b.requireSettled("1.5.0")
	assert.False(t, b.exists(ownerrecord.DefaultDir))
}

func TestUpgrade_RefusesABastionWithNoEnrolledWorker(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		arrange func(b *upgradeBench)
		want    error
	}{
		"no worker binary": {func(b *upgradeBench) {
			require.NoError(b.t, os.Remove(b.path(BinaryPath)))
		}, ErrNotEnrolled},
		"no floors": {func(b *upgradeBench) {
			require.NoError(b.t, os.Remove(b.path(enroll.TrustDir+"/"+enroll.FloorsFile)))
		}, ErrNotEnrolled},
		"an unfinished install": {func(b *upgradeBench) {
			require.NoError(b.t, os.Mkdir(b.path(PendingDir), 0o700))
		}, ErrNotEnrolled},
		"an unfinished retire": {func(b *upgradeBench) {
			b.write(RetiringPath, "{}\n", 0o600)
		}, ErrRetireUnfinished},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newUpgradeBench(t)
			tc.arrange(b)
			b.requireUntouched(func() {
				_, err := b.run(b.from)
				require.ErrorIs(t, err, tc.want)
			})
		})
	}
}

// Every check of the install's chain holds for an upgrade too, before
// anything changes.
func TestUpgrade_RefusesEachLinkOfTheChain(t *testing.T) {
	t.Parallel()

	flip := func(t *testing.T, path string) {
		t.Helper()

		raw := mustRead(t, path)
		raw[len(raw)/2] ^= 1
		require.NoError(t, os.WriteFile(path, raw, 0o644))
	}

	for name, tc := range map[string]struct {
		spec   releaseSpec
		change func(t *testing.T, dir string)
		code   string
		rule   bool
	}{
		"a statement no root signed": {spec: releaseSpec{version: "1.5.0", statementKey: seededKey(99)}, code: enroll.CodeSignatureInvalid},
		"a manifest another key signed": {
			spec: releaseSpec{version: "1.5.0", manifestKey: seededKey(98)}, code: enroll.CodeSignatureInvalid,
		},
		"a version below the floor": {spec: releaseSpec{version: "1.3.9"}, code: enroll.CodeVersionBelowFloor},
		"a changed binary": {
			spec:   releaseSpec{version: "1.5.0"},
			change: func(t *testing.T, dir string) { t.Helper(); flip(t, dir+"/bloc-worker-linux-"+testArch) },
			code:   enroll.CodeDigestMismatch,
		},
		"a short binary": {
			spec: releaseSpec{version: "1.5.0"},
			change: func(t *testing.T, dir string) {
				t.Helper()
				require.NoError(t, os.Truncate(dir+"/bloc-worker-linux-"+testArch, 100))
			},
			code: enroll.CodeDigestMismatch,
		},
		"a linked binary": {
			spec: releaseSpec{version: "1.5.0"},
			change: func(t *testing.T, dir string) {
				t.Helper()

				p := dir + "/bloc-worker-linux-" + testArch
				require.NoError(t, os.Rename(p, dir+"/real"))
				require.NoError(t, os.Symlink(dir+"/real", p))
			},
			rule: true,
		},
		"a linked manifest": {
			spec: releaseSpec{version: "1.5.0"},
			change: func(t *testing.T, dir string) {
				t.Helper()

				p := dir + "/" + enroll.ManifestFile
				require.NoError(t, os.Rename(p, dir+"/real"))
				require.NoError(t, os.Symlink(dir+"/real", p))
			},
			rule: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newUpgradeBench(t)
			dir := newerRelease(t, tc.spec).lay(t)

			if tc.change != nil {
				tc.change(t, dir)
			}

			b.requireUntouched(func() {
				_, err := b.run(dir)
				require.Error(t, err)

				if tc.rule {
					require.ErrorIs(t, err, enroll.ErrFileRule)
				} else {
					assert.Equal(t, tc.code, enroll.CodeOf(err))
				}
			})
		})
	}
}

// Each missing file of the set but the revocation is refused.
func TestUpgrade_RefusesAMissingFile(t *testing.T) {
	t.Parallel()

	b := newUpgradeBench(t)

	for _, name := range []string{
		enroll.ManifestFile, enroll.ManifestSigFile, enroll.StatementFile, enroll.StatementSigFile, "bloc-worker-linux-" + testArch,
	} {
		p := filepath.Join(b.from, name)
		raw := mustRead(t, p)
		require.NoError(t, os.Remove(p))

		b.requireUntouched(func() {
			_, err := b.run(b.from)
			require.ErrorIs(t, err, ErrMissing, name)
			assert.Contains(t, err.Error(), name)
		})

		require.NoError(t, os.WriteFile(p, raw, 0o644))
	}
}

// The bytes that were verified are the ones installed, so a file swapped
// after the checks changes nothing.
func TestUpgrade_InstallsTheBytesItVerified(t *testing.T) {
	t.Parallel()

	b := newUpgradeBench(t)
	p := filepath.Join(b.from, "bloc-worker-linux-"+testArch)

	b.host.reached = func(step string) {
		if step == "kept" {
			require.NoError(t, os.WriteFile(p, []byte("swapped after the checks"), 0o644))
		}
	}

	_, err := b.run(b.from)
	require.NoError(t, err)
	b.requireSettled("1.5.0")
}

// A new worker that doesn't report its connection is replaced by the old
// one, and the error says so and says which workers never report.
func TestUpgrade_GoesBackWhenNoConnectionIsReported(t *testing.T) {
	t.Parallel()

	for name, report := range map[string]func(b *upgradeBench){
		"no file":          func(*upgradeBench) {},
		"an earlier run's": func(b *upgradeBench) { b.report("1.5.0", strings.Repeat("e", 32)) },
		"another version's": func(b *upgradeBench) {
			b.report("1.4.0", fmt.Sprintf("%032x", 1))
		},
		"no run's": func(b *upgradeBench) { b.report("1.5.0", "") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newUpgradeBench(t)
			b.mute["1.5.0"] = true
			report(b)

			floors := b.floors()

			_, err := b.run(b.from)
			require.ErrorIs(t, err, ErrNotConnected)
			assert.Contains(t, err.Error(), "the old worker 1.4.0 is back and was started")
			assert.Contains(t, err.Error(), "A worker built before this feature never reports its connection")
			b.requireSettled("1.4.0")
			assert.Equal(t, floors, b.floors())
			assert.Equal(t, 2, b.runs, "the new worker and then the old one were started")
		})
	}
}

func TestUpgrade_GoesBackWhenAStepFails(t *testing.T) {
	t.Parallel()

	t.Run("the restart", func(t *testing.T) {
		t.Parallel()

		b := newUpgradeBench(t)
		start := b.sys.onSystemctl
		b.sys.onSystemctl = func(ctx context.Context, args ...string) error {
			if b.versionOf(string(b.read(BinaryPath))) == "1.5.0" {
				return errors.New("the unit did not start")
			}

			return start(ctx, args...)
		}

		_, err := b.run(b.from)
		require.ErrorContains(t, err, "the unit did not start")
		b.requireSettled("1.4.0")
	})

	t.Run("a connected file another user owns", func(t *testing.T) {
		t.Parallel()

		b := newUpgradeBench(t)
		b.ownedByOther(workerDirPath(t) + "/" + connectedFile)

		_, err := b.run(b.from)
		require.ErrorIs(t, err, enroll.ErrFileRule)
		b.requireSettled("1.4.0")
	})

	t.Run("an operator who stops the wait", func(t *testing.T) {
		t.Parallel()

		b := newUpgradeBench(t)
		b.mute["1.5.0"] = true
		b.host.upgrade.connect = time.Minute

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		b.host.reached = func(step string) {
			if step == "restarted" {
				cancel()
			}
		}

		_, err := b.host.Upgrade(ctx, b.next.roots, testArch, b.from)
		require.ErrorIs(t, err, context.Canceled)
		b.requireSettled("1.4.0")
	})
}

// cutShort is what a test panics with where it cuts an upgrade short.
type cutShort struct{}

// runUntil runs an upgrade that ends at step as a kill would end it, with
// nothing after the step run but the release of the locks, which the
// system frees for a dead process. It reports whether the step came.
func (b *upgradeBench) runUntil(step, from string) (cut bool) {
	b.host.reached = func(s string) {
		if s == step {
			panic(cutShort{})
		}
	}

	defer func() {
		b.host.reached = nil

		if r := recover(); r != nil {
			if _, ok := r.(cutShort); !ok {
				panic(r)
			}

			cut = true
		}
	}()

	_, _ = b.run(from)

	return false
}

// An upgrade cut short after any step leaves a whole binary in place. The
// next run then ends the upgrade, takes it back when it is asked for the
// old version, or goes on to a newer one, and leaves nothing behind.
func TestUpgrade_RecoversFromACutAfterEachStep(t *testing.T) {
	t.Parallel()

	forward := []string{"kept", "marked", "swapped", "restarted", "connected", "raised", "unmarked"}
	back := []string{"kept", "marked", "swapped", "restarted", "restored", "restarted old", "unmarked"}

	type start struct {
		step string
		mute bool
	}

	var starts []start
	for _, s := range forward {
		starts = append(starts, start{step: s})
	}

	for _, s := range back[3:] {
		starts = append(starts, start{step: s, mute: true})
	}

	for _, s := range starts {
		t.Run(fmt.Sprintf("%s mute=%v", s.step, s.mute), func(t *testing.T) {
			t.Parallel()

			for _, next := range []string{"same", "old", "newer", "still mute"} {
				b := newUpgradeBench(t)
				b.mute["1.5.0"] = s.mute
				require.True(t, b.runUntil(s.step, b.from), "the upgrade never came to %q", s.step)

				// The binary is whole, which versionOf checks. A power cut
				// starts the unit again, on whatever is in place.
				b.versionOf(string(b.read(BinaryPath)))
				require.NoError(t, b.systemctl(context.Background(), "restart", workerUnit(t)))

				raised := b.floors().Installed == "1.5.0"

				switch next {
				case "same":
					b.mute["1.5.0"] = false
					_, err := b.run(b.from)
					require.NoError(t, err)
					b.requireSettled("1.5.0")
				case "old":
					_, err := b.run(b.old.lay(t))
					if raised {
						assert.Equal(t, enroll.CodeVersionBelowFloor, enroll.CodeOf(err))

						continue
					}

					require.NoError(t, err)
					b.requireSettled("1.4.0")
				case "newer":
					_, err := b.run(newerRelease(t, releaseSpec{version: "1.6.0"}).lay(t))
					require.NoError(t, err)
					b.requireSettled("1.6.0")
				case "still mute":
					b.mute["1.5.0"] = true
					_, err := b.run(b.from)

					if raised {
						require.NoError(t, err)
						b.requireSettled("1.5.0")

						continue
					}

					require.ErrorIs(t, err, ErrNotConnected)
					b.requireSettled("1.4.0")
				}
			}
		})
	}
}

// A refused run leaves an unfinished upgrade as it is, and says so.
func TestUpgrade_ARefusalNamesTheUnfinishedUpgrade(t *testing.T) {
	t.Parallel()

	b := newUpgradeBench(t)
	require.True(t, b.runUntil("swapped", b.from))

	b.requireUntouched(func() {
		_, err := b.run(t.TempDir())
		require.ErrorIs(t, err, ErrMissing)
		assert.Contains(t, err.Error(), "an earlier upgrade from 1.4.0 to 1.5.0 stopped partway")
	})
}

func TestUpgrade_RefusesASecondUpgradeBesideIt(t *testing.T) {
	t.Parallel()

	b := newUpgradeBench(t)
	other := b.host

	var second error

	b.host.reached = func(step string) {
		if step == "kept" {
			_, second = other.Upgrade(context.Background(), b.next.roots, testArch, b.from)
		}
	}

	_, err := b.run(b.from)
	require.NoError(t, err)
	require.ErrorIs(t, second, ErrUpgradeRunning)
	b.requireSettled("1.5.0")
}

// A retire clears an unfinished upgrade, so its old binary can never go
// back over the worker of a later enrollment.
func TestRetire_ClearsAnUnfinishedUpgrade(t *testing.T) {
	t.Parallel()

	b := newUpgradeBench(t)
	require.True(t, b.runUntil("swapped", b.from))

	_, err := b.host.Retire(context.Background())
	require.NoError(t, err)

	for _, p := range []string{BinaryPath, BinaryPrevPath, UpgradingPath} {
		assert.False(t, b.exists(p), p)
	}
}

// The managing system gives a job up after two minutes of failed starts,
// so everything an upgrade does while it keeps jobs out must end well
// before that, going back included.
func TestUpgrade_BoundsHowLongItKeepsJobsOut(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 100*time.Second, upgradeHold)
	assert.Equal(t, upgradeHold, 2*upgradeStart+upgradeConnect+upgradeFiles)
	assert.Equal(t, upgradeBounds{
		lockWait: upgradeLockWait, start: upgradeStart, connect: upgradeConnect, poll: upgradePoll,
	}, Host{}.bounds())

	// Systemd that never answers costs two starts and no more.
	b := newUpgradeBench(t)
	b.host.upgrade.start = 40 * time.Millisecond
	b.sys.onSystemctl = func(ctx context.Context, _ ...string) error {
		_, ok := ctx.Deadline()
		assert.True(t, ok, "systemctl runs with no bound")
		<-ctx.Done()

		return ctx.Err()
	}

	_, err := b.run(b.from)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "the old worker 1.4.0 is back in place, but starting it failed")
	assert.Equal(t, "1.4.0", b.versionOf(string(b.read(BinaryPath))))
	assert.True(t, b.exists(UpgradingPath), "the marker stays for the next run")
}

func TestParseInvocation(t *testing.T) {
	t.Parallel()

	id := strings.Repeat("0a", 16)
	got, err := parseInvocation("a.service", []byte(id+"\n"))
	require.NoError(t, err)
	assert.Equal(t, id, got)

	for _, bad := range []string{"", "\n", "InvocationID=" + id, id + "\n" + id} {
		_, err := parseInvocation("a.service", []byte(bad))
		require.Error(t, err, bad)
	}
}
