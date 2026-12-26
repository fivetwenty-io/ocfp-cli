package workerunit

import (
	"context"
	"errors"
	"strings"
)

const (
	// BusyMarker starts the line 'worker when-idle' prints when it ran
	// nothing, and one of the reasons below follows it.
	BusyMarker = "worker-busy:"

	// BusyJob means that a job is running.
	BusyJob = "job"

	// BusyUpgrade means that an upgrade of the worker is running.
	BusyUpgrade = "upgrade"
)

// WhenIdle runs run while the worker runs no job, for a change that
// restarts the worker. It takes the lock an upgrade takes, so no job starts
// until run is done, and beside a running job it returns ErrWorkerBusy and
// runs nothing. An upgrade holds that lock too, and WhenIdle reports one as
// ErrUpgradeRunning. With no owner record's directory there is no job to
// wait for, so run runs. A lock it can't read is an error, because a job
// might hold it.
//
// uid is the operator, whose jobs the lock keeps out.
func (h Host) WhenIdle(ctx context.Context, uid int, run func(context.Context) error) error {
	free, err := h.lockJobs(ctx, uid)

	switch {
	case errors.Is(err, ErrWorkerBusy) && h.upgradeRunning():
		return ErrUpgradeRunning
	case err != nil:
		return err
	}

	defer func() {
		if err := free(); err != nil {
			h.logf("releasing the owner record's lock: %v", err)
		}
	}()

	return run(ctx)
}

// upgradeRunning reports whether an upgrade holds EtcDir's lock.
func (h Host) upgradeRunning() bool {
	unlock, err := lockDir(h.p(EtcDir))
	if err == nil {
		unlock()
	}

	return errors.Is(err, ErrUpgradeRunning)
}

// BusyLine returns the line that says why WhenIdle ran nothing, or nothing
// when err is not such a reason.
func BusyLine(err error) string {
	switch {
	case errors.Is(err, ErrWorkerBusy):
		return BusyMarker + " " + BusyJob
	case errors.Is(err, ErrUpgradeRunning):
		return BusyMarker + " " + BusyUpgrade
	default:
		return ""
	}
}

// ParseBusy returns the reason in out's busy line, or nothing when the
// command ran.
func ParseBusy(out string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if reason, ok := strings.CutPrefix(line, BusyMarker); ok {
			return strings.TrimSpace(reason)
		}
	}

	return ""
}
