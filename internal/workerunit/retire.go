package workerunit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
)

const (
	// RetiredRoot holds the archives retire makes, each root-only at
	// mode 0700. It sits on the data disk beside DataRoot, so retire
	// moves the worker's directory with a rename and never copies a
	// credential.
	RetiredRoot = "/data/bloc-worker-retired"

	// RetiringPath is root-only at mode 0600. It names the archive while
	// a retire runs, so a rerun after an interruption finishes into the
	// same archive. Retire removes it last.
	RetiringPath = EtcDir + "/" + retiringFile

	retiringFile = "retiring"

	// The archive's directories: the worker's directory as it was, the
	// owner record, and the enrollment files from EtcDir.
	retiredWorker = "worker"
	retiredOwner  = "owner"
	retiredEtc    = "etc"

	// archiveStamp is the UTC time in an archive's name.
	archiveStamp = "20060102T150405Z"
)

// keptWorkerFiles are what the bootstrap put in the worker's directory
// that serve any managing system: the loopback key with its known_hosts,
// and the bastion record. Retire moves them back into the worker's
// directory, because the next worker reads them from there.
var keptWorkerFiles = []string{sshDir, recordFile}

// archiveName is the form of an archive's name under RetiredRoot.
var archiveName = regexp.MustCompile(`^ocfp-[a-z0-9-]+-[0-9]{8}T[0-9]{6}Z$`)

// ErrInstallUnfinished refuses a retire while the install job holds a
// pending directory, because the job has not settled the worker yet.
var ErrInstallUnfinished = errors.New("the install job has not finished; run 'sudo ocfp worker enroll install' " +
	"to finish it, then retire the worker")

// retireBusyError refuses a retire beside a running job or upgrade. It
// wraps the lock's own refusal, whose advice is about an upgrade.
type retireBusyError struct{ err error }

func (e *retireBusyError) Error() string {
	holder, end := "the worker is running a job", "job"
	if errors.Is(e.err, ErrUpgradeRunning) {
		holder, end = "an upgrade of the worker is running", "upgrade"
	}

	return holder + ", so nothing changed; run '" + retireCommandLine + "' again when the " + end + " has ended"
}

func (e *retireBusyError) Unwrap() error { return e.err }

// Retiring is what a retire would do on this bastion, read without
// changing anything.
type Retiring struct {
	Bloc    string `json:"bloc,omitempty"`
	Version string `json:"version,omitempty"`
	Unit    string `json:"unit,omitempty"`
	// Resuming reports an earlier retire that stopped partway, which
	// this one finishes into the same archive.
	Resuming bool `json:"resuming,omitempty"`

	archive string
}

// Installed reports whether there is a worker to retire.
func (r Retiring) Installed() bool { return r.Version != "" || r.Resuming }

// Retired is what a retire did. It names paths and never what a file
// holds.
type Retired struct {
	Retiring

	// NotInstalled reports a bastion with no installed worker, where
	// retire changed nothing.
	NotInstalled bool `json:"notInstalled,omitempty"`
	// Archive is the root-only directory that holds what retire moved.
	Archive string `json:"archive,omitempty"`
	// Archived are the bastion paths retire moved or copied into the
	// archive.
	Archived []string `json:"archived,omitempty"`
	// Restored are the bootstrap's files retire moved back into the
	// worker's directory.
	Restored []string `json:"restored,omitempty"`
	// Removed are the paths retire removed from the bastion. Each of
	// them but the binary has its copy in the archive.
	Removed []string `json:"removed,omitempty"`
}

// retireMarker is what RetiringPath holds.
type retireMarker struct {
	Archive string `json:"archive"`
	Version string `json:"version"`
}

// PlanRetire reads what a retire would do. A bastion with no installed
// worker and no retire in progress gets an empty Retiring. A worker
// whose install job has not finished is refused with
// ErrInstallUnfinished.
func (h Host) PlanRetire() (Retiring, error) {
	m, resuming, err := h.readMarker()
	if err != nil {
		return Retiring{}, err
	}

	version := installedVersion(h.Layout)
	if resuming && version == "" {
		version = m.Version
	}

	if !resuming && version == "" {
		return Retiring{}, nil
	}

	if !resuming {
		if _, err := os.Lstat(h.p(PendingDir)); !errors.Is(err, os.ErrNotExist) {
			return Retiring{}, ErrInstallUnfinished
		}
	}

	raw, err := h.readRoot(BlocPath, Expect{UID: h.RootUID, Mode: 0o644, Limit: 64})
	if err != nil {
		return Retiring{}, fmt.Errorf("reading the bloc name: %w", err)
	}

	bloc := strings.TrimSpace(string(raw))

	unit, err := UnitName(bloc)
	if err != nil {
		return Retiring{}, fmt.Errorf("%s: %w", BlocPath, err)
	}

	plan := Retiring{Bloc: bloc, Version: version, Unit: unit, Resuming: resuming}

	if resuming {
		base := filepath.Base(m.Archive)
		if m.Archive != RetiredRoot+"/"+base || !archiveName.MatchString(base) || !strings.HasPrefix(base, bloc+"-") {
			return Retiring{}, fmt.Errorf("%s names no archive of %s under %s", RetiringPath, bloc, RetiredRoot)
		}

		plan.archive = m.Archive
	}

	return plan, nil
}

// readMarker reads the marker of a retire in progress.
func (h Host) readMarker() (retireMarker, bool, error) {
	b, err := h.readRoot(RetiringPath, Expect{UID: h.RootUID, Mode: 0o600, Limit: enroll.MaxSmallFile})
	if errors.Is(err, ErrMissing) {
		return retireMarker{}, false, nil
	}

	if err != nil {
		return retireMarker{}, false, err
	}

	var m retireMarker
	if err := json.Unmarshal(b, &m); err != nil {
		return retireMarker{}, false, fmt.Errorf("%s does not decode: %w", RetiringPath, err)
	}

	return m, true, nil
}

// Retire is the root step that takes the installed worker off the
// bastion so it can enroll anew. A job goes on without its worker, and
// the next worker could be sent the same job again once its spool is
// gone. So Retire holds the lock an upgrade takes, refuses beside a
// running job, and lets no job start until it is done.
//
// It stops and disables the worker's unit, and only then changes
// anything. It moves the worker's directory and the owner record into a
// new root-only archive, and it copies the enrollment address and the
// install job's status there and removes them. It makes the worker's
// directory again with the bootstrap's loopback key and bastion record,
// and an empty spool. It removes the worker binary last, because the
// binary is what marks the worker as installed, so a retire that stops
// partway runs again from the start into the same archive. The floors
// stay, because no floor ever falls. Retire never deletes the archive,
// and it talks to no managing system.
func (h Host) Retire(ctx context.Context) (Retired, error) {
	plan, err := h.PlanRetire()
	if err != nil {
		return Retired{}, err
	}

	if !plan.Installed() {
		h.logf("no bloc worker is installed, so retire changes nothing")

		return Retired{NotInstalled: true}, nil
	}

	uid, err := h.jobUser(plan)
	if err != nil {
		return Retired{}, fmt.Errorf("checking for a running job, so nothing changed: %w", err)
	}

	var out Retired

	err = h.WhenIdle(ctx, uid, func(ctx context.Context) error {
		var err error

		out, err = h.retire(ctx, plan)

		return err
	})
	if errors.Is(err, ErrWorkerBusy) || errors.Is(err, ErrUpgradeRunning) {
		return Retired{}, &retireBusyError{err: err}
	}

	return out, err
}

// jobUser returns the uid the bastion's jobs run as, which is the owner of
// the worker's directory. A retire that stopped partway may have moved that
// directory into its archive. Without one, the owner record's directory
// says whose jobs they are. With none of them there is no lock and no job,
// and jobUser returns root's uid.
func (h Host) jobUser(plan Retiring) (int, error) {
	live, err := Dir(plan.Bloc)
	if err != nil {
		return 0, err
	}

	dirs := []string{live, ownerrecord.DefaultDir}
	if plan.archive != "" {
		dirs = append([]string{plan.archive + "/" + retiredWorker}, dirs...)
	}

	for _, dir := range dirs {
		if !h.present(dir) {
			continue
		}

		uid, _, err := dirOwner(h.p(dir), h.Rules.owner())
		if err != nil {
			return 0, fmt.Errorf("%w: %s: %w", enroll.ErrFileRule, dir, err)
		}

		if uid == 0 {
			return 0, fmt.Errorf("%w: %s is owned by root, and no job runs as root", enroll.ErrFileRule, dir)
		}

		return uid, nil
	}

	return h.RootUID, nil
}

// retire does what Retire says, while no job runs.
func (h Host) retire(ctx context.Context, plan Retiring) (Retired, error) {
	out := Retired{Retiring: plan}

	if err := h.Sys.Systemctl(ctx, "disable", "--now", plan.Unit); err != nil {
		return out, fmt.Errorf("stopping %s, so nothing was archived: %w", plan.Unit, err)
	}

	archive, err := h.openArchive(plan)
	if err != nil {
		return out, err
	}

	out.Archive = archive

	for _, step := range []func(*Retired) error{h.archiveWorkerDir, h.archiveOwnerRecord, h.archiveEnrollment} {
		if err := step(&out); err != nil {
			return out, err
		}
	}

	// An upgrade that stopped partway leaves its marker and the old binary,
	// which must never go back over a worker that enrolls later.
	if err := h.clearUpgrade(); err != nil {
		return out, err
	}

	if err := h.removeSpares(); err != nil {
		return out, err
	}

	bin := h.p(filepath.Dir(BinaryPath))
	if err := h.Rules.Remove(bin, filepath.Base(BinaryPath)); err != nil {
		return out, err
	}

	out.Removed = append(out.Removed, BinaryPath)

	if err := h.Rules.Remove(h.p(EtcDir), retiringFile); err != nil {
		return out, err
	}

	h.logf("retired the bloc worker %s of bloc %s into %s", plan.Version, plan.Bloc, out.Archive)

	return out, nil
}

// openArchive makes the archive and records it in the marker, or picks
// up the one an earlier retire recorded.
func (h Host) openArchive(plan Retiring) (string, error) {
	archive := plan.archive

	if archive == "" {
		archive = RetiredRoot + "/" + plan.Bloc + "-" + h.now().UTC().Format(archiveStamp)
	}

	if err := h.ensureParents(RetiredRoot); err != nil {
		return "", err
	}

	for _, d := range []string{RetiredRoot, archive, archive + "/" + retiredOwner, archive + "/" + retiredEtc} {
		if err := h.ensureDir(d, h.RootUID, h.RootGID, 0o700); err != nil {
			return "", err
		}
	}

	if plan.archive != "" {
		return archive, nil
	}

	b, err := json.Marshal(retireMarker{Archive: archive, Version: plan.Version})
	if err != nil {
		return "", err
	}

	if _, err := h.Rules.Place(h.p(EtcDir), retiringFile, append(b, '\n'), h.RootUID, h.RootGID, 0o600,
		Expect{UID: h.RootUID, Mode: 0o600, Limit: enroll.MaxSmallFile}); err != nil {
		return "", err
	}

	return archive, nil
}

// archiveWorkerDir moves the worker's directory into the archive whole,
// makes it again for the same owner at mode 0700, moves the bootstrap's
// files back, and makes an empty spool.
func (h Host) archiveWorkerDir(out *Retired) error {
	live, err := Dir(out.Bloc)
	if err != nil {
		return err
	}

	moved := out.Archive + "/" + retiredWorker

	if !h.present(moved) {
		if !h.present(live) {
			h.logf("%s is not there, so there is no worker directory to archive", live)

			return nil
		}

		if err := renameNoFollow(h.p(DataRoot), out.Bloc, h.p(out.Archive), retiredWorker); err != nil {
			return fmt.Errorf("moving %s into %s: %w", live, out.Archive, err)
		}

		out.Archived = append(out.Archived, live)
	}

	uid, gid, err := dirOwner(h.p(moved), h.Rules.owner())
	if err != nil {
		return fmt.Errorf("%w: %s: %w", enroll.ErrFileRule, moved, err)
	}

	if uid == 0 {
		return fmt.Errorf("%w: %s is owned by root, and the worker never runs as root", enroll.ErrFileRule, moved)
	}

	if err := h.ensureDir(live, uid, gid, 0o700); err != nil {
		return err
	}

	for _, name := range keptWorkerFiles {
		if !h.present(moved+"/"+name) || h.present(live+"/"+name) {
			continue
		}

		if err := renameNoFollow(h.p(moved), name, h.p(live), name); err != nil {
			return fmt.Errorf("moving %s back into %s: %w", name, live, err)
		}

		out.Restored = append(out.Restored, live+"/"+name)
	}

	return h.ensureDir(live+"/"+spoolDir, uid, gid, 0o700)
}

// archiveOwnerRecord moves the owner record, under either of its
// names, into the archive. Retire holds the record's lock, and the lock
// file stays, because the store never removes it.
func (h Host) archiveOwnerRecord(out *Retired) error {
	dir := out.Archive + "/" + retiredOwner

	for _, name := range []string{ownerrecord.RecordFile, ownerrecord.LegacyRecordFile} {
		src := ownerrecord.DefaultDir + "/" + name
		if !h.present(src) {
			continue
		}

		if err := renameNoFollow(h.p(ownerrecord.DefaultDir), name, h.p(dir), name); err != nil {
			return fmt.Errorf("moving %s into %s: %w", src, dir, err)
		}

		out.Archived = append(out.Archived, src)
	}

	return nil
}

// archiveEnrollment copies the enrollment address and the install
// job's status into the archive under the file rules, and removes
// them, so configure and await see a bastion with no address. The bloc
// name stays, because it names this bastion's bloc whatever enrolls it.
func (h Host) archiveEnrollment(out *Retired) error {
	dir := out.Archive + "/" + retiredEtc

	for _, f := range []struct {
		name string
		want Expect
	}{
		{enrollmentFile, Expect{UID: h.RootUID, Mode: 0o644, Limit: enroll.MaxAddress + 1}},
		{filepath.Base(InstallStatusPath), Expect{UID: h.RootUID, Limit: enroll.MaxSmallFile}},
	} {
		b, err := h.Rules.ReadFound(h.p(EtcDir), f.name, f.want)
		if errors.Is(err, ErrMissing) {
			continue
		}

		if err != nil {
			return err
		}

		if _, err := h.Rules.Place(h.p(dir), f.name, b, h.RootUID, h.RootGID, 0o600,
			Expect{UID: h.RootUID, Mode: 0o600, Limit: f.want.Limit}); err != nil {
			return err
		}

		if err := h.Rules.Remove(h.p(EtcDir), f.name); err != nil {
			return err
		}

		path := EtcDir + "/" + f.name
		out.Archived = append(out.Archived, path)
		out.Removed = append(out.Removed, path)
	}

	return nil
}

// present reports whether anything is at abs, without following a
// link at its last component.
func (h Host) present(abs string) bool {
	_, err := os.Lstat(h.p(abs))

	return err == nil
}

// PrintRetired writes what a retire did for a person. It names the
// unit and the paths, and never what a file holds.
func PrintRetired(w io.Writer, r Retired) error {
	var b strings.Builder

	if r.NotInstalled {
		_, err := io.WriteString(w, "No bloc worker is installed on this bastion, so retire changed nothing.\n")

		return err
	}

	fmt.Fprintf(&b, "Stopped and disabled %s.\n", r.Unit)

	if len(r.Archived) > 0 {
		fmt.Fprintf(&b, "Archived these paths in %s, which only root can read:\n", r.Archive)

		for _, p := range r.Archived {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	}

	for _, p := range r.Restored {
		fmt.Fprintf(&b, "Moved %s back for the next worker.\n", p)
	}

	for _, p := range r.Removed {
		fmt.Fprintf(&b, "Removed %s.\n", p)
	}

	fmt.Fprintf(&b, "Retired the bloc worker %s of bloc %s. ", r.Version, r.Bloc)
	b.WriteString("The bastion now takes a new enrollment through 'ocfp worker enroll configure' or 'await'.\n")
	b.WriteString("The managing system that enrolled this worker still lists it, so remove the worker " +
		"in that system's workers panel for the bloc.\n")

	_, err := io.WriteString(w, b.String())

	return err
}
