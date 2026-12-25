package workerunit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// binaryNew is the fresh file the install job writes beside the worker
// binary and renames over it.
const binaryNew = ".bloc-worker.new"

// The install job's steps, which its progress file records as each one
// finishes, so a job that was cut short picks up where it stopped.
const (
	stepBinary   = "binary"
	stepFloors   = "floors"
	stepHandover = "handover"
	stepWorker   = "worker"
)

// installProgress is the install job's progress file, kept in the
// root-only pending directory.
type installProgress struct {
	Attempt string   `json:"attempt"`
	Version string   `json:"version"`
	Done    []string `json:"done"`
}

func (p *installProgress) has(step string) bool { return slices.Contains(p.Done, step) }

func (p *installProgress) add(step string) {
	if !p.has(step) {
		p.Done = append(p.Done, step)
	}
}

// Installed is what the install job did.
type Installed struct {
	Version string `json:"version"`
	// Already reports that the install had finished before, so the job
	// changed nothing.
	Already bool `json:"already,omitempty"`
}

// errNoBinary refuses a verified manifest that has no binary for the
// bastion's architecture.
var errNoBinary = errors.New("the verified manifest holds no worker binary for this architecture")

// Install is the root job that runs when the service stages a verified
// download. It trusts nothing the service wrote. It reads the staged
// manifest set and binary under the file rules into its own memory,
// verifies the set through the whole chain against the root keys and
// the bastion's trust directory, and checks the binary's size and
// digest. It checks the service's ca.pem against the address's pin and
// the worker's directory. Only after every check passes does it install
// the binary, raise the floors, hand the worker its key and the signed
// request, and start the worker. It then removes the enrollment units,
// the service user, and the service's and the pending directories.
func (h Host) Install(ctx context.Context, roots sigchain.Trust, arch string) (Installed, error) {
	if v := h.finished(); v != "" {
		h.logf("the bloc worker %s is installed already", v)

		return Installed{Version: v, Already: true}, nil
	}

	prog, err := h.loadProgress()
	if err != nil {
		return Installed{}, err
	}

	in, err := h.ReadInputs()
	if err != nil {
		return Installed{}, err
	}

	if !prog.has(stepWorker) {
		if err := h.installWorker(ctx, roots, arch, in, &prog); err != nil {
			h.logf("the install refused attempt %s: %v", prog.Attempt, err)
			h.writeInstallStatus(prog.Attempt, enroll.CodeOf(err), false)

			return Installed{}, err
		}
	}

	if err := h.removeEnrollment(ctx); err != nil {
		h.writeInstallStatus(prog.Attempt, enroll.CodeOf(err), false)

		return Installed{}, err
	}

	h.writeInstallStatus(prog.Attempt, "", true)
	h.logf("installed the bloc worker %s for bloc %s", prog.Version, in.Bloc)

	return Installed{Version: prog.Version}, nil
}

// finished returns the installed version when an earlier job finished,
// which leaves the binary and the floors but no pending directory.
func (h Host) finished() string {
	if _, err := os.Lstat(h.p(PendingDir)); !errors.Is(err, os.ErrNotExist) {
		return ""
	}

	return installedVersion(h.Layout)
}

func (h Host) loadProgress() (installProgress, error) {
	var p installProgress

	b, err := h.Rules.ReadFound(h.p(PendingDir), progressFile, h.pendingFile())
	if errors.Is(err, ErrMissing) {
		return p, nil
	}

	if err != nil {
		return p, err
	}

	if err := json.Unmarshal(b, &p); err != nil {
		return installProgress{}, fmt.Errorf("%s/%s does not decode: %w", PendingDir, progressFile, err)
	}

	return p, nil
}

func (h Host) saveProgress(p installProgress) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}

	_, err = h.Rules.Place(h.p(PendingDir), progressFile, b, h.RootUID, h.RootGID, 0o600, h.pendingFile())

	return err
}

// installWorker runs every check, then every step not yet done.
func (h Host) installWorker(ctx context.Context, roots sigchain.Trust, arch string, in Inputs, prog *installProgress) error {
	svcUID, _, err := h.serviceIDs(ctx, false)
	if err != nil {
		return err
	}

	ready, err := h.Rules.ReadFound(h.p(StagingDir), readyFile, Expect{UID: svcUID, Limit: 64})
	if err != nil {
		return fmt.Errorf("reading the staged attempt: %w", err)
	}

	attempt := strings.TrimSpace(string(ready))
	if !attemptForm.MatchString(attempt) {
		return fmt.Errorf("%s/%s does not hold an attempt number", StagingDir, readyFile)
	}

	prog.Attempt = attempt

	checked, err := h.check(roots, arch, in, svcUID)
	if err != nil {
		return err
	}

	if prog.Version != checked.verified.Manifest.Version {
		// A new version replaces the binary and the floors again; the
		// hand-over doesn't depend on the version.
		prog.Version = checked.verified.Manifest.Version
		prog.Done = slices.DeleteFunc(prog.Done, func(s string) bool { return s == stepBinary || s == stepFloors })
	}

	steps := []struct {
		name string
		run  func() error
	}{
		{stepBinary, func() error { return h.installBinary(checked.binary) }},
		{stepFloors, func() error {
			return enroll.WriteTrust(h.p(enroll.TrustDir), checked.trust.Raise(checked.verified))
		}},
		{stepHandover, func() error { return h.handOver(in, checked) }},
		{stepWorker, func() error {
			name, err := UnitName(in.Bloc)
			if err != nil {
				return err
			}

			return h.Sys.Systemctl(ctx, "enable", "--now", name)
		}},
	}

	for _, s := range steps {
		if prog.has(s.name) {
			continue
		}

		if err := s.run(); err != nil {
			return fmt.Errorf("the %s step: %w", s.name, err)
		}

		prog.add(s.name)

		if err := h.saveProgress(*prog); err != nil {
			return err
		}
	}

	return nil
}

// checked is what the install job verified before it changed anything.
type checked struct {
	release

	trust   enroll.TrustState
	ca      []byte
	worker  workerDir
	pending [3][]byte
}

// check reads and verifies everything the install needs, and refuses at
// the first check that fails, before any change.
func (h Host) check(roots sigchain.Trust, arch string, in Inputs, svcUID int) (checked, error) {
	var (
		c   checked
		err error
	)

	if err := h.ensureDir(enroll.TrustDir, h.RootUID, h.RootGID, 0o755); err != nil {
		return c, err
	}

	if c.trust, err = enroll.ReadTrust(h.p(enroll.TrustDir)); err != nil {
		return c, err
	}

	if c.release, err = h.verifyRelease(roots, c.trust, arch, releaseDir{
		dir:    h.p(StagingDir),
		binary: func(enroll.Binary) string { return stagedBinary },
		want:   func(limit int64) Expect { return Expect{UID: svcUID, Limit: limit} },
	}); err != nil {
		return c, err
	}

	if c.ca, err = h.checkCA(in.Address, svcUID); err != nil {
		return c, err
	}

	if c.worker, err = h.workerDir(in.Bloc); err != nil {
		return c, err
	}

	for i, name := range []string{workerSeedFile, attestationFile, signatureFile} {
		if c.pending[i], err = h.Rules.ReadFound(h.p(PendingDir), name, h.pendingFile()); err != nil {
			return c, fmt.Errorf("reading what prepare kept: %w", err)
		}
	}

	return c, nil
}

// release is a manifest set and the binary it names, which passed every
// check.
type release struct {
	verified enroll.Verified
	binary   []byte
}

func (r release) version() string { return r.verified.Manifest.Version }

// releaseDir is a directory a root step reads a release from, the name its
// binary has there, and what a file there must be.
type releaseDir struct {
	dir    string
	binary func(enroll.Binary) string
	want   func(limit int64) Expect
}

// verifyRelease reads the release in d under the file rules, each file once
// and into memory, and verifies it. The manifest set must pass the whole
// chain against roots and trust, and the binary for arch must have the size
// and the digest the manifest names. It changes nothing.
func (h Host) verifyRelease(roots sigchain.Trust, trust enroll.TrustState, arch string, d releaseDir) (release, error) {
	set, err := h.readSet(d)
	if err != nil {
		return release{}, err
	}

	v, err := enroll.VerifyManifestSet(roots, trust, set, h.now())
	if err != nil {
		return release{}, err
	}

	bin, ok := v.Manifest.Binary(arch)
	if !ok {
		return release{}, fmt.Errorf("%w: %s", errNoBinary, arch)
	}

	b, err := h.Rules.ReadFound(d.dir, d.binary(bin), d.want(bin.Size))
	if err != nil {
		return release{}, err
	}

	if err := enroll.VerifyBinary(bin, bytes.NewReader(b)); err != nil {
		return release{}, err
	}

	return release{verified: v, binary: b}, nil
}

// readSet reads the six files of the manifest set in d under the file
// rules. The revocation and its signature come together or not at all.
func (h Host) readSet(d releaseDir) (enroll.ManifestSet, error) {
	var set enroll.ManifestSet

	files := []struct {
		name     string
		into     *[]byte
		limit    int64
		optional bool
	}{
		{enroll.ManifestFile, &set.Manifest, enroll.MaxManifest, false},
		{enroll.ManifestSigFile, &set.ManifestSig, enroll.MaxSmallFile, false},
		{enroll.StatementFile, &set.Statement, enroll.MaxSmallFile, false},
		{enroll.StatementSigFile, &set.StatementSig, enroll.MaxSmallFile, false},
		{enroll.RevocationFile, &set.Revocation, enroll.MaxSmallFile, true},
		{enroll.RevocationSigFile, &set.RevocationSig, enroll.MaxSmallFile, true},
	}

	for _, f := range files {
		b, err := h.Rules.ReadFound(d.dir, f.name, d.want(f.limit))
		if errors.Is(err, ErrMissing) && f.optional {
			continue
		}

		if err != nil {
			return enroll.ManifestSet{}, err
		}

		*f.into = b
	}

	if (len(set.Revocation) == 0) != (len(set.RevocationSig) == 0) {
		return enroll.ManifestSet{}, errors.New("the release's revocation comes without its signature, or the reverse")
	}

	return set, nil
}

// checkCA returns the ca.pem the worker gets. With no CA pin the worker
// needs none. With a pin, the service's copy must be the pinned root; a
// missing copy hands the worker none, and it saves its own from a
// pinned handshake.
func (h Host) checkCA(addr enroll.Address, svcUID int) ([]byte, error) {
	if addr.CAPin == "" {
		return nil, nil
	}

	b, err := h.Rules.ReadFound(h.p(StateDir), caFile, Expect{UID: svcUID, Limit: enroll.MaxCAFile})
	if errors.Is(err, ErrMissing) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	if _, _, err := enroll.BusTLSConfig(addr, b); err != nil {
		h.logf("refused %s: %v; the file is left in place", StateDir+"/"+caFile, err)

		return nil, err
	}

	return b, nil
}

// workerDir is the worker's state directory and its owner.
type workerDir struct {
	abs      string
	uid, gid int
}

// workerDir returns bloc's worker directory, which the bootstrap made
// for the operator the worker runs as. It must be a real directory, not
// owned by root, and not writable by its group or by others.
func (h Host) workerDir(bloc string) (workerDir, error) {
	abs, err := Dir(bloc)
	if err != nil {
		return workerDir{}, err
	}

	uid, gid, err := dirOwner(h.p(abs), h.Rules.owner())
	if err != nil {
		h.logf("refused %s: %v", abs, err)

		return workerDir{}, fmt.Errorf("%w: %s: %w; run the bootstrap again to make it", enroll.ErrFileRule, abs, err)
	}

	if uid == 0 {
		return workerDir{}, fmt.Errorf("%w: %s is owned by root, and the worker never runs as root", enroll.ErrFileRule, abs)
	}

	return workerDir{abs: abs, uid: uid, gid: gid}, nil
}

// installBinary writes the verified binary as a fresh root-owned file
// at mode 0755 beside the installed one, and renames it into place. The
// directory belongs to root, so only root can race the rename.
func (h Host) installBinary(data []byte) error {
	if err := h.ensureParents(BinaryPath); err != nil {
		return err
	}

	if err := h.writeNewBinary(data); err != nil {
		return err
	}

	dir := h.p(filepath.Dir(BinaryPath))

	if err := os.Rename(filepath.Join(dir, binaryNew), h.p(BinaryPath)); err != nil {
		_ = h.Rules.Remove(dir, binaryNew)

		return err
	}

	return nil
}

// writeNewBinary writes data, a verified binary, as a fresh root-owned
// file at mode 0755 beside the installed one, ready to be renamed.
func (h Host) writeNewBinary(data []byte) error {
	dir := h.p(filepath.Dir(BinaryPath))

	if err := h.Rules.Remove(dir, binaryNew); err != nil {
		return err
	}

	return enroll.CreateExclusive(dir, binaryNew, data, h.RootUID, h.RootGID, 0o755)
}

// handOver writes the worker's key, the signed request, the address,
// and the checked ca.pem as fresh files owned by the worker's user at
// mode 0600, in the layout the worker reads.
func (h Host) handOver(in Inputs, c checked) error {
	w := c.worker
	own := Expect{UID: w.uid, Mode: 0o600, Limit: enroll.MaxSmallFile}

	if _, err := ensureDir(h.p(w.abs), handoverDir, w.uid, w.gid, 0o700, h.Rules.owner()); err != nil {
		h.logf("refused %s: %v; it is left in place", w.abs+"/"+handoverDir, err)

		return fmt.Errorf("%w: %s/%s: %w", enroll.ErrFileRule, w.abs, handoverDir, err)
	}

	dir := h.p(w.abs + "/" + handoverDir)

	for _, f := range []struct {
		name string
		data []byte
	}{
		{workerSeedFile, c.pending[0]},
		{attestationFile, c.pending[1]},
		{signatureFile, c.pending[2]},
		{enrollmentFile, []byte(in.Raw + "\n")},
	} {
		if _, err := h.Rules.Place(dir, f.name, f.data, w.uid, w.gid, 0o600, own); err != nil {
			return err
		}
	}

	if c.ca == nil {
		return nil
	}

	_, err := h.Rules.Place(h.p(w.abs), caFile, c.ca, w.uid, w.gid, 0o600, own)

	return err
}

// removeEnrollment removes the enrollment's units, its user, and its
// directories. The pending directory goes last, because it is what
// tells a rerun that the job has not finished.
func (h Host) removeEnrollment(ctx context.Context) error {
	if err := h.removeUnits(ctx, []string{EnrollUnit, InstallPathUnit, ConfigurePathUnit},
		EnrollUnit, InstallPathUnit, InstallServiceUnit, ConfigurePathUnit, ConfigureServiceUnit); err != nil {
		return err
	}

	_, _, found, err := h.Sys.LookupUser(ServiceUser)
	if err != nil {
		return err
	}

	if found {
		if err := h.Sys.DeleteUser(ctx, ServiceUser); err != nil {
			return err
		}
	}

	for _, d := range []string{StateDir, AwaitRootDir, PendingDir} {
		if err := os.RemoveAll(h.p(d)); err != nil {
			return fmt.Errorf("removing %s: %w", d, err)
		}
	}

	return nil
}

// writeInstallStatus records the job's outcome for the service at mode
// 0644. A status that can't be written is logged, because the service
// stages again when it hears nothing.
func (h Host) writeInstallStatus(attempt, code string, done bool) {
	st := InstallStatus{Attempt: attempt, Code: code, Done: done, At: h.now().UTC()}

	if err := writeStatusFile(h.p(InstallStatusPath), st); err != nil {
		h.logf("writing the install status: %v", err)
	}
}
