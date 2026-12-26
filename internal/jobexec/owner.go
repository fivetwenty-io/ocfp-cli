package jobexec

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// The window around the bastion's clock in which a request's issue time must
// fall.
const (
	issuedBefore = 10 * time.Minute
	issuedAfter  = time.Minute
)

// jobIDPattern is the form of a job id. A job id names a spool directory, so
// it takes the form of every name that may reach a path on the host.
var jobIDPattern = ownerrecord.NamePattern

// CheckOwner verifies sr against the owner record in store and returns the
// request with the release of the shared lock on the record. The lock stays
// held until the release is called, so the record cannot be replaced while
// the job acts on it. The release may be called more than once, and only the
// first call acts.
//
// CheckOwner takes the shared lock, reads the record, and refuses, with a
// *progress.Refusal and in this order:
//
//   - a missing record (OWNER_RECORD_MISSING), or a stored record in
//     handover that does not open because the incoming owner did not sign it
//     (OWNER_HANDOVER);
//   - a signature that is not 64 bytes or that does not verify with the
//     record's owner public key over RequestSigningBytes(sr.Payload)
//     (REQUEST_UNSIGNED);
//   - a payload that is not exactly one JSON object of valid UTF-8, or that
//     repeats a key, or spells a field's name in another case
//     (JOB_REQUEST_INVALID);
//   - an installation, instance, or epoch other than the record's
//     (OWNER_MISMATCH);
//   - a record in handover or any mode but live (OWNER_HANDOVER);
//   - a wire contract older than the third or newer than
//     progress.WireContract (WIRE_CONTRACT_UNSUPPORTED), which includes every request of the
//     first contract, whose requests name no org or bloc;
//   - an org or a bloc that is missing or that does not match
//     ownerrecord.NamePattern (JOB_REQUEST_INVALID);
//   - an org or a bloc other than the record's (ORG_BLOC_MISMATCH);
//   - a key that names no field, an issue time outside the window from ten
//     minutes before the bastion's clock to one minute after it, a job id that
//     does not match ^[a-z0-9][a-z0-9-]{0,63}$, and a format other than
//     RequestFormatV1 (JOB_REQUEST_INVALID);
//   - an action that is missing or is not ActionRun, ActionCancel, or
//     ActionAttach, which includes ActionWireContract, since only
//     AnswerWireContract answers a query, and a cancel or an attach that
//     names a verb, an env, or interactive (JOB_REQUEST_INVALID).
//
// A stored record that does not open for any other reason is refused with
// OWNER_RECORD_INVALID, and the error also matches
// ownerrecord.ErrStoredRecordInvalid. Its message carries the reason the
// record did not open, but only as text, so the record's own refusal code
// never reaches a caller through progress.AsRefusal and is never read as a
// fault in the request. Nothing in the payload is read until the signature
// has verified. On every refusal and
// every error, CheckOwner releases the lock before it returns.
func CheckOwner(ctx context.Context, sr SignedRequest, store ownerrecord.Store) (Request, func() error, error) {
	return checkOwner(ctx, sr, store, progress.SystemClock())
}

// checkOwner is CheckOwner with the clock that the issue time is checked
// against.
func checkOwner(ctx context.Context, sr SignedRequest, store ownerrecord.Store, clock progress.Clock) (Request, func() error, error) {
	req, release, err := checkOwnerAs(ctx, sr, store, clock, execChecks)
	if err != nil {
		return Request{}, nil, err
	}

	return req, release, nil
}

// checks holds the two checks in which the requests that job exec runs and
// the queries that job contract answers differ. Every other check, and the
// order of all of them, is the same for both.
type checks struct {
	// contract refuses a wire contract the command does not take.
	contract func(Request) error

	// action refuses an action the command does not take, and any field
	// that action does not take.
	action func(Request) error
}

// execChecks are the checks of a request that job exec runs.
var execChecks = checks{contract: checkContract, action: checkAction}

// checkOwnerAs is checkOwner with the checks in which commands differ. On a
// refusal it still returns the request as far as it decoded, which is the
// zero Request until the signature has verified and the payload has decoded,
// so that a caller can name the job in its answer. It never returns a
// release with an error.
func checkOwnerAs(ctx context.Context, sr SignedRequest, store ownerrecord.Store, clock progress.Clock, ch checks) (Request, func() error, error) {
	if store == nil || clock == nil {
		return Request{}, nil, errors.New("check owner: no owner record store or clock")
	}

	unlock, err := store.RLock(ctx)
	if errors.Is(err, ownerrecord.ErrNoRecord) {
		return Request{}, nil, refuse(progress.CodeOwnerRecordMissing, "no owner record on this host")
	}

	if err != nil {
		return Request{}, nil, fmt.Errorf("check owner: %w", err)
	}

	release := releaseOnce(unlock)
	kept := false

	// The release is deferred as well, so that a panic recovered further up
	// cannot leave the lock held. It acts only once.
	defer func() {
		if !kept {
			_ = release()
		}
	}()

	req, err := verify(ctx, sr, store, clock, ch)
	if err != nil {
		rerr := release()
		if rerr != nil {
			err = errors.Join(err, fmt.Errorf("release owner record lock: %w", rerr))
		}

		return req, nil, err
	}

	kept = true

	return req, release, nil
}

// releaseOnce wraps a store's release so that only its first call acts and
// every call returns the first call's error.
func releaseOnce(unlock func() error) func() error {
	var (
		once sync.Once
		err  error
	)

	return func() error {
		once.Do(func() { err = unlock() })

		return err
	}
}

// verify runs the checks while the caller holds the shared lock. Once the
// payload has decoded, it returns the request with every refusal, and before
// that only the zero Request.
func verify(ctx context.Context, sr SignedRequest, store ownerrecord.Store, clock progress.Clock, ch checks) (Request, error) {
	rec, err := readRecord(ctx, store)
	if err != nil {
		return Request{}, err
	}

	if len(sr.Signature) != ed25519.SignatureSize {
		return Request{}, refuse(progress.CodeRequestUnsigned,
			fmt.Sprintf("job request signature is %d bytes, want %d", len(sr.Signature), ed25519.SignatureSize))
	}

	// Open has checked that the record's owner key is a canonical key of
	// large order, so a signature under it proves the owner's private key.
	if !ed25519.Verify(ed25519.PublicKey(rec.OwnerPublicKey), RequestSigningBytes(sr.Payload), sr.Signature) {
		return Request{}, refuse(progress.CodeRequestUnsigned, "job request signature does not verify with the owner key")
	}

	req, unknown, err := decodeRequest(sr.Payload)
	if err != nil {
		return Request{}, invalid("job request payload: " + err.Error())
	}

	err = checkOwnerFields(req, rec)
	if err == nil {
		err = ch.contract(req)
	}

	if err == nil {
		err = checkOrgBloc(req, rec)
	}

	if err == nil {
		err = checkRequest(req, unknown, sr.Format, clock.Now(), ch.action)
	}

	return req, err
}

// readRecord reads the owner record. A record that does not open is answered
// as a hand-over when it is one, and otherwise with OWNER_RECORD_INVALID.
func readRecord(ctx context.Context, store ownerrecord.Store) (ownerrecord.Record, error) {
	sf, rec, err := store.Read(ctx)
	if errors.Is(err, ownerrecord.ErrNoRecord) {
		return ownerrecord.Record{}, refuse(progress.CodeOwnerRecordMissing, "no owner record on this host")
	}

	if errors.Is(err, ownerrecord.ErrStoredRecordInvalid) {
		herr := ownerrecord.HandoverRefusal(sf, err)
		if ref, ok := progress.AsRefusal(herr); ok && ref.Code == progress.CodeOwnerHandover {
			return ownerrecord.Record{}, herr
		}

		return ownerrecord.Record{}, &storedRecordError{ref: &progress.Refusal{
			Code:    progress.CodeOwnerRecordInvalid,
			Message: "owner record on this host does not open: " + err.Error(),
		}}
	}

	if err != nil {
		return ownerrecord.Record{}, fmt.Errorf("check owner: %w", err)
	}

	return rec, nil
}

// storedRecordError reports a stored owner record that does not open. Its
// chain holds only its own OWNER_RECORD_INVALID refusal and
// ownerrecord.ErrStoredRecordInvalid. The store's error, and the refusal
// inside it, survive only as text in the message.
type storedRecordError struct {
	ref *progress.Refusal
}

func (e *storedRecordError) Error() string { return e.ref.Error() }

func (e *storedRecordError) Unwrap() []error {
	return []error{e.ref, ownerrecord.ErrStoredRecordInvalid}
}

// checkOwnerFields compares the request's requester with the record, and then
// refuses a record in handover.
func checkOwnerFields(req Request, rec ownerrecord.Record) error {
	switch {
	case req.InstallationID != rec.InstallationID:
		return refuse(progress.CodeOwnerMismatch, fmt.Sprintf("job request names installation %s, the owner record names %q",
			quote(req.InstallationID), rec.InstallationID))
	case req.InstanceID != rec.OwnerInstanceID:
		return refuse(progress.CodeOwnerMismatch, fmt.Sprintf("job request names instance %s, the owner record names %q",
			quote(req.InstanceID), rec.OwnerInstanceID))
	case req.Epoch != rec.Epoch:
		return refuse(progress.CodeOwnerMismatch, fmt.Sprintf("job request names epoch %d, the owner record names %d",
			req.Epoch, rec.Epoch))
	case rec.Mode != ownerrecord.ModeLive:
		// Open allows only live and handover, and anything but live is
		// refused as a hand-over, so a store that broke its contract still
		// fails closed.
		return refuse(progress.CodeOwnerHandover, fmt.Sprintf("owner record is in mode %q, not live", rec.Mode))
	}

	return nil
}

// The first wire contracts that added to the job request. A request of an
// older contract is refused with a message that names what its contract
// lacks.
const (
	// orgBlocWireContract is the first contract whose requests name an org
	// and a bloc.
	orgBlocWireContract = 2

	// actionWireContract is the first contract whose requests name an
	// action.
	actionWireContract = 3
)

// checkContract refuses a request of a wire contract this CLI does not read,
// which is one outside actionWireContract to progress.WireContract. It runs
// before any field that a contract added is read, so a request of an older
// contract is refused as one, and never as a request with fields missing.
func checkContract(req Request) error {
	if req.WireContract >= actionWireContract && req.WireContract <= progress.WireContract {
		return nil
	}

	return refuseContract(req, fmt.Sprintf("this CLI reads %d to %d", actionWireContract, progress.WireContract))
}

// checkContractFloor refuses a wire contract query of a contract older than
// actionWireContract, and takes that one and every later one, because the
// answer is what tells a caller which one this CLI reads. It runs where
// checkContract runs for a request to run or cancel.
func checkContractFloor(req Request) error {
	if req.WireContract >= actionWireContract {
		return nil
	}

	return refuseContract(req, fmt.Sprintf("this CLI answers %d or later", actionWireContract))
}

// refuseContract refuses req's wire contract, saying what this CLI takes,
// and for an older contract also what a request of it lacks.
func refuseContract(req Request, takes string) error {
	msg := fmt.Sprintf("job request wire contract is %d, %s", req.WireContract, takes)

	switch {
	case req.WireContract > 0 && req.WireContract < orgBlocWireContract:
		msg += ", and a request of that contract names no org, bloc, or action"
	case req.WireContract > 0 && req.WireContract < actionWireContract:
		msg += ", and a request of that contract names no action"
	}

	return refuse(progress.CodeWireContractUnsupported, msg)
}

// checkOrgBloc refuses a request whose org or bloc is missing or not of its
// form, and then one whose org or bloc is not the record's. The form is
// checked first, so a request that names nothing is never read as one for
// another host.
func checkOrgBloc(req Request, rec ownerrecord.Record) error {
	for _, f := range []struct {
		name, value string
		form        *regexp.Regexp
	}{{"org", req.Org, ownerrecord.NamePattern}, {"bloc", req.Bloc, ownerrecord.BlocPattern}} {
		switch {
		case f.value == "":
			return invalid("job request names no " + f.name)
		case !f.form.MatchString(f.value):
			return invalid("job request " + f.name + " " + quote(f.value) + " is not of the form " + f.form.String())
		}
	}

	switch {
	case req.Org != rec.Org:
		return refuse(progress.CodeOrgBlocMismatch, fmt.Sprintf("job request names org %s, this host serves org %q", quote(req.Org), rec.Org))
	case req.Bloc != rec.Bloc:
		return refuse(progress.CodeOrgBlocMismatch, fmt.Sprintf("job request names bloc %s, this host serves bloc %q", quote(req.Bloc), rec.Bloc))
	}

	return nil
}

// checkRequest checks the request's own fields once its requester is known to
// be the owner and to have asked this host, and last its action with action.
func checkRequest(req Request, unknown []string, format int, now time.Time, action func(Request) error) error {
	if len(unknown) > 0 {
		return invalid("job request holds the unknown field " + quote(unknown[0]))
	}

	err := checkIssueWindow(req, now)
	if err != nil {
		return err
	}

	if !jobIDPattern.MatchString(req.JobID) {
		return invalid("job request job id " + quote(req.JobID) + " is not of the form " + jobIDPattern.String())
	}

	if format != RequestFormatV1 {
		return invalid(fmt.Sprintf("unsupported job request format %d, want %d", format, RequestFormatV1))
	}

	return action(req)
}

// checkIssueWindow refuses a request whose issue time is outside the window
// around now. The owner check and a run's start both use it, so that a stall
// between the two cannot start a job after its window has closed.
func checkIssueWindow(req Request, now time.Time) error {
	if req.IssuedAt.Before(now.Add(-issuedBefore)) || req.IssuedAt.After(now.Add(issuedAfter)) {
		return invalid(fmt.Sprintf("job request was issued at %s, outside %s before to %s after this host's clock at %s",
			req.IssuedAt.UTC().Format(time.RFC3339Nano), issuedBefore, issuedAfter, now.UTC().Format(time.RFC3339Nano)))
	}

	return nil
}

// checkAction refuses a request whose action is missing or not one of the
// three that job exec takes, and a cancel or an attach that names a verb,
// an env, or interactive, so that the meaning of neither depends on a field
// it ignores. A wire contract query is refused, because only job contract
// answers one.
func checkAction(req Request) error {
	switch req.Action {
	case ActionRun:
		return nil
	case ActionCancel:
		return takesNoJob(req, "cancel", "a cancel")
	case ActionAttach:
		return takesNoJob(req, "attach", "an attach")
	case "":
		return invalid("job request names no action")
	case ActionWireContract:
		return invalid(fmt.Sprintf("job request action %q is a query that only job contract answers", ActionWireContract))
	default:
		return invalid(fmt.Sprintf("job request action %s is not %q, %q, or %q", quote(req.Action), ActionRun, ActionCancel, ActionAttach))
	}
}

// checkContractAction refuses a query whose action is missing or is not
// ActionWireContract, and one that names a verb, an env, or interactive, so
// that a signed run or cancel can never be read as a query, nor the other
// way round.
func checkContractAction(req Request) error {
	switch req.Action {
	case ActionWireContract:
		return takesNoJob(req, "query the wire contract", "a wire contract query")
	case "":
		return invalid("job request names no action")
	default:
		return invalid(fmt.Sprintf("job request action %s is not %q, the only action job contract answers",
			quote(req.Action), ActionWireContract))
	}
}

// takesNoJob refuses a request to do what, an action that the noun names,
// when it names a verb, an env, or interactive. An empty verb, no env, and
// interactive false count as not named.
func takesNoJob(req Request, what, noun string) error {
	for _, f := range []struct {
		name string
		set  bool
	}{{"verb", req.Verb != ""}, {"env", len(req.Env) > 0}, {"interactive", req.Interactive}} {
		if f.set {
			return invalid("job request to " + what + " names " + f.name + ", which " + noun + " does not take")
		}
	}

	return nil
}

func refuse(code progress.Code, msg string) error {
	return &progress.Refusal{Code: code, Message: msg}
}

func invalid(msg string) error {
	return refuse(progress.CodeJobRequestInvalid, msg)
}
