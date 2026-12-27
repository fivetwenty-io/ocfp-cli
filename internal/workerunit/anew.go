package workerunit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// The commands the enrollment's sentences name, as a person runs them on
// the bastion.
const (
	anewCommandLine   = "sudo ocfp worker enroll prepare --start --anew"
	retireCommandLine = "sudo ocfp worker retire"
)

// ErrAnewRunning refuses a new request beside another one, or beside an
// upgrade, which holds the same lock.
var ErrAnewRunning = errors.New("another new request or an upgrade is running on this bastion, " +
	"so this one changed nothing")

// DroppedSentence says what a new request does to the old one. Root can't
// tell whether somebody approved the old request, because an approval may
// not have reached the bastion yet, and because only the unprivileged
// service would have written it down. So it is a sentence and not a check.
func DroppedSentence(old string) string {
	return "This drops the request " + old + " and its keys. If somebody approved it already, " +
		"its worker never starts, so remove that worker in the bloc's workers panel."
}

// SetupAnew drops the bastion's enrollment request and signs a new one with
// new keys, for a bastion whose request was rejected or whose worker a
// person removed before it was installed. It keeps the enrollment address
// and the host key, and then it starts the enrollment service.
//
// It signs the new request before it touches the old one, so a signature
// that fails leaves the old request in use. Then it calls dropping with the
// old request's id, when there is one, stops the service and the install
// job, and replaces the request. It changes nothing on a bastion whose
// worker is installed, where it returns ErrWorkerInstalled, or
// ErrInstallUnfinished while the install job still has work to do. It
// returns ErrNotConfigured on a bastion with no enrollment address.
//
// It holds the lock on EtcDir that an upgrade takes, so two of them never
// run at once.
func (h Host) SetupAnew(ctx context.Context, dropping func(old string)) (Prepared, error) {
	if err := h.refuseInstalled(); err != nil {
		return Prepared{}, err
	}

	in, err := h.ReadInputs()
	if err != nil {
		return Prepared{}, err
	}

	unlock, err := lockDir(h.p(EtcDir))
	if errors.Is(err, ErrUpgradeRunning) {
		return Prepared{}, ErrAnewRunning
	}

	if err != nil {
		return Prepared{}, err
	}

	defer unlock()

	keys, err := h.newRequest(ctx, in)
	if err != nil {
		return Prepared{}, err
	}

	svcUID, svcGID, err := h.serviceIDs(ctx, true)
	if err != nil {
		return Prepared{}, err
	}

	if err := h.prepareDirs(svcUID, svcGID); err != nil {
		return Prepared{}, err
	}

	old, err := h.replaceable(svcUID)
	if err != nil {
		return Prepared{}, err
	}

	if old != "" {
		dropping(old)
	}

	if err := h.stopEnrollment(ctx); err != nil {
		return Prepared{}, err
	}

	if err := h.replaceRequest(ctx, keys, svcUID, svcGID); err != nil {
		return Prepared{}, fmt.Errorf("the old request is dropped and the new one is not in use yet; "+
			"run '%s' again: %w", anewCommandLine, err)
	}

	out, err := describe(in, keys.request)
	if err != nil {
		return Prepared{}, err
	}

	out.Signed = true

	h.logf("prepared a new enrollment request for bloc %s, request %s", in.Bloc, out.RequestID)

	return out, nil
}

// refuseInstalled refuses a new request on a bastion whose worker took its
// place, and names what ends that worker's enrollment.
func (h Host) refuseInstalled() error {
	v := installedVersion(h.Layout)
	if v == "" {
		return nil
	}

	const then = "and then the command that the bloc's Workers tab shows"

	if h.finished() == "" {
		return fmt.Errorf("%w with '%s', %s", ErrInstallUnfinished, retireCommandLine, then)
	}

	return fmt.Errorf("%w (version %s), and nothing changed; to enroll this bastion anew, run '%s' on the bastion, %s",
		ErrWorkerInstalled, v, retireCommandLine, then)
}

// replaceable holds every file a new request replaces to the file rules
// before anything stops, and returns the old request's id, or nothing when
// there is no old request.
func (h Host) replaceable(svcUID int) (string, error) {
	old := ""

	for _, name := range []string{workerSeedFile, installSeedFile, signatureFile, progressFile, attestationFile} {
		b, err := h.Rules.ReadFound(h.p(PendingDir), name, h.pendingFile())

		switch {
		case errors.Is(err, ErrMissing):
		case err != nil:
			return "", err
		case name == attestationFile:
			old = enroll.Request{Attestation: b}.ID()
		}
	}

	for _, f := range serviceCopies(pendingKeys{}, h.RootUID, h.RootGID, svcUID, svcUID) {
		_, err := h.Rules.ReadFound(h.p(StateDir), f.name, f.expect())
		if err != nil && !errors.Is(err, ErrMissing) {
			return "", err
		}
	}

	return old, nil
}

// stopEnrollment stops the enrollment service and the install job, so
// neither uses the old request while it is replaced. When one doesn't stop,
// or an install finished first, the units go back to work and the old
// request stays.
func (h Host) stopEnrollment(ctx context.Context) error {
	if _, err := os.Lstat(h.p(unitsDir + "/" + EnrollUnit)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	err := h.Sys.Systemctl(ctx, "stop", InstallPathUnit, EnrollUnit)
	if err == nil {
		err = h.Sys.Systemctl(ctx, "stop", InstallServiceUnit)
	}

	if err != nil {
		err = fmt.Errorf("stopping the enrollment service, so the old request is kept: %w", err)
	} else {
		err = h.refuseInstalled()
	}

	if err == nil || errors.Is(err, ErrWorkerInstalled) {
		return err
	}

	// The units go back even when the command itself was interrupted.
	back := h.Sys.Systemctl(context.WithoutCancel(ctx), "start", InstallPathUnit, EnrollUnit)
	if back != nil {
		h.logf("starting the enrollment service again: %v", back)
	}

	return err
}

// replaceRequest puts keys in the place of the old request and starts the
// service with it. The staged download stays, because its attempt number
// tells the service which install status is an old one's.
func (h Host) replaceRequest(ctx context.Context, keys pendingKeys, svcUID, svcGID int) error {
	if err := h.Rules.Remove(h.p(PendingDir), progressFile); err != nil {
		return err
	}

	if err := h.keepRequest(keys); err != nil {
		return err
	}

	if err := h.placeCopies(keys, svcUID, svcGID); err != nil {
		return err
	}

	if err := h.InstallUnits(ctx); err != nil {
		return err
	}

	return h.StartService(ctx)
}

// BlocName is the name of the bloc the bastion serves, or nothing when the
// bootstrap has not written it.
func (h Host) BlocName() string {
	b, err := h.readRoot(BlocPath, Expect{UID: h.RootUID, Mode: 0o644, Limit: 64})
	if err != nil {
		return ""
	}

	name := strings.TrimSpace(string(b))
	if !enroll.ValidBloc(name) {
		return ""
	}

	return name
}
