package bastion

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/provision"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// ocfpBusyError reports an ocfp that was not replaced, because a job or an
// upgrade of the bloc worker was running. Its reason is the one ParseBusy
// reads.
type ocfpBusyError struct {
	reason string
}

func (e *ocfpBusyError) Error() string {
	if e.reason == workerunit.BusyUpgrade {
		return "the bastion's ocfp wasn't replaced, because an upgrade of the bloc worker is running"
	}

	return "the bastion's ocfp wasn't replaced, because the bloc worker is running a job"
}

// ends names what has to end before the ocfp can be replaced.
func (e *ocfpBusyError) ends() string {
	if e.reason == workerunit.BusyUpgrade {
		return "upgrade"
	}

	return "job"
}

// swapOCFP runs a script that replaces the bastion's ocfp, and returns an
// ocfpBusyError when a running job kept the installed one in place.
func (m *Manager) swapOCFP(ctx context.Context, script, name string) error {
	out, err := m.executeScriptOutput(ctx, script, name)
	if err != nil {
		return err
	}

	if reason := workerunit.ParseBusy(out); reason != "" {
		return &ocfpBusyError{reason: reason}
	}

	if strings.Contains(out, provision.OCFPUnsyncedMarker) {
		m.log.Warnw("The new ocfp is in place, but the bastion couldn't sync the change to disk, so a power loss could bring the old one back",
			"path", provision.OCFPInstallPath)
	}

	return nil
}

// ocfpAgain is the command that replaces the bastion's ocfp and does
// nothing else.
func (m *Manager) ocfpAgain() string {
	return "'ocfp init bastion --bloc " + m.config.Name + " --ocfp'"
}

// withRetryAdvice adds what to run, and when, to an ocfpBusyError, and
// returns any other error as it is.
func (m *Manager) withRetryAdvice(err error) error {
	var busy *ocfpBusyError
	if !errors.As(err, &busy) {
		return err
	}

	return fmt.Errorf("%w; run %s again when the %s has ended", err, m.ocfpAgain(), busy.ends())
}

// keepOCFP lets init go on with the ocfp the bastion already has, after
// cause kept the new one out, and says so. It refuses an ocfp that names
// other signing roots than the bloc's trust needs, because init would go on
// with roots the operator didn't choose. The bloc worker's setup can't go
// on beside a running job, so for it the busy error comes back.
func (m *Manager) keepOCFP(ctx context.Context, trust ocfpCLITrust, cause error, forWorker bool) error {
	cmd, err := workerunit.OCFPStateCommand()
	if err != nil {
		return fmt.Errorf("reading the signing roots of the bastion's ocfp: %w", err)
	}

	result, err := m.sshClient.ExecuteCommand(ctx, cmd)
	if err != nil {
		return fmt.Errorf("%w, and reading the signing roots of the ocfp the bastion has failed: %w", cause, err)
	}

	var state workerunit.OCFPState
	if result != nil {
		state = workerunit.ParseOCFPState(result.Stdout)
	}

	want := ocfpWant{Roots: signingRootsFor(trust)}
	if !want.settled(state) {
		return &sigchain.Error{
			Code: CodeOCFPCLITrustMismatch,
			Detail: fmt.Sprintf("init can't go on with the ocfp the bastion has, because %s, and the new one wasn't installed (%v)",
				want.differs(state), m.withRetryAdvice(cause)),
		}
	}

	var busy *ocfpBusyError
	if !errors.As(cause, &busy) {
		m.log.Warnw("Failed to install OCFP binary, keeping the existing one", "error", cause)

		return nil
	}

	if forWorker {
		return busy
	}

	m.log.Warnw("The bastion's ocfp wasn't replaced, keeping the existing one", "running", busy.ends())
	m.progressf("%s. Init goes on with the ocfp that is there. Run %s when the %s has ended.\n",
		"T"+strings.TrimPrefix(busy.Error(), "t"), m.ocfpAgain(), busy.ends())

	return nil
}
