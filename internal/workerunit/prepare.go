package workerunit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nats-io/nkeys"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// Prepared is what prepare reports to the person at the bootstrap. The
// fingerprint, the confirmation code, and the approval link all derive
// from the host's public key, so none of them is a secret.
type Prepared struct {
	Bloc         string `json:"bloc"`
	RequestID    string `json:"request"`
	Fingerprint  string `json:"fingerprint"`
	Confirmation string `json:"confirmation"`
	Link         string `json:"link"`
	// Signed reports that prepare made a new signed request, which it
	// does only when an input changed.
	Signed bool `json:"signed,omitempty"`
}

// pendingFile is what a file of the root-only pending directory must be.
func (h Host) pendingFile() Expect {
	return Expect{UID: h.RootUID, Mode: 0o600, Limit: enroll.MaxSmallFile}
}

// Prepare is the first stage's root step. It reads its inputs only from
// root-owned files, generates the worker key and the install key, builds
// the attestation, and signs it once with the host key. It keeps the
// worker key's seed, both seeds, and the signed request in the root-only
// pending directory, and places in the service's state directory a copy
// of the signed request at mode 0644 and the install key's seed at mode
// 0600 owned by the service user. It takes no bytes from the service.
//
// When the pending directory already holds a signed request for the
// same installation, org, bloc, and host key, prepare keeps it, so the
// request id the service sends never changes on a rerun. It puts back a
// copy in the state directory that is missing or stale, and it refuses,
// leaving the file in place, any file there that breaks the file rules.
// On a bastion whose worker is installed it changes nothing and returns
// ErrWorkerInstalled.
func (h Host) Prepare(ctx context.Context) (Prepared, error) {
	if v := h.finished(); v != "" {
		return Prepared{}, fmt.Errorf("%w (version %s)", ErrWorkerInstalled, v)
	}

	in, err := h.ReadInputs()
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

	keys, ok, err := h.loadPending(in)
	if err != nil {
		return Prepared{}, err
	}

	signed := false

	if !ok {
		if keys, err = h.newRequest(ctx, in); err != nil {
			return Prepared{}, err
		}

		if err := h.keepRequest(keys); err != nil {
			return Prepared{}, err
		}

		signed = true
	}

	if err := h.placeCopies(keys, svcUID, svcGID); err != nil {
		return Prepared{}, err
	}

	out, err := describe(in, keys.request)
	if err != nil {
		return Prepared{}, err
	}

	out.Signed = signed

	h.logf("prepared the enrollment request for bloc %s, request %s", in.Bloc, out.RequestID)

	return out, nil
}

// describe returns what the person at the bootstrap sees for a request.
func describe(in Inputs, r enroll.Request) (Prepared, error) {
	d, err := enroll.HostKeyDigest(in.HostKey)
	if err != nil {
		return Prepared{}, err
	}

	fp := enroll.Fingerprint(d)

	link, err := in.Address.ApprovalLink(in.Bloc, fp)
	if err != nil {
		return Prepared{}, err
	}

	return Prepared{
		Bloc:         in.Bloc,
		RequestID:    r.ID(),
		Fingerprint:  fp,
		Confirmation: enroll.ConfirmationCode(d),
		Link:         link,
	}, nil
}

// prepareDirs makes the root-owned directories and the service's state
// directory, each under the file rules.
func (h Host) prepareDirs(svcUID, svcGID int) error {
	for _, d := range []struct {
		path     string
		uid, gid int
		mode     uint32
	}{
		{PendingDir, h.RootUID, h.RootGID, 0o700},
		{enroll.TrustDir, h.RootUID, h.RootGID, 0o755},
		{StateDir, svcUID, svcGID, 0o755},
	} {
		if err := h.ensureParents(d.path); err != nil {
			return err
		}

		if err := h.ensureDir(d.path, d.uid, d.gid, modeOf(d.mode)); err != nil {
			return err
		}
	}

	return nil
}

// pendingKeys are the two seeds and the signed request.
type pendingKeys struct {
	workerSeed  []byte
	installSeed []byte
	request     enroll.Request
}

// loadPending returns the pending signed request when it is whole, holds
// to its form, verifies, names the seeds' keys, and was made from in. It
// reports false when prepare must sign a new one.
func (h Host) loadPending(in Inputs) (pendingKeys, bool, error) {
	dir := h.p(PendingDir)

	var files [4][]byte

	for i, name := range []string{workerSeedFile, installSeedFile, attestationFile, signatureFile} {
		b, err := h.Rules.ReadFound(dir, name, h.pendingFile())
		if errors.Is(err, ErrMissing) {
			return pendingKeys{}, false, nil
		}

		if err != nil {
			return pendingKeys{}, false, err
		}

		files[i] = b
	}

	keys := pendingKeys{
		workerSeed:  bytes.TrimSpace(files[0]),
		installSeed: bytes.TrimSpace(files[1]),
		request:     enroll.Request{Attestation: files[2], Signature: string(files[3])},
	}

	if !keys.madeFrom(in) {
		return pendingKeys{}, false, nil
	}

	return keys, true, nil
}

// madeFrom reports whether the pending request holds to its form,
// verifies under the host key, was made from in, and names the two
// seeds' keys.
func (k pendingKeys) madeFrom(in Inputs) bool {
	a, err := enroll.ParseAttestation(k.request.Attestation)
	if err != nil || enroll.VerifyRequest(k.request, a) != nil {
		return false
	}

	if a.Installation != in.Address.Installation || a.Org != in.Address.Org || a.Bloc != in.Bloc ||
		a.HostKey != keyLine(in.HostKey) {
		return false
	}

	return seedNames(k.workerSeed, a.WorkerKey) && seedNames(k.installSeed, a.InstallKey)
}

// keyLine returns a key line's type and blob, without its comment, as
// the attestation names the host key.
func keyLine(line string) string {
	f := strings.Fields(line)
	if len(f) < 2 {
		return ""
	}

	return f[0] + " " + f[1]
}

// seedNames reports whether seed is the user seed of key.
func seedNames(seed []byte, key string) bool {
	kp, err := nkeys.FromSeed(seed)
	if err != nil {
		return false
	}
	defer kp.Wipe()

	pub, err := kp.PublicKey()

	return err == nil && pub == key
}

// newRequest generates both keys, builds the attestation from in, signs it
// with the host key, and checks the signature. It writes nothing.
func (h Host) newRequest(ctx context.Context, in Inputs) (pendingKeys, error) {
	worker, err := h.newKey()
	if err != nil {
		return pendingKeys{}, err
	}
	defer worker.Wipe()

	install, err := h.newKey()
	if err != nil {
		return pendingKeys{}, err
	}
	defer install.Wipe()

	var keys pendingKeys

	workerKey, err := worker.PublicKey()
	if err != nil {
		return pendingKeys{}, fmt.Errorf("reading the worker key: %w", err)
	}

	installKey, err := install.PublicKey()
	if err != nil {
		return pendingKeys{}, fmt.Errorf("reading the install key: %w", err)
	}

	// A key pair's Seed is its own buffer, which Wipe overwrites, so the
	// seeds are copied out before the deferred wipes run.
	if keys.workerSeed, err = seedCopy(worker); err != nil {
		return pendingKeys{}, fmt.Errorf("reading the worker key: %w", err)
	}

	if keys.installSeed, err = seedCopy(install); err != nil {
		return pendingKeys{}, fmt.Errorf("reading the install key: %w", err)
	}

	a, err := enroll.NewAttestation(in.Address.Installation, in.Address.Org, in.Bloc, workerKey, installKey, in.HostKey, h.now())
	if err != nil {
		return pendingKeys{}, err
	}

	canon, err := a.Canonical()
	if err != nil {
		return pendingKeys{}, err
	}

	sig, err := h.Sys.SignWithHostKey(ctx, h.p(HostPrivateKeyPath), enroll.JoinNamespace, canon)
	if err != nil {
		return pendingKeys{}, fmt.Errorf("signing the attestation with the host key: %w", err)
	}

	keys.request = enroll.Request{Attestation: canon, Signature: string(sig)}

	if err := enroll.VerifyRequest(keys.request, a); err != nil {
		return pendingKeys{}, fmt.Errorf("the host key's signature does not verify: %w", err)
	}

	if _, err := keys.request.Encode(); err != nil {
		return pendingKeys{}, err
	}

	return keys, nil
}

// keepRequest replaces the pending files with fresh ones, the seeds first,
// so a prepare cut short leaves a set that the next run refuses to reuse.
func (h Host) keepRequest(keys pendingKeys) error {
	dir := h.p(PendingDir)

	for _, f := range []struct {
		name string
		data []byte
	}{
		{attestationFile, nil},
		{signatureFile, nil},
		{workerSeedFile, keys.workerSeed},
		{installSeedFile, keys.installSeed},
		{attestationFile, keys.request.Attestation},
		{signatureFile, []byte(keys.request.Signature)},
	} {
		if f.data == nil {
			if err := h.Rules.Remove(dir, f.name); err != nil {
				return err
			}

			continue
		}

		if _, err := h.Rules.Place(dir, f.name, f.data, h.RootUID, h.RootGID, 0o600, h.pendingFile()); err != nil {
			return err
		}
	}

	return nil
}

// seedCopy returns a copy of kp's seed.
func seedCopy(kp nkeys.KeyPair) ([]byte, error) {
	seed, err := kp.Seed()
	if err != nil {
		return nil, err
	}

	return bytes.Clone(seed), nil
}

func (h Host) newKey() (nkeys.KeyPair, error) {
	gen := h.NewKey
	if gen == nil {
		gen = nkeys.CreateUser
	}

	kp, err := gen()
	if err != nil {
		return nil, fmt.Errorf("generating a key: %w", err)
	}

	return kp, nil
}

// serviceCopy is a file of the service's state directory that prepare
// places.
type serviceCopy struct {
	name     string
	data     []byte
	uid, gid int
	mode     uint32
}

func (c serviceCopy) expect() Expect {
	return Expect{UID: c.uid, Mode: modeOf(c.mode), Limit: enroll.MaxSmallFile}
}

// serviceCopies are the service's copies of the signed request at mode 0644
// owned by root, and the install key's seed at mode 0600 owned by the
// service user.
func serviceCopies(keys pendingKeys, rootUID, rootGID, svcUID, svcGID int) []serviceCopy {
	return []serviceCopy{
		{attestationFile, keys.request.Attestation, rootUID, rootGID, 0o644},
		{signatureFile, []byte(keys.request.Signature), rootUID, rootGID, 0o644},
		{installSeedFile, keys.installSeed, svcUID, svcGID, 0o600},
	}
}

// placeCopies places the service's copies in the state directory under the
// file rules.
func (h Host) placeCopies(keys pendingKeys, svcUID, svcGID int) error {
	dir := h.p(StateDir)

	for _, f := range serviceCopies(keys, h.RootUID, h.RootGID, svcUID, svcGID) {
		if _, err := h.Rules.Place(dir, f.name, f.data, f.uid, f.gid, modeOf(f.mode), f.expect()); err != nil {
			return err
		}
	}

	return nil
}
