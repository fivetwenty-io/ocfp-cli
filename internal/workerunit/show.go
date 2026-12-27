package workerunit

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// Shown is what show reports: the request as prepare made it, the
// service's last status, and whether an enrolled worker is installed.
type Shown struct {
	Prepared `json:"prepared"`

	Status    *ServiceStatus `json:"status,omitempty"`
	Installed string         `json:"installed,omitempty"`
	// NoAddress reports a bastion with no enrollment address, whose
	// service is installed and stays stopped until it gets one. Status is
	// then what the hosting route last answered, when the service asked it.
	NoAddress bool `json:"noAddress,omitempty"`
}

// Show reads what any user may read of the enrollment: the address, the
// bloc name, the service's copy of the signed request, its status, and
// the installed version. It reads no seed, and it changes nothing.
func Show(l Layout) (Shown, error) {
	var out Shown

	if v := installedVersion(l); v != "" {
		out.Installed = v
	}

	raw, err := readPublic(l, EnrollmentPath, enroll.MaxAddress+1)
	if errors.Is(err, fs.ErrNotExist) {
		if out.Installed != "" {
			return out, nil
		}

		// The service writes a status that names no request while it waits
		// for the hosting route to give the address.
		st, serr := readServiceStatus(l)
		if serr != nil {
			return Shown{}, serr
		}

		if st == nil || st.Request != "" {
			return Shown{}, ErrNotConfigured
		}

		return Shown{NoAddress: true, Status: st}, nil
	}

	if err != nil {
		return Shown{}, err
	}

	addr, err := enroll.ParseAddress(strings.TrimSpace(string(raw)))
	if err != nil {
		return Shown{}, fmt.Errorf("%s: %w", EnrollmentPath, err)
	}

	bloc, err := readPublic(l, BlocPath, 64)
	if err != nil {
		return Shown{}, err
	}

	att, err := readPublic(l, StateDir+"/"+attestationFile, enroll.MaxSmallFile)
	if errors.Is(err, fs.ErrNotExist) && out.Installed != "" {
		return out, nil
	}

	if err != nil {
		return Shown{}, fmt.Errorf("the enrollment request is not prepared: %w", err)
	}

	a, err := enroll.ParseAttestation(att)
	if err != nil {
		return Shown{}, fmt.Errorf("%s: %w", StateDir+"/"+attestationFile, err)
	}

	in := Inputs{Address: addr, Bloc: strings.TrimSpace(string(bloc)), HostKey: a.HostKey}

	if out.Prepared, err = describe(in, enroll.Request{Attestation: att}); err != nil {
		return Shown{}, err
	}

	st, err := readServiceStatus(l)
	if err != nil {
		return Shown{}, err
	}

	// A status that names another request, or none, is from before this one
	// was prepared.
	if st != nil && st.Request == out.RequestID {
		out.Status = st
	}

	return out, nil
}

// readServiceStatus reads the service's status file, or returns nil when
// there is none.
func readServiceStatus(l Layout) (*ServiceStatus, error) {
	var st ServiceStatus

	err := readStatusFile(l.P(StateDir+"/"+statusFile), &st)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	return &st, nil
}

// installedVersion returns the worker version the install job recorded,
// when the binary is there too.
func installedVersion(l Layout) string {
	t, err := enroll.ReadTrust(l.P(enroll.TrustDir))
	if err != nil || t.Floors.Installed == "" {
		return ""
	}

	if _, _, err := enroll.OpenNoFollow(l.P(filepath.Dir(BinaryPath)), filepath.Base(BinaryPath), 1<<40); err != nil {
		return ""
	}

	return t.Floors.Installed
}

func readPublic(l Layout, abs string, limit int64) ([]byte, error) {
	return enroll.ReadNoFollow(l.P(filepath.Dir(abs)), filepath.Base(abs), limit)
}

// PrintShown writes what a person at the bastion needs to approve it:
// the fingerprint, the confirmation code, the approval link, and the
// first answer. None of them is a secret.
func PrintShown(w io.Writer, s Shown) error {
	var b strings.Builder

	if s.NoAddress && s.Status != nil {
		_, err := io.WriteString(w, StatusSentence(s.Status)+"\n")

		return err
	}

	if s.NoAddress {
		_, err := io.WriteString(w, "This bastion has no enrollment address yet, so the enrollment service "+
			"is installed and stays stopped until one is configured.\n")

		return err
	}

	if s.Installed != "" && s.RequestID == "" {
		fmt.Fprintf(&b, "The bloc worker %s is installed, and the enrollment is finished.\n", s.Installed)
		fmt.Fprintf(&b, "If a person removed it in the bloc's workers panel, run '%s' on the bastion, "+
			"and then the command that the bloc's Workers tab shows.\n", retireCommandLine)

		_, err := io.WriteString(w, b.String())

		return err
	}

	fmt.Fprintf(&b, "Bloc:              %s\n", s.Bloc)
	fmt.Fprintf(&b, "Host key:          %s\n", s.Fingerprint)
	fmt.Fprintf(&b, "Confirmation code: %s\n", s.Confirmation)
	fmt.Fprintf(&b, "Approve it at:     %s\n", s.Link)
	fmt.Fprintf(&b, "%s\n", StatusSentence(s.Status))

	_, err := io.WriteString(w, b.String())

	return err
}

// StatusSentence says in one sentence where the request stands.
func StatusSentence(st *ServiceStatus) string {
	switch {
	case st == nil:
		return "The bastion has not had an answer yet, and it keeps asking."
	case st.Phase == PhaseWaiting, st.Phase == PhaseStopped, st.Phase == PhaseRemoved:
		// These say where the service is, whoever answered.
	case st.Answers == 0:
		return "The bastion has not had an answer yet, and it keeps asking."
	}

	switch st.Phase {
	case PhaseWaiting:
		return "The bastion is waiting for the hosting bloc to give it an enrollment address."
	case PhasePending:
		return "The request is waiting for a person to approve it in the bloc's workers panel."
	case PhaseApproved, PhaseStaged, PhaseInstalling:
		return "The request is approved, and the bastion is installing its worker on its own."
	case PhaseRejected:
		return "A person rejected the request. The bastion asks again every 10 minutes, " +
			"and a person can reopen it in the bloc's workers panel. To ask with new keys in its place, run '" +
			anewCommandLine + "' on the bastion."
	case PhaseRemoved:
		return "A person removed this worker, so the bastion stopped asking. To enroll it anew, run '" +
			anewCommandLine + "' on the bastion, which signs a new request with new keys."
	}

	return refusalSentence(st.Phase, st.Code)
}

// refusalSentence names the refusal that code stands for. After one of them
// the service stopped for good, and after every other one it keeps asking.
func refusalSentence(phase, code string) string {
	if phase == PhaseStopped {
		switch code {
		case "":
			return "The bloc worker is installed, so the enrollment service stopped asking."
		case enroll.CodeAlreadyEnrolled:
			return "This request's worker is enrolled already, so the bastion stopped asking. If no bloc worker runs " +
				"on this bastion, run '" + anewCommandLine + "' on the bastion, which signs a new request with new keys, " +
				"and remove the old worker in the bloc's workers panel."
		case CodeHostingClosed:
			return "The hosting bloc's enrollment route is closed, so the bastion stopped asking it for an address. " +
				"To enroll the bastion, run the command that the bloc's Workers tab shows."
		}

		return "The last answer refused the request with " + code + ", and the bastion stopped asking."
	}

	switch code {
	case enroll.CodeBlocUnknown:
		return "The bloc isn't registered yet, and the bastion keeps asking until it is."
	case enroll.CodePendingFull, enroll.CodeRateLimited:
		return "The bloc is receiving requests from other machines. An org administrator who opens the " +
			"approval link and records this bastion's host key with the confirmation code gives it a lane of its own."
	case enroll.CodeAlreadyEnrolled:
		return "The worker is enrolled already."
	case "":
		return "The bastion keeps asking."
	}

	return "The last answer refused the request with " + code + ", and the bastion keeps retrying on its own."
}
