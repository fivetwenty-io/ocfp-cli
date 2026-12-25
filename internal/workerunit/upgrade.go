package workerunit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

const (
	// BinaryPrevPath is the old worker binary, which an upgrade keeps
	// beside the new one until the new worker has connected.
	BinaryPrevPath = BinaryPath + ".prev"

	// UpgradingPath is root-only at mode 0600. It names the two versions
	// while an upgrade runs, so the next run knows that one stopped
	// partway. An upgrade removes it once the worker has settled.
	UpgradingPath = EtcDir + "/" + upgradingFile

	upgradingFile = "upgrading"

	// connectedFile is what the worker writes in its directory once its
	// managing system first answers it.
	connectedFile = "connected.json"
)

// The bounds of an upgrade. The upgrade keeps every job out while it holds
// the owner record's lock, and the managing system gives a job up once it
// has failed to start for two minutes. So the hold is bounded by
// upgradeHold, which is the sum of everything done under the lock: the new
// worker's start, the wait for it to connect, the old worker's start when
// the new one doesn't, and the file steps between them.
const (
	upgradeStart   = 15 * time.Second
	upgradeConnect = 60 * time.Second
	upgradeFiles   = 10 * time.Second
	upgradeHold    = upgradeStart + upgradeConnect + upgradeStart + upgradeFiles // 100 s

	// upgradeLockWait is how long an upgrade waits for the lock before it
	// reports a running job. It holds nothing while it waits.
	upgradeLockWait = 5 * time.Second

	// upgradePoll is how often the upgrade looks for the connected file.
	upgradePoll = time.Second
)

var (
	// ErrNotEnrolled refuses an upgrade on a bastion with no finished
	// enrollment, which has no worker to replace.
	ErrNotEnrolled = errors.New("this bastion has no enrolled bloc worker, so there is nothing to upgrade")

	// ErrRetireUnfinished refuses an upgrade while a retire that stopped
	// partway waits to be finished.
	ErrRetireUnfinished = errors.New("a retire of this worker stopped partway; run 'sudo ocfp worker retire' to finish it")

	// ErrWorkerBusy refuses an upgrade while the worker runs a job,
	// because a restart could end it.
	ErrWorkerBusy = errors.New("the worker is running a job, so nothing changed; run the upgrade again when the job has ended")

	// ErrUpgradeRunning refuses a second upgrade beside a running one.
	ErrUpgradeRunning = errors.New("another upgrade is running on this bastion, so this one changed nothing")

	// ErrNotConnected reports a new worker that never said it reached
	// its managing system, after which the old one is back.
	ErrNotConnected = errors.New("the new worker did not report a connection to its managing system")
)

// Upgraded is what an upgrade did.
type Upgraded struct {
	Version string `json:"version"`
	// From is the version the worker ran before, when it changed.
	From string `json:"from,omitempty"`
	// Already reports a worker that ran this version before, where the
	// upgrade changed nothing.
	Already bool `json:"already,omitempty"`
	// Settled reports that an earlier upgrade had stopped partway and that
	// this run finished it or took it back.
	Settled bool `json:"settled,omitempty"`
}

// upgradeMarker is what UpgradingPath holds.
type upgradeMarker struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// upgradePlan is the enrolled worker an upgrade replaces, read without
// changing anything.
type upgradePlan struct {
	unit    string
	version string
	worker  workerDir
	marker  upgradeMarker
	// unfinished reports an earlier upgrade that stopped partway.
	unfinished bool
}

// Upgrade is the root step that replaces the enrolled worker's binary with
// the one in from, a directory that holds a release's manifest set and
// binaries. It verifies them exactly as the install job does, before it
// changes anything, and it installs the bytes it verified. The worker's
// keys, its ID, and its enrollment stay as they are.
//
// It takes the owner record's lock, which every job holds until it ends, so
// it refuses while a job runs and no job starts until it is done. It keeps
// the old binary, puts the new one in its place, restarts the worker, and
// waits for it to report that its managing system answered. Only then do
// the version floors rise. When the report doesn't come, the old binary
// goes back and the old worker starts again.
//
// Each binary takes its place with one rename, so a run that is cut short
// leaves the old or the new one whole. The marker tells the next run, which
// first takes the change back, or finishes it when the floors had risen.
func (h Host) Upgrade(ctx context.Context, roots sigchain.Trust, arch, from string) (Upgraded, error) {
	if err := h.checkEnrolled(); err != nil {
		return Upgraded{}, err
	}

	unlock, err := lockDir(h.p(EtcDir))
	if err != nil {
		return Upgraded{}, err
	}
	defer unlock()

	plan, err := h.planUpgrade()
	if err != nil {
		return Upgraded{}, err
	}

	trust, err := enroll.ReadTrust(h.p(enroll.TrustDir))
	if err != nil {
		return Upgraded{}, err
	}

	rel, err := h.verifyRelease(roots, trust, arch, releaseDir{
		dir:    from,
		binary: func(b enroll.Binary) string { return b.Name },
		want:   func(limit int64) Expect { return Expect{AnyOwner: true, Limit: limit} },
	})
	if err != nil {
		return Upgraded{}, unfinishedHint(plan, err)
	}

	same := enroll.CompareVersions(rel.version(), plan.version) == 0

	if same && !plan.unfinished {
		// An upgrade that was cut short right at its start or its end left
		// only a second binary behind.
		if err := h.removeSpares(); err != nil {
			return Upgraded{}, err
		}

		h.logf("the bloc worker is at %s already", plan.version)

		return Upgraded{Version: plan.version, Already: true}, nil
	}

	if !same {
		// The new binary is on disk before the lock is taken, so the lock
		// is held only for the rename.
		if err := h.writeNewBinary(rel.binary); err != nil {
			return Upgraded{}, err
		}
	}

	out, err := h.upgradeQuiet(ctx, plan, trust, rel, same)
	if err != nil {
		if rerr := h.Rules.Remove(h.p(filepath.Dir(BinaryPath)), binaryNew); rerr != nil {
			h.logf("removing the unused new binary: %v", rerr)
		}
	}

	return out, err
}

// upgradeQuiet does the part of an upgrade during which no job may run.
func (h Host) upgradeQuiet(ctx context.Context, plan upgradePlan, trust enroll.TrustState, rel release, same bool) (Upgraded, error) {
	free, err := h.lockJobs(ctx, plan.worker.uid)
	if err != nil {
		return Upgraded{}, unfinishedHint(plan, err)
	}

	defer func() {
		if err := free(); err != nil {
			h.logf("releasing the owner record's lock: %v", err)
		}
	}()

	if plan.unfinished {
		if err := h.settleFiles(plan); err != nil {
			return Upgraded{}, err
		}
	}

	if same {
		return h.settled(ctx, plan)
	}

	marker := upgradeMarker{From: plan.version, To: rel.version()}
	if err := h.swap(marker); err != nil {
		return Upgraded{}, h.goBack(ctx, plan, marker, err)
	}

	if err := h.startAndWait(ctx, plan, marker.To); err != nil {
		return Upgraded{}, h.goBack(ctx, plan, marker, err)
	}

	h.at("connected")

	if err := h.raiseFloors(trust.Raise(rel.verified)); err != nil {
		return Upgraded{}, fmt.Errorf("the new worker %s is connected, but its version floors did not rise; "+
			"run the upgrade again to finish it: %w", marker.To, err)
	}

	h.at("raised")

	if err := h.clearUpgrade(); err != nil {
		return Upgraded{}, fmt.Errorf("the worker is upgraded to %s, but the upgrade left files behind; "+
			"run it again to clear them: %w", marker.To, err)
	}

	h.logf("upgraded the bloc worker from %s to %s", marker.From, marker.To)

	return Upgraded{Version: marker.To, From: marker.From, Settled: plan.unfinished}, nil
}

// checkEnrolled refuses a bastion whose enrollment has not finished, or
// whose worker is being retired.
func (h Host) checkEnrolled() error {
	if h.present(RetiringPath) {
		return ErrRetireUnfinished
	}

	if h.finished() == "" {
		return ErrNotEnrolled
	}

	return nil
}

// planUpgrade reads what an upgrade replaces. The caller holds EtcDir's
// lock, so no other upgrade changes it.
func (h Host) planUpgrade() (upgradePlan, error) {
	if err := h.checkEnrolled(); err != nil {
		return upgradePlan{}, err
	}

	plan := upgradePlan{version: h.finished()}

	raw, err := h.readRoot(BlocPath, Expect{UID: h.RootUID, Mode: 0o644, Limit: 64})
	if err != nil {
		return upgradePlan{}, fmt.Errorf("reading the bloc name: %w", err)
	}

	bloc := strings.TrimSpace(string(raw))

	if plan.unit, err = UnitName(bloc); err != nil {
		return upgradePlan{}, fmt.Errorf("%s: %w", BlocPath, err)
	}

	if plan.worker, err = h.workerDir(bloc); err != nil {
		return upgradePlan{}, err
	}

	b, err := h.readRoot(UpgradingPath, Expect{UID: h.RootUID, Mode: 0o600, Limit: enroll.MaxSmallFile})
	if errors.Is(err, ErrMissing) {
		return plan, nil
	}

	if err != nil {
		return upgradePlan{}, err
	}

	if err := json.Unmarshal(b, &plan.marker); err != nil {
		return upgradePlan{}, fmt.Errorf("%s does not decode: %w", UpgradingPath, err)
	}

	plan.unfinished = true

	return plan, nil
}

// unfinishedHint adds, to a refusal that changed nothing, that an earlier
// upgrade is still unfinished.
func unfinishedHint(plan upgradePlan, err error) error {
	if !plan.unfinished {
		return err
	}

	return fmt.Errorf("%w (an earlier upgrade from %s to %s stopped partway, and it stays that way until an upgrade runs)",
		err, plan.marker.From, plan.marker.To)
}

// lockJobs takes the owner record's lock for the operator uid. A bastion
// with no owner record's directory runs no job, because every job is
// checked against the record, so there is nothing to lock.
func (h Host) lockJobs(ctx context.Context, uid int) (func() error, error) {
	wait, cancel := context.WithTimeout(ctx, h.bounds().lockWait)
	defer cancel()

	free, err := ownerrecord.NewDirStore(h.p(ownerrecord.DefaultDir)).LockQuiet(wait, uid)

	switch {
	case err == nil:
		return free, nil
	case errors.Is(err, ownerrecord.ErrNoRecord):
		return func() error { return nil }, nil
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		return nil, ErrWorkerBusy
	default:
		return nil, fmt.Errorf("checking for a running job, so nothing changed: %w", err)
	}
}

// swap keeps the old binary under its second name, writes the marker, and
// renames the new binary into place. Each step is on disk before the next
// one starts, so a cut at any point leaves a whole binary in place and,
// from the rename on, the marker and the old binary beside it.
func (h Host) swap(m upgradeMarker) error {
	dir := h.p(filepath.Dir(BinaryPath))

	if err := h.removePrev(); err != nil {
		return err
	}

	if err := os.Link(h.p(BinaryPath), h.p(BinaryPrevPath)); err != nil {
		return fmt.Errorf("keeping the old binary: %w", err)
	}

	if err := syncDir(dir); err != nil {
		return err
	}

	h.at("kept")

	b, err := json.Marshal(m)
	if err != nil {
		return err
	}

	if err := replaceFile(h.p(EtcDir), upgradingFile, append(b, '\n'), 0o600); err != nil {
		return err
	}

	if err := syncDir(h.p(EtcDir)); err != nil {
		return err
	}

	h.at("marked")

	if err := os.Rename(filepath.Join(dir, binaryNew), h.p(BinaryPath)); err != nil {
		return err
	}

	if err := syncDir(dir); err != nil {
		return err
	}

	h.at("swapped")

	return nil
}

// startAndWait restarts the worker and waits for the run it started to
// report, in the worker's directory, that its managing system answered. It
// takes the report only when it names both that run and version.
func (h Host) startAndWait(ctx context.Context, plan upgradePlan, version string) error {
	run, err := h.restart(ctx, plan.unit)
	if err != nil {
		return err
	}

	h.at("restarted")

	b := h.bounds()

	ctx, cancel := context.WithTimeout(ctx, b.connect)
	defer cancel()

	for waited := time.Duration(0); ; waited += b.poll {
		ok, err := h.connected(plan.worker, run, version)
		if err != nil {
			return err
		}

		if ok {
			return nil
		}

		if waited >= b.connect {
			return fmt.Errorf("%w within %s", ErrNotConnected, b.connect)
		}

		if err := h.sleep(ctx, b.poll); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("%w within %s", ErrNotConnected, b.connect)
			}

			return fmt.Errorf("the upgrade was stopped while it waited for the new worker to connect: %w", err)
		}
	}
}

// restart restarts the worker's unit and returns the id systemd gave the
// run it started.
func (h Host) restart(ctx context.Context, unit string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, h.bounds().start)
	defer cancel()

	if err := h.Sys.Systemctl(ctx, "restart", unit); err != nil {
		return "", fmt.Errorf("restarting %s: %w", unit, err)
	}

	run, err := h.Sys.Invocation(ctx, unit)
	if err != nil {
		return "", fmt.Errorf("reading which run of %s started: %w", unit, err)
	}

	return run, nil
}

// connected reads the worker's connected file, which belongs to the
// worker's user, and reports whether it is run's at version. A file an
// earlier run left names another run and counts as none.
func (h Host) connected(w workerDir, run, version string) (bool, error) {
	b, err := h.Rules.ReadFound(h.p(w.abs), connectedFile, Expect{UID: w.uid, Mode: 0o600, Limit: enroll.MaxSmallFile})
	if errors.Is(err, ErrMissing) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	var c struct {
		Version    string `json:"version"`
		Invocation string `json:"invocation"`
	}

	if err := json.Unmarshal(b, &c); err != nil {
		return false, fmt.Errorf("%s/%s does not decode: %w", w.abs, connectedFile, err)
	}

	return run != "" && c.Invocation == run && c.Version == version, nil
}

// goBack puts the old binary back after cause, starts the old worker, and
// returns the error that says both. It runs to its end even when ctx is
// done, within its own bound.
func (h Host) goBack(ctx context.Context, plan upgradePlan, m upgradeMarker, cause error) error {
	if err := h.restoreBinary(); err != nil {
		return fmt.Errorf("%w; putting the old worker %s back failed too, so run the upgrade again: %w", cause, m.From, err)
	}

	h.at("restored")

	if _, err := h.restart(context.WithoutCancel(ctx), plan.unit); err != nil {
		return fmt.Errorf("%w; the old worker %s is back in place, but starting it failed: %w", cause, m.From, err)
	}

	h.at("restarted old")

	if err := h.clearUpgrade(); err != nil {
		return fmt.Errorf("%w; the old worker %s is back and was started, but clearing the upgrade failed: %w", cause, m.From, err)
	}

	back := fmt.Errorf("%w, so the old worker %s is back and was started, and the version floors did not change", cause, m.From)

	if errors.Is(cause, ErrNotConnected) {
		return fmt.Errorf("%w. A worker built before this feature never reports its connection, "+
			"so an upgrade to one always ends this way", back)
	}

	return back
}

// settleFiles brings the files of an upgrade that stopped partway to one
// end. Once the floors name the new version, that worker had connected, so
// only the leftovers go. Before that the old binary goes back.
func (h Host) settleFiles(plan upgradePlan) error {
	if plan.version == plan.marker.To {
		h.logf("finishing the upgrade from %s to %s that stopped partway", plan.marker.From, plan.marker.To)

		return h.clearUpgrade()
	}

	h.logf("taking back the upgrade from %s to %s that stopped partway", plan.marker.From, plan.marker.To)

	if err := h.restoreBinary(); err != nil {
		return err
	}

	h.at("restored")

	return nil
}

// settled ends a run that was asked for the version the floors name, once
// settleFiles has done its part. When the old binary went back, the worker
// may still run the new one, so it is restarted.
func (h Host) settled(ctx context.Context, plan upgradePlan) (Upgraded, error) {
	if plan.version != plan.marker.To {
		if _, err := h.restart(ctx, plan.unit); err != nil {
			return Upgraded{}, err
		}

		if err := h.clearUpgrade(); err != nil {
			return Upgraded{}, err
		}
	}

	if err := h.removeSpares(); err != nil {
		return Upgraded{}, err
	}

	return Upgraded{Version: plan.version, Settled: true}, nil
}

// restoreBinary renames the kept old binary back into place. With no kept
// one the old binary is in place already, because an upgrade keeps it
// before it writes its marker.
func (h Host) restoreBinary() error {
	err := os.Rename(h.p(BinaryPrevPath), h.p(BinaryPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	// A rename between two names of one file leaves both names.
	if err := h.removePrev(); err != nil {
		return err
	}

	return syncDir(h.p(filepath.Dir(BinaryPath)))
}

// raiseFloors writes the raised trust state and makes it last before the
// marker goes, because the marker is read against it.
func (h Host) raiseFloors(t enroll.TrustState) error {
	if err := enroll.WriteTrust(h.p(enroll.TrustDir), t); err != nil {
		return err
	}

	return syncDir(h.p(enroll.TrustDir))
}

// clearUpgrade removes the marker and then the kept old binary, so a cut
// between the two leaves nothing that a later run could put back.
func (h Host) clearUpgrade() error {
	if err := h.Rules.Remove(h.p(EtcDir), upgradingFile); err != nil {
		return err
	}

	if err := syncDir(h.p(EtcDir)); err != nil {
		return err
	}

	h.at("unmarked")

	return h.removePrev()
}

// removeSpares removes both binaries an upgrade may leave beside the one in
// place.
func (h Host) removeSpares() error {
	if err := h.removePrev(); err != nil {
		return err
	}

	return h.Rules.Remove(h.p(filepath.Dir(BinaryPath)), binaryNew)
}

func (h Host) removePrev() error {
	return h.Rules.Remove(h.p(filepath.Dir(BinaryPrevPath)), filepath.Base(BinaryPrevPath))
}

// upgradeBounds are the bounds of an upgrade, which a test shortens.
type upgradeBounds struct {
	lockWait, start, connect, poll time.Duration
}

func (h Host) bounds() upgradeBounds {
	if h.upgrade != (upgradeBounds{}) {
		return h.upgrade
	}

	return upgradeBounds{lockWait: upgradeLockWait, start: upgradeStart, connect: upgradeConnect, poll: upgradePoll}
}

// sleep waits for d, or until ctx is done.
func (h Host) sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// at marks the end of a step, where a test cuts the upgrade short.
func (h Host) at(step string) {
	if h.reached != nil {
		h.reached(step)
	}
}
