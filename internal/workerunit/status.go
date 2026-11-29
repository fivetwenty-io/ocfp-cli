package workerunit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// The phases the enrollment service reports in its status file.
const (
	PhaseWaiting    = "waiting"    // waiting for the hosting route to give an address
	PhaseAsking     = "asking"     // sending the signed request
	PhasePending    = "pending"    // a person has not approved the request yet
	PhaseRejected   = "rejected"   // a person rejected the request
	PhaseRemoved    = "removed"    // a person removed the worker, so the service stopped
	PhaseApproved   = "approved"   // approved, reading the release
	PhaseStaged     = "staged"     // a verified download waits for the install job
	PhaseRefused    = "refused"    // the last answer or check refused, and the service retries
	PhaseStopped    = "stopped"    // the service stopped for good
	PhaseInstalling = "installing" // the install job is running
)

// ServiceStatus is what the enrollment service last saw, which show
// reads and prints. It holds no key, token, or credential.
type ServiceStatus struct {
	Phase    string    `json:"phase"`
	State    string    `json:"state,omitempty"`
	Verdict  string    `json:"verdict,omitempty"`
	Code     string    `json:"code,omitempty"`
	Request  string    `json:"request,omitempty"`
	WorkerID string    `json:"workerId,omitempty"`
	Version  string    `json:"version,omitempty"`
	Answers  int       `json:"answers"`
	At       time.Time `json:"at"`
}

// InstallStatus is the install job's last outcome. Attempt is the
// staged attempt it handled, which the service wrote in the ready file.
type InstallStatus struct {
	Attempt string    `json:"attempt"`
	Code    string    `json:"code,omitempty"`
	Done    bool      `json:"done"`
	At      time.Time `json:"at"`
}

// readStatusFile reads and decodes a small JSON status file without
// following a link.
func readStatusFile(path string, v any) error {
	b, err := enroll.ReadNoFollow(filepath.Dir(path), filepath.Base(path), enroll.MaxSmallFile)
	if err != nil {
		return err
	}

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()

	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s does not decode: %w", path, err)
	}

	return nil
}

// writeStatusFile writes v as path's new content at mode 0644. The
// directory must belong to the writer.
func writeStatusFile(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}

	return replaceFile(filepath.Dir(path), filepath.Base(path), append(b, '\n'), 0o644)
}

// replaceFile writes b as name's new content at mode, through a fresh
// file beside it that is renamed over it, so a reader never sees half a
// file. The directory must belong to the writer, so only the writer can
// race the rename.
func replaceFile(dir, name string, b []byte, mode os.FileMode) error {
	tmp := "." + name + ".new"

	if err := unlinkNoFollow(dir, tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := enroll.CreateExclusive(dir, tmp, b, -1, -1, mode); err != nil {
		return err
	}

	if err := os.Rename(filepath.Join(dir, tmp), filepath.Join(dir, name)); err != nil {
		_ = unlinkNoFollow(dir, tmp)

		return err
	}

	return nil
}
