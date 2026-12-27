package bastion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

const (
	// peerReadTimeout bounds the read of one other bastion's address.
	peerReadTimeout = 10 * time.Second

	// peerReadLimit bounds how many other bastions are read at once.
	peerReadLimit = 4

	// answerPollInterval and answerPolls bound how long the bootstrap
	// waits for the enrollment service's first answer before it reports.
	answerPollInterval = 3 * time.Second
	answerPolls        = 10

	// peerAddressCommand prints the enrollment address another bastion
	// holds, or nothing when it holds none. The address is no secret on
	// the bastion, which keeps it readable to every user.
	peerAddressCommand = "cat " + workerunit.EnrollmentPath + " 2>/dev/null || true"
)

// howToGiveTheAddress says where a person finds the command that carries
// the enrollment address, and how to enroll the bastion when the address is
// set in another way. The worker mode does that also on a provisioned
// bastion, which a full init skips.
func howToGiveTheAddress(bloc string) string {
	return "run the command that the bloc's Workers tab shows, which sets " + config.EnvWorkerEnrollment + ". " +
		"Or set bastion.worker.enrollment in the bloc's config, or keep the address in " + workerunit.EnrollmentPath +
		" on the bastion, and then run 'ocfp init bastion --bloc " + bloc + " --worker'"
}

var (
	// ErrWorkerModeNoAddress reports --worker with no enrollment address
	// anywhere the bootstrap looks.
	ErrWorkerModeNoAddress = errors.New("--worker sets up the bloc worker's enrollment, and no enrollment address is set")

	// errNoEnrollCLI reports a bastion whose ocfp has no 'worker enroll'
	// even after the bootstrap put the configured ocfp in place.
	errNoEnrollCLI = errors.New("the bastion's ocfp has no 'worker enroll' command")

	// errNoWhenIdleCLI reports a bastion whose ocfp can't check for a
	// running job even after the bootstrap put the configured ocfp in
	// place.
	errNoWhenIdleCLI = errors.New("the bastion's ocfp has no 'worker when-idle' command")

	// errWorkerNotUpdated reports a worker that was left as it was, because
	// a job or an upgrade was running.
	errWorkerNotUpdated = errors.New("the bloc worker wasn't updated")
)

// enrollmentSources is where the worker enrollment finds its address and
// what it waits with. Its zero fields take the production defaults.
type enrollmentSources struct {
	getenv       func(string) string
	dataHome     string
	userSettings string
	peers        func(context.Context) []workerunit.Candidate
	own          func(context.Context) []workerunit.Candidate
	updateCLI    func(context.Context) error
	wantCLI      func(context.Context) (ocfpWant, error)
	sleep        func(context.Context, time.Duration) error
	answerWait   int
}

// sources returns the enrollment's sources with every unset field filled
// with its production default.
func (m *Manager) sources() enrollmentSources {
	var s enrollmentSources
	if m.enrollment != nil {
		s = *m.enrollment
	}

	if s.getenv == nil {
		s.getenv = os.Getenv
	}

	if s.dataHome == "" {
		s.dataHome = config.DataHome()
	}

	if s.userSettings == "" {
		s.userSettings = filepath.Join(config.ConfigHome(), "config.yml")
	}

	if s.peers == nil {
		s.peers = m.configPeers
	}

	if s.own == nil {
		s.own = m.ownBastionAddress
	}

	if s.updateCLI == nil {
		s.updateCLI = m.setupWorkerOCFPCLI
	}

	if s.wantCLI == nil {
		s.wantCLI = m.wantedOCFP
	}

	if s.sleep == nil {
		s.sleep = sleepContext
	}

	if s.answerWait <= 0 {
		s.answerWait = answerPolls
	}

	return s
}

// installWorkerService sets up the bloc worker's enrollment on the
// bastion. With no enrollment address anywhere it still installs the
// enrollment service, leaves it stopped, and says where the address
// comes from.
func (m *Manager) installWorkerService(ctx context.Context) error {
	return m.enrollWorker(ctx, false)
}

// runWorkerOnlyMode sets up the bloc worker's enrollment and does nothing
// else, for a bastion that a full init provisioned before it had an
// enrollment address. It is asked for by name, so with no address it
// refuses instead of leaving the service stopped.
func (m *Manager) runWorkerOnlyMode(ctx context.Context) error {
	m.log.Info("Worker mode: setting up the bloc worker's enrollment only")

	err := m.enrollWorker(ctx, true)
	if err != nil {
		return fmt.Errorf("bloc worker enrollment failed: %w", err)
	}

	m.logFinished("Bloc worker enrollment set up", "bloc", m.config.Name)

	return nil
}

// enrollWorker finds the enrollment address, checks it on this machine,
// and then writes the worker's files and the address to the bastion and
// runs prepare there, which signs the request and starts the service. The
// address travels only as an uploaded file, so no command line or log
// line holds it. A dry run checks the address and changes nothing.
func (m *Manager) enrollWorker(ctx context.Context, required bool) error {
	bloc := m.config.Name
	src := m.sources()
	dryRun := m.isDryRun()

	_, err := workerunit.Dir(bloc)
	if err != nil {
		if required {
			return fmt.Errorf("setting up the bloc worker's enrollment: %w", err)
		}

		// A bloc whose name isn't of the bloc form can't enroll a worker,
		// and that is no reason to fail the rest of its bootstrap.
		m.log.Warnw("Skipping the bloc worker's enrollment: the bloc's name is not of the form ocfp-<name>",
			"bloc", bloc)
		m.progressf("The bloc worker's enrollment was skipped, because the bloc name %q is not of the form ocfp-<name>.\n",
			bloc)

		return nil
	}

	located, found, err := m.locateEnrollment(ctx, src, dryRun)
	if err != nil {
		return err
	}

	if !found && required {
		return fmt.Errorf("%w for %s: %s", ErrWorkerModeNoAddress, bloc, howToGiveTheAddress(bloc))
	}

	if dryRun {
		m.logDryRunEnrollment(bloc, located, found)

		return nil
	}

	probe, err := m.probeEnrollHost(ctx, bloc, src)

	var ocfpBusy *ocfpBusyError

	switch {
	case errors.As(err, &ocfpBusy):
		return m.workerNotUpdated(bloc, ocfpBusy.reason, required)
	case err != nil:
		return err
	}

	busy, err := m.installWorkerFiles(ctx, bloc, probe)
	if err != nil {
		return err
	}

	if busy != "" {
		return m.workerNotUpdated(bloc, busy, required)
	}

	prepared, err := m.runEnrollment(ctx, bloc, located, found)
	if err != nil {
		return err
	}

	if found {
		err = m.keepEnrollmentRecord(src, bloc, located)
		if err != nil {
			return err
		}
	}

	return m.reportEnrollment(ctx, src, bloc, prepared)
}

// locateEnrollment finds the address from the environment, the bloc's
// config, the user settings file, this workstation's records, and the
// other bastions, and last the enrollment file on this bloc's own bastion,
// in that order. A dry run asks no bastion. found
// is false when no source holds an address.
func (m *Manager) locateEnrollment(
	ctx context.Context, src enrollmentSources, dryRun bool,
) (workerunit.Located, bool, error) {
	setting, settingSource := m.config.Bastion.Worker.EnrollmentSetting(src.getenv)

	userSetting, err := workerunit.ReadUserSetting(src.userSettings)
	if err != nil {
		return workerunit.Located{}, false, fmt.Errorf("reading the enrollment address from %s: %w", src.userSettings, err)
	}

	sources := workerunit.Sources{
		Setting:       setting,
		SettingSource: settingSource,
		UserSettings:  userSetting,
		Records:       workerunit.ReadRecords(src.dataHome),
	}

	if !dryRun {
		sources.Peers = src.peers
		sources.Own = src.own
	}

	located, err := workerunit.Locate(ctx, sources)

	for _, skipped := range located.Skipped {
		m.log.Warnw("Passed over an enrollment address that does not hold to its form",
			"source", skipped.Source, "bloc", skipped.Bloc)
	}

	switch {
	case errors.Is(err, workerunit.ErrNoEnrollmentAddress):
		return workerunit.Located{}, false, nil
	case err != nil:
		return workerunit.Located{}, false, fmt.Errorf("finding the enrollment address: %w", err)
	}

	return located, true, nil
}

// logDryRunEnrollment says what the real run would do, naming where the
// address came from and its host, and never the address.
func (m *Manager) logDryRunEnrollment(bloc string, located workerunit.Located, found bool) {
	if !found {
		m.log.Infow("DRY RUN: Would set up the bloc worker's enrollment and leave its service stopped, "+
			"because no enrollment address is set", "bloc", bloc)

		return
	}

	m.log.Infow("DRY RUN: Would set up the bloc worker's enrollment",
		"bloc", bloc, "source", located.Source, "ui_host", located.Address.UIHost)
}

// probeEnrollHost reads the operator, the host key, and the bastion's
// ocfp. An ocfp that lacks 'worker enroll' or 'worker when-idle', or whose
// signing roots or digest differ from the one the bloc build installs, gets
// the configured ocfp first. The bootstrap refuses when it still differs,
// before anything on the bastion changes, and an ocfpBusyError says that a
// running job kept the configured one out.
func (m *Manager) probeEnrollHost(ctx context.Context, bloc string, src enrollmentSources) (workerunit.Probe, error) {
	probe, err := m.probeWorkerHost(ctx, bloc)
	if err != nil {
		return workerunit.Probe{}, err
	}

	want, err := src.wantCLI(ctx)
	if err != nil {
		return workerunit.Probe{}, fmt.Errorf("settling the ocfp the bastion needs for the worker enrollment: %w", err)
	}

	reason := want.differs(probe.OCFP)
	if err := missingCLI(probe); err != nil {
		reason = err.Error()
	}

	if reason == "" {
		return probe, nil
	}

	m.log.Infow("The bastion's ocfp differs from the one the bloc build installs, so the bootstrap replaces it",
		"bloc", bloc, "reason", reason)

	err = src.updateCLI(ctx)
	if err != nil {
		return workerunit.Probe{}, fmt.Errorf("updating the bastion's ocfp for the worker enrollment: %w", err)
	}

	probe, err = m.probeWorkerHost(ctx, bloc)
	if err != nil {
		return workerunit.Probe{}, err
	}

	if err := missingCLI(probe); err != nil {
		return workerunit.Probe{}, fmt.Errorf("%w: set bastion.ocfpCli to a release that has it, "+
			"or leave it unset so the bastion gets this ocfp's own version", err)
	}

	if !want.settled(probe.OCFP) {
		return workerunit.Probe{}, &sigchain.Error{
			Code:   CodeOCFPCLITrustMismatch,
			Detail: "the bastion's ocfp still differs from the one the bloc build installs after the update, because " + want.differs(probe.OCFP),
		}
	}

	return probe, nil
}

// missingCLI names the command the worker's setup needs that the
// bastion's ocfp doesn't have, or returns nil when it has them all.
func missingCLI(probe workerunit.Probe) error {
	switch {
	case !probe.EnrollCLI:
		return errNoEnrollCLI
	case !probe.IdleCLI:
		return errNoWhenIdleCLI
	default:
		return nil
	}
}

// probeWorkerHost reads the operator, the host key, and the ocfp the
// bastion runs, with a script that changes nothing.
func (m *Manager) probeWorkerHost(ctx context.Context, bloc string) (workerunit.Probe, error) {
	cmd, err := workerunit.ProbeCommand(bloc)
	if err != nil {
		return workerunit.Probe{}, fmt.Errorf("setting up the bloc worker's enrollment: %w", err)
	}

	result, err := m.sshClient.ExecuteCommand(ctx, cmd)
	if err != nil {
		return workerunit.Probe{}, workerStepError("probing the bastion for the bloc worker", result, err)
	}

	if result == nil {
		return workerunit.Probe{}, fmt.Errorf("probing the bastion for the bloc worker: %w", workerunit.ErrProbe)
	}

	probe, err := workerunit.ParseProbe(result.Stdout)
	if err != nil {
		return workerunit.Probe{}, fmt.Errorf("probing the bastion for the bloc worker: %w", err)
	}

	return probe, nil
}

// installWorkerFiles creates the worker's directory and writes its
// loopback key, the bastion record, and its unit, and it restarts a
// running worker when any of them changed. The bastion's ocfp does it all
// under the lock an upgrade takes, so beside a running job nothing changes
// and installWorkerFiles returns the reason ParseBusy reads.
func (m *Manager) installWorkerFiles(ctx context.Context, bloc string, probe workerunit.Probe) (string, error) {
	const what = "installing the bloc worker's files"

	cmd, err := workerunit.UpdateCommand(bloc, probe)
	if err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}

	result, err := m.sshClient.ExecuteCommand(ctx, cmd)
	if err != nil {
		return "", workerStepError(what, result, err)
	}

	if result == nil {
		return "", nil
	}

	return workerunit.ParseBusy(result.Stdout), nil
}

// workerNotUpdated says that the worker was left as it was, why, and what
// to run later. A full init goes on with the rest of its work, and --worker,
// which has no other work, fails. The command it names is the one with
// --worker for both, because a full init skips a provisioned bastion.
func (m *Manager) workerNotUpdated(bloc, busy string, required bool) error {
	doing, end := "it is running a job", "job"
	if busy == workerunit.BusyUpgrade {
		doing, end = "an upgrade of it is running", "upgrade"
	}

	again := "'ocfp init bastion --bloc " + bloc + " --worker'"

	if required {
		return fmt.Errorf("%w, because %s; run %s again when the %s has ended", errWorkerNotUpdated, doing, again, end)
	}

	m.log.Warnw("The bloc worker wasn't updated", "bloc", bloc, "running", end)
	m.progressf("The bloc worker wasn't updated, because %s. Run %s when the %s has ended.\n", doing, again, end)

	return nil
}

// runEnrollment uploads the address, when there is one, and runs the
// enrollment script, which places the bloc's name and the address in the
// root-owned enrollment directory and runs prepare. It returns what
// prepare printed.
func (m *Manager) runEnrollment(
	ctx context.Context, bloc string, located workerunit.Located, found bool,
) (workerunit.Shown, error) {
	if found {
		err := m.uploadEnrollment(ctx, bloc, located.Raw)
		if err != nil {
			return workerunit.Shown{}, err
		}
	}

	cmd, err := workerunit.EnrollCommand(bloc, found)
	if err != nil {
		return workerunit.Shown{}, fmt.Errorf("setting up the bloc worker's enrollment: %w", err)
	}

	const what = "preparing and signing the enrollment request"

	result, err := m.sshClient.ExecuteCommand(ctx, cmd)
	if err != nil {
		return workerunit.Shown{}, workerStepError(what, result, err)
	}

	if result == nil {
		return workerunit.Shown{}, fmt.Errorf("%s: %w", what, workerunit.ErrNoShown)
	}

	shown, err := workerunit.ParseShown(result.Stdout)
	if err != nil {
		return workerunit.Shown{}, fmt.Errorf("%s: %w", what, err)
	}

	return shown, nil
}

// uploadEnrollment sends the address to the worker's directory as a
// secret file, which travels only over SFTP or SCP and never in a command
// line. The local copy is private to the operator and removed at once.
func (m *Manager) uploadEnrollment(ctx context.Context, bloc, raw string) error {
	remote, err := workerunit.EnrollmentUploadPath(bloc)
	if err != nil {
		return fmt.Errorf("uploading the enrollment address: %w", err)
	}

	f, err := os.CreateTemp("", "ocfp-enrollment-")
	if err != nil {
		return fmt.Errorf("making a private copy of the enrollment address: %w", err)
	}

	local := f.Name()

	defer func() { _ = os.Remove(local) }()

	_, err = f.WriteString(raw + "\n")

	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}

	if err != nil {
		return fmt.Errorf("making a private copy of the enrollment address: %w", err)
	}

	err = m.sshClient.TransferFile(ctx, local, remote, ssh.TransferOptions{Verify: true, Secret: true})
	if err != nil {
		return fmt.Errorf("uploading the enrollment address to %s: %w", remote, err)
	}

	return nil
}

// keepEnrollmentRecord keeps the address as this bloc's record on the
// workstation, so the next bloc's bootstrap finds it, and names the other
// bastion it came from when one supplied it.
func (m *Manager) keepEnrollmentRecord(src enrollmentSources, bloc string, located workerunit.Located) error {
	err := workerunit.WriteRecord(src.dataHome, bloc, located.Raw)
	if err != nil {
		return err
	}

	if located.Peer != "" {
		m.progressf("Using the enrollment address for %s that the bastion of bloc %s holds.\n",
			located.Address.UIHost, located.Peer)
	}

	return nil
}

// reportEnrollment says where the enrollment stands. A request that
// prepare signed is followed until the service has its first answer, or
// for a short while, so the operator sees the approval link and the
// request's state together.
func (m *Manager) reportEnrollment(
	ctx context.Context, src enrollmentSources, bloc string, shown workerunit.Shown,
) error {
	switch {
	case shown.NoAddress:
		m.log.Infow("The bloc worker's enrollment service is installed and stays stopped until it has an address",
			"bloc", bloc)
		m.progressf("No enrollment address is set for %s, so its enrollment service is installed and stopped. "+
			"To start it, %s.\n", bloc, howToGiveTheAddress(bloc))

		return nil
	case shown.Installed != "" && shown.RequestID == "":
		m.log.Infow("The bloc worker is installed, so the enrollment is finished",
			"bloc", bloc, "version", shown.Installed)

		return m.printShown(shown)
	}

	m.log.Infow("The bloc worker is asking to enroll",
		"bloc", bloc, "request", shown.RequestID, "host_key_fingerprint", shown.Fingerprint)

	status, err := m.awaitFirstAnswer(ctx, src)
	if err != nil {
		return err
	}

	shown.Status = status

	return m.printShown(shown)
}

// awaitFirstAnswer reads the service's status until it has an answer,
// for at most src.answerWait reads. It returns the last status it read.
func (m *Manager) awaitFirstAnswer(ctx context.Context, src enrollmentSources) (*workerunit.ServiceStatus, error) {
	var status *workerunit.ServiceStatus

	for i := range src.answerWait {
		if i > 0 {
			err := src.sleep(ctx, answerPollInterval)
			if err != nil {
				return nil, fmt.Errorf("waiting for the enrollment service's first answer: %w", err)
			}
		}

		result, err := m.sshClient.ExecuteCommand(ctx, workerunit.ShowCommand())
		if err != nil {
			return nil, workerStepError("reading the enrollment's status", result, err)
		}

		if result == nil {
			continue
		}

		shown, err := workerunit.ParseShown(result.Stdout)
		if err != nil {
			return nil, fmt.Errorf("reading the enrollment's status: %w", err)
		}

		status = shown.Status
		if answered(status) {
			return status, nil
		}
	}

	return status, nil
}

// answered reports a status that says more than that the service is
// still asking.
func answered(st *workerunit.ServiceStatus) bool {
	return st != nil && (st.Answers > 0 || st.Phase == workerunit.PhaseWaiting)
}

func (m *Manager) printShown(shown workerunit.Shown) error {
	if m.options == nil || m.options.ProgressOut == nil {
		return nil
	}

	err := workerunit.PrintShown(m.options.ProgressOut, shown)
	if err != nil {
		return fmt.Errorf("reporting the bloc worker's enrollment: %w", err)
	}

	return nil
}

func (m *Manager) progressf(format string, args ...any) {
	if m.options != nil && m.options.ProgressOut != nil {
		_, _ = fmt.Fprintf(m.options.ProgressOut, format, args...)
	}
}

// sleepContext waits for d, or until ctx ends.
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// configPeers reads the enrollment address on the bastion of every other
// bloc in the config file this bloc was loaded from.
func (m *Manager) configPeers(ctx context.Context) []workerunit.Candidate {
	path := m.config.SourcePath
	if path == "" {
		return nil
	}

	names, err := config.ListBlocNames(path)
	if err != nil {
		m.log.Warnw("Could not list the workstation's other blocs, so their bastions are not asked", "error", err)

		return nil
	}

	return m.collectPeers(ctx, names, func(ctx context.Context, bloc string) (string, error) {
		return m.readPeerAddress(ctx, path, bloc)
	})
}

// collectPeers reads every other bloc's address with read, a few at a
// time and each under its own time limit. A bastion that can't be read,
// or holds no address, is passed over. The result is ordered by bloc.
func (m *Manager) collectPeers(
	ctx context.Context, names []string, read func(context.Context, string) (string, error),
) []workerunit.Candidate {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out []workerunit.Candidate
	)

	limit := make(chan struct{}, peerReadLimit)

	for _, bloc := range names {
		if bloc == m.config.Name {
			continue
		}

		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()

			readCtx, cancel := context.WithTimeout(ctx, peerReadTimeout)
			defer cancel()

			raw, err := read(readCtx, bloc)
			if err != nil {
				m.log.Infow("Could not read the enrollment address on another bastion", "bloc", bloc, "error", err)

				return
			}

			if raw == "" {
				return
			}

			found := workerunit.Candidate{Source: workerunit.SourcePeer, Bloc: bloc, Raw: raw}

			mu.Lock()
			defer mu.Unlock()

			out = append(out, found)
		})
	}

	wg.Wait()

	slices.SortFunc(out, func(a, b workerunit.Candidate) int { return strings.Compare(a.Bloc, b.Bloc) })

	return out
}

// ownBastionAddress reads the enrollment file on the bastion this run sets
// up, with the connection the run already holds. That connection is the
// bastion's own shell when ocfp runs there. A bastion that holds no file,
// or cannot be read, gives no candidate.
func (m *Manager) ownBastionAddress(ctx context.Context) []workerunit.Candidate {
	if m.sshClient == nil {
		return nil
	}

	result, err := m.sshClient.ExecuteCommand(ctx, peerAddressCommand)
	if err != nil || result == nil {
		m.log.Infow("Could not read the enrollment address on this bastion", "bloc", m.config.Name, "error", err)

		return nil
	}

	raw, err := peerAddress(result.Stdout)
	if err != nil || raw == "" {
		return nil
	}

	return []workerunit.Candidate{{Source: workerunit.SourceOwnBastion, Bloc: m.config.Name, Raw: raw}}
}

// readPeerAddress connects to bloc's bastion as its own bootstrap would,
// with a connection lookup that writes nothing, and reads its address.
func (m *Manager) readPeerAddress(ctx context.Context, path, bloc string) (string, error) {
	cfg, err := config.LoadWithParams(path, bloc)
	if err != nil {
		return "", fmt.Errorf("loading the bloc's config: %w", err)
	}

	initializer, err := (&Manager{config: cfg, log: m.log}).getProviderInitializer()
	if err != nil {
		return "", err
	}

	details, err := initializer.PreviewConnectionDetails(ctx)
	if err != nil {
		return "", fmt.Errorf("finding the bastion: %w", err)
	}

	client := ssh.NewClient(&ssh.ConnectionDetails{
		Host:           details.Host,
		Port:           details.Port,
		User:           details.User,
		PrivateKeyPath: details.PrivateKeyPath,
		Password:       details.Password,
		SSHOptions:     details.SSHOptions,
		UseSSHPass:     details.UseSSHPass,
	}, &ssh.ProvisioningOptions{})

	err = client.Connect(ctx)
	if err != nil {
		return "", fmt.Errorf("connecting to the bastion: %w", err)
	}

	defer func() { _ = client.Close() }()

	result, err := client.ExecuteCommand(ctx, peerAddressCommand)
	if err != nil {
		return "", fmt.Errorf("reading the enrollment address: %w", err)
	}

	if result == nil {
		return "", nil
	}

	return peerAddress(result.Stdout)
}

// peerAddress takes the address from what a bastion printed, which is its
// last line after any login banner. It refuses a line longer than any
// address, without quoting it.
func peerAddress(out string) (string, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")

	last := strings.TrimSpace(lines[len(lines)-1])
	if len(last) > enroll.MaxAddress {
		return "", fmt.Errorf("the bastion printed %d bytes, more than an enrollment address holds", len(last))
	}

	return last, nil
}

// workerStepError wraps a failed step with the tail of its output. None of
// the scripts prints the enrollment address, so the output never holds it.
func workerStepError(what string, result *ssh.CommandResult, err error) error {
	if result != nil {
		if tail := extractTail(result.Stderr + "\n" + result.Stdout); tail != "" {
			return fmt.Errorf("%s: %w\n--- output ---\n%s", what, err, tail)
		}
	}

	return fmt.Errorf("%s: %w", what, err)
}
