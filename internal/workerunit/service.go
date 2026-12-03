package workerunit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// The service's own timings.
const (
	// renewBefore is how long before the install credential expires
	// the service asks for a fresh one.
	renewBefore = 2 * time.Minute

	// minWindow is the least time the service reads the release under
	// one credential, so a wrong clock can't make it ask in a tight
	// loop.
	minWindow = time.Minute

	// installPoll is how often the service reads the install job's
	// status after it staged a download.
	installPoll = 15 * time.Second

	// installWait is how long the service waits for the install job to
	// report on an attempt before it stages the attempt again, which
	// triggers the job again.
	installWait = 10 * time.Minute

	// chunkPace is the least time between two chunk reads. It keeps a
	// bastion at ten chunks a second, under the managing system's limit
	// of sixteen a second for each worker.
	chunkPace = 100 * time.Millisecond

	// limitedBase and limitedMax bound the wait before the service reads
	// a chunk again that a rate limit held back.
	limitedBase = time.Second
	limitedMax  = 30 * time.Second
)

// The service's ends. Run returns ErrRemoved when a person removed the
// worker, and nil when the enrollment finished or the service handed an
// awaited address on to configure.
var (
	ErrRemoved = errors.New("a person removed this worker, so the enrollment stopped")

	errHostingClosed = errors.New("the hosting route closed, so the bastion waits for its address no longer")
)

// ExitStatus returns the exit status the service ends with for err. A
// status of ExitNotConfigured or ExitStopped keeps systemd from
// restarting it.
func ExitStatus(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ErrNotConfigured):
		return ExitNotConfigured
	case errors.Is(err, ErrRemoved), errors.Is(err, errHostingClosed):
		return ExitStopped
	}

	return 1
}

// attemptForm is the form of the ready file's attempt counter.
var attemptForm = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)

// Service is the enrollment service, which runs as the unprivileged
// user bloc-enroll. It reads only files any user may read and its own
// state directory. It never reads the worker key's seed, the pending
// directory, or the host private key, and every read goes through Read
// so a test can show that.
type Service struct {
	Layout  Layout
	Bus     Bus
	Hosting Hosting
	Roots   sigchain.Trust
	Arch    string
	Now     func() time.Time
	Sleep   func(ctx context.Context, d time.Duration) error
	Log     io.Writer
	// Rand draws the backoff's jitter; nil uses the process's source.
	Rand func() float64
	// Read reads a file without following a link. It is
	// enroll.ReadNoFollow on a bastion.
	Read func(dir, name string, limit int64) ([]byte, error)

	status  ServiceStatus
	lastAt  time.Time
	attempt int
}

// NewService returns the Service of a bastion, which trusts the root
// keys and revocation statement embedded in this binary. It refuses
// with TEST_ROOTS_IN_RELEASE, before it reads anything, when the binary
// trusts the public test root and carries a release version.
func NewService(log io.Writer) (*Service, error) {
	return newService(log, sigchain.CheckBuild)
}

// newService is NewService with the build check it runs first.
func newService(log io.Writer, check func() error) (*Service, error) {
	if err := check(); err != nil {
		return nil, fmt.Errorf("refused to start: %w", err)
	}

	roots, err := sigchain.Embedded()
	if err != nil {
		return nil, fmt.Errorf("reading the embedded root keys: %w", err)
	}

	return &Service{
		Bus:     NATSBus{},
		Hosting: HTTPHosting{},
		Roots:   roots,
		Arch:    runtime.GOARCH,
		Log:     log,
	}, nil
}

func (s *Service) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}

	return s.Now()
}

func (s *Service) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}

	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *Service) logf(format string, args ...any) {
	if s.Log != nil {
		_, _ = fmt.Fprintf(s.Log, format+"\n", args...)
	}
}

func (s *Service) backoff(b *enroll.Backoff) *enroll.Backoff {
	b.Rand = s.Rand

	return b
}

// read reads abs under the layout's root.
func (s *Service) read(abs string, limit int64) ([]byte, error) {
	read := s.Read
	if read == nil {
		read = enroll.ReadNoFollow
	}

	return read(s.Layout.P(filepath.Dir(abs)), filepath.Base(abs), limit)
}

// note records where the service stands in its status file, which show
// reads. A status file that can't be written is logged, and the service
// goes on, because the status only reports.
func (s *Service) note(phase, code string) {
	s.status.Phase = phase
	s.status.Code = code
	s.status.At = s.now().UTC()

	if err := writeStatusFile(s.Layout.P(StateDir+"/"+statusFile), s.status); err != nil {
		s.logf("writing the status file: %v", err)
	}
}

// serviceInputs are what the service sends and connects with.
type serviceInputs struct {
	raw     string
	addr    enroll.Address
	bloc    string
	body    []byte
	request string
	seed    []byte
	ca      []byte
}

// Run runs the enrollment service until the enrollment finishes, a
// person removes the worker, or ctx ends. With no enrollment address
// but an await directory, it waits for the hosting route's address
// instead. ctx ends only when someone stops the service, such as the
// install job once it has installed the worker, and that stop is no
// failure, so Run then returns nil and the service exits 0.
func (s *Service) Run(ctx context.Context) error {
	err := s.run(ctx)
	if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		s.logf("the service stopped on request")

		return nil
	}

	return err
}

// run does the work of Run.
func (s *Service) run(ctx context.Context) error {
	in, err := s.readInputs()
	if errors.Is(err, ErrNotConfigured) {
		if _, aerr := s.read(AwaitDir+"/"+awaitURLFile, enroll.MaxAddress); aerr == nil {
			return s.AwaitHosting(ctx)
		}
	}

	if err != nil {
		return err
	}

	s.status = ServiceStatus{Request: in.request}
	s.attempt = s.stagedAttempt()

	return s.enroll(ctx, in)
}

// readInputs reads the address and the bloc from their files under
// /etc/bloc-worker, and the signed request and the install key's seed
// from the service's state directory, as prepare placed them.
func (s *Service) readInputs() (serviceInputs, error) {
	raw, err := s.read(EnrollmentPath, enroll.MaxAddress+1)
	if errors.Is(err, os.ErrNotExist) {
		return serviceInputs{}, ErrNotConfigured
	}

	if err != nil {
		return serviceInputs{}, err
	}

	in := serviceInputs{raw: strings.TrimSpace(string(raw))}

	if in.addr, err = enroll.ParseAddress(in.raw); err != nil {
		return serviceInputs{}, fmt.Errorf("%s: %w", EnrollmentPath, err)
	}

	bloc, err := s.read(BlocPath, 64)
	if err != nil {
		return serviceInputs{}, err
	}

	in.bloc = strings.TrimSpace(string(bloc))

	att, err := s.read(StateDir+"/"+attestationFile, enroll.MaxSmallFile)
	if err != nil {
		return serviceInputs{}, fmt.Errorf("the enrollment request is not prepared: %w", err)
	}

	sig, err := s.read(StateDir+"/"+signatureFile, enroll.MaxSmallFile)
	if err != nil {
		return serviceInputs{}, fmt.Errorf("the enrollment request is not prepared: %w", err)
	}

	req := enroll.Request{Attestation: att, Signature: string(sig)}

	a, err := enroll.ParseAttestation(att)
	if err != nil {
		return serviceInputs{}, err
	}

	if a.Installation != in.addr.Installation || a.Org != in.addr.Org || a.Bloc != in.bloc {
		return serviceInputs{}, errors.New("the prepared request is for another address or bloc; run prepare again")
	}

	seed, err := s.read(StateDir+"/"+installSeedFile, enroll.MaxSmallFile)
	if err != nil {
		return serviceInputs{}, fmt.Errorf("reading the install key: %w", err)
	}

	in.seed = []byte(strings.TrimSpace(string(seed)))
	if !seedNames(in.seed, a.InstallKey) {
		return serviceInputs{}, errors.New("the install key's seed does not name the request's install key")
	}

	if in.body, err = req.Encode(); err != nil {
		return serviceInputs{}, err
	}

	in.request = req.ID()

	if in.addr.CAPin != "" {
		ca, err := s.read(StateDir+"/"+caFile, enroll.MaxCAFile)
		switch {
		case err == nil:
			in.ca = ca
		case !errors.Is(err, os.ErrNotExist):
			return serviceInputs{}, err
		}
	}

	return in, nil
}

func (s *Service) link(in *serviceInputs) Link {
	return Link{
		Address: in.addr,
		Bloc:    in.bloc,
		Seed:    in.seed,
		CA:      in.ca,
		SaveCA: func(pem []byte) error {
			if err := replaceFile(s.Layout.P(StateDir), caFile, pem, 0o644); err != nil {
				return err
			}

			in.ca = pem

			return nil
		},
	}
}

// retryable are the admission refusals the service asks again after on
// the fetch backoff, because each clears on its own.
var retryable = map[string]bool{
	enroll.CodeBlocUnknown: true, enroll.CodePendingFull: true,
	enroll.CodeRateLimited: true, enroll.CodeUnavailable: true,
}

// enroll asks until a person approves, reads and stages the release,
// and waits for the install job. It never gives up on its own.
func (s *Service) enroll(ctx context.Context, in serviceInputs) error {
	pending := s.backoff(enroll.PendingBackoff())
	rejected := s.backoff(enroll.RejectedBackoff())
	retry := s.backoff(enroll.FetchBackoff())
	refusedInARow := 0

	for {
		wait, done, err := s.round(ctx, &in, pending, rejected, retry, &refusedInARow)
		if done || err != nil {
			return err
		}

		if err := s.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// round asks once and acts on the answer. It returns how long to wait
// before the next ask, or done with the service's end.
func (s *Service) round(ctx context.Context, in *serviceInputs, pending, rejected, retry *enroll.Backoff, refused *int) (time.Duration, bool, error) {
	s.note(PhaseAsking, s.status.Code)

	ans, err := s.Bus.Ask(ctx, s.link(in), in.body, in.request)
	if ctx.Err() != nil {
		return 0, true, ctx.Err()
	}

	if err != nil {
		s.logf("asking for the enrollment: %v", err)
		s.note(PhaseAsking, enroll.CodeOf(err))

		return retry.Next(), false, nil
	}

	s.status.Answers++
	s.status.State = string(ans.State)
	s.status.Verdict = string(ans.Verdict)

	switch ans.State {
	case enroll.StatePending:
		s.note(PhasePending, "")

		return pending.Next(), false, nil
	case enroll.StateRejected:
		s.note(PhaseRejected, "")

		return rejected.Next(), false, nil
	case enroll.StateRemoved:
		s.note(PhaseRemoved, "")

		return 0, true, ErrRemoved
	case enroll.StateRefused:
		code := enroll.CodeAnswerInvalid
		if ans.Refusal != nil {
			code = ans.Refusal.Code
		}

		return s.refusedAnswer(code, rejected, retry)
	case enroll.StateApproved:
	default:
		return retry.Next(), false, nil
	}

	pending.Reset()

	s.status.WorkerID = ans.WorkerID

	out := s.release(ctx, in, ans)

	switch {
	case out.stop != nil:
		return 0, true, out.stop
	case ctx.Err() != nil:
		return 0, true, ctx.Err()
	case out.credentialRefused:
		*refused++
		if *refused == 1 {
			return 0, false, nil
		}

		return retry.Next(), false, nil
	case out.staged:
		*refused = 0

		return s.awaitInstall(ctx, retry)
	}

	*refused = 0

	return out.wait, false, nil
}

// refusedAnswer acts on a refused ask.
func (s *Service) refusedAnswer(code string, rejected, retry *enroll.Backoff) (time.Duration, bool, error) {
	if code == enroll.CodeAlreadyEnrolled {
		s.note(PhaseStopped, code)

		return 0, true, nil
	}

	s.note(PhaseRefused, code)
	s.logf("the enrollment request was refused with %s", code)

	if retryable[code] {
		return retry.Next(), false, nil
	}

	return rejected.Next(), false, nil
}

// releaseOutcome is how a release read ended. lost reports a
// connection the bus closed, which release connects again.
type releaseOutcome struct {
	staged            bool
	credentialRefused bool
	lost              bool
	wait              time.Duration
	stop              error
}

// release reads and verifies the manifest set and the binary under the
// approved answer's install credential, and stages them. It stops in
// time to ask for a fresh credential before this one expires.
func (s *Service) release(ctx context.Context, in *serviceInputs, ans enroll.Answer) releaseOutcome {
	deadline := s.now()
	if ans.ExpiresAt != nil {
		deadline = ans.ExpiresAt.Add(-renewBefore)
	}

	if earliest := s.now().Add(minWindow); deadline.Before(earliest) {
		deadline = earliest
	}

	// The window runs on the service's clock, so the wait is the distance
	// to the deadline on that clock, never the deadline as a wall-clock time.
	rctx, cancel := context.WithTimeout(ctx, deadline.Sub(s.now()))
	defer cancel()

	s.note(PhaseApproved, s.status.Code)

	rel, err := s.Bus.OpenRelease(rctx, s.link(in), ans.WorkerID, ans.Credential)
	if err != nil {
		s.logf("opening the release read: %v", err)

		return releaseOutcome{credentialRefused: errors.Is(err, ErrCredentialRefused), wait: enroll.FetchBase}
	}

	defer func() {
		if rel != nil {
			rel.Close()
		}
	}()

	retry := s.backoff(enroll.FetchBackoff())
	lostInARow := 0

	for {
		s.report(rctx, rel)

		out, again := s.readRelease(rctx, rel)
		if out.lost {
			lostInARow++

			rel.Close()
			rel = nil

			if rel, out = s.reopenRelease(rctx, in, ans, retry, lostInARow); rel == nil {
				return out
			}

			continue
		}

		lostInARow = 0

		if !again {
			if out.stop != nil {
				s.report(rctx, rel)
			}

			return out
		}

		if err := s.sleep(rctx, retry.Next()); err != nil {
			return releaseOutcome{}
		}
	}
}

// reopenRelease connects the release read again under the credential
// it holds, after the bus closed its connection. The first loss in a
// row connects again at once, and each further one waits out the fetch
// backoff first, so a bus that closes every connection is never asked
// in a tight loop. When it can't connect, it returns no Release and the
// outcome to end the read with, which asks for a fresh credential at
// once when the bus refused this one.
func (s *Service) reopenRelease(ctx context.Context, in *serviceInputs, ans enroll.Answer, retry *enroll.Backoff, lostInARow int) (Release, releaseOutcome) {
	if lostInARow > 1 {
		if err := s.sleep(ctx, retry.Next()); err != nil {
			return nil, releaseOutcome{}
		}
	}

	s.logf("the bus closed the release read's connection, so the service connects again")

	rel, err := s.Bus.OpenRelease(ctx, s.link(in), ans.WorkerID, ans.Credential)
	if err != nil {
		s.logf("opening the release read again: %v", err)

		return nil, releaseOutcome{credentialRefused: errors.Is(err, ErrCredentialRefused), wait: enroll.FetchBase}
	}

	return rel, releaseOutcome{}
}

// readRelease reads the manifest set, verifies it, and fetches and
// stages the binary once. It reports again when the read should retry
// after the backoff under the same credential.
func (s *Service) readRelease(ctx context.Context, rel Release) (releaseOutcome, bool) {
	ma, err := rel.Manifest(ctx)
	if err != nil {
		return s.releaseFault("reading the manifest", err)
	}

	if ma.Refusal != nil {
		return s.releaseFault("reading the manifest", ma.Refusal.Err())
	}

	trust, err := enroll.ReadTrust(s.Layout.P(enroll.TrustDir))
	if err != nil {
		s.logf("reading the trust directory: %v", err)

		return releaseOutcome{}, true
	}

	v, err := enroll.VerifyManifestSet(s.Roots, trust, *ma.Set, s.now())
	if err != nil {
		return s.releaseFault("verifying the manifest", err)
	}

	bin, ok := v.Manifest.Binary(s.Arch)
	if !ok {
		s.logf("the release %s holds no worker binary for %s", v.Manifest.Version, s.Arch)
		s.note(PhaseRefused, "")

		return releaseOutcome{}, true
	}

	if err := s.stage(ctx, rel, *ma.Set, v.Manifest.Version, bin); err != nil {
		return s.releaseFault("fetching the worker binary", err)
	}

	s.note(PhaseStaged, "")
	s.status.Version = v.Manifest.Version

	return releaseOutcome{staged: true}, false
}

// releaseFault records a failed step of the release read and says
// whether to retry it under the same credential.
func (s *Service) releaseFault(step string, err error) (releaseOutcome, bool) {
	code := enroll.CodeOf(err)
	s.logf("%s: %v", step, err)

	switch {
	case enroll.StopsFetch(err):
		s.note(PhaseRemoved, code)

		return releaseOutcome{stop: ErrRemoved}, false
	case errors.Is(err, ErrCredentialRefused):
		return releaseOutcome{credentialRefused: true}, false
	case errors.Is(err, ErrConnectionLost):
		return releaseOutcome{lost: true}, false
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return releaseOutcome{}, false
	}

	s.note(PhaseRefused, code)

	return releaseOutcome{}, true
}

// report sends the service's last refusal code and its clock reading,
// at most once per enroll.StatusInterval. A failed report is logged
// only, because the next one carries the same news.
func (s *Service) report(ctx context.Context, rel Release) {
	now := s.now()
	if !s.lastAt.IsZero() && now.Sub(s.lastAt) < enroll.StatusInterval {
		return
	}

	s.lastAt = now

	ans, err := rel.Status(ctx, enroll.StatusRequest{Code: s.status.Code, Clock: now.UTC().Truncate(time.Second)})
	switch {
	case err != nil:
		s.logf("reporting the status: %v", err)
	case ans.Refusal != nil:
		s.logf("the status report was refused with %s", ans.Refusal.Code)
	}
}

// stagedAttempt returns the attempt counter the ready file holds, or 0.
func (s *Service) stagedAttempt() int {
	b, err := s.read(StagingDir+"/"+readyFile, 64)
	if err != nil {
		return 0
	}

	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return 0
	}

	return n
}

// awaitInstall waits for the install job to report on the attempt the
// service staged. A finished install ends the service; a refusal, or no
// report in time, stages the attempt again after the backoff.
func (s *Service) awaitInstall(ctx context.Context, retry *enroll.Backoff) (time.Duration, bool, error) {
	attempt := strconv.Itoa(s.attempt)
	until := s.now().Add(installWait)

	s.note(PhaseInstalling, "")

	for s.now().Before(until) {
		var st InstallStatus

		if err := readStatusFile(s.Layout.P(InstallStatusPath), &st); err == nil && st.Attempt == attempt {
			if st.Done {
				s.note(PhaseStopped, "")

				return 0, true, nil
			}

			s.logf("the install job refused attempt %s with %s", attempt, st.Code)
			s.note(PhaseRefused, st.Code)

			return retry.Next(), false, nil
		}

		if err := s.sleep(ctx, installPoll); err != nil {
			return 0, true, err
		}
	}

	s.logf("the install job did not report on attempt %s in %s, so the service stages it again", attempt, installWait)

	return 0, false, nil
}
