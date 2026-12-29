package jobexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/fivetwenty-io/ocfp-cli/internal/marker"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// startedFile is the record a create verb writes, under the state directory
// of the env it builds, right before it deploys. It says that the deployment
// is create's own and not yet built, so a create that failed can run again
// over what it left. It goes once the deployment is built, and a teardown
// takes it away with the deployment.
//
// A director that lists a deployment for which the host holds no record may
// hold one that works, so create refuses it.
const startedFile = "create-started"

// startedRecord is what the record holds.
type startedRecord struct {
	Verb       string `json:"verb"`
	Deployment string `json:"deployment"`
}

// errOtherDeployment reports a record that names another deployment.
var errOtherDeployment = errors.New("it names another deployment")

// writeStarted puts the record on the disk, together with the state
// directory that claim made for it, so a host that stops during the deploy
// still knows whose deployment it is.
func (x *blocRun) writeStarted() error {
	err := x.writeRecord(startedFile, startedRecord{Verb: x.k.verb, Deployment: x.rendered.Deployment})
	if err != nil {
		return stepFailed(fmt.Errorf("record that the create of %s has started: %w", x.rendered.Deployment, err))
	}

	return nil
}

// writeRecord puts rec on the disk under name, together with the state
// directory that claim made for it.
func (x *blocRun) writeRecord(name string, rec startedRecord) error {
	err := replaceJSON(x.state, name, rec)

	for _, dir := range []string{filepath.Dir(x.state), x.d.stateHome} {
		if err == nil {
			err = syncDir(dir)
		}
	}

	return err
}

// started reports whether the record says that a create of this deployment has
// not finished. The error says why a record that is there does not count, and
// names no path.
func (x *blocRun) started() (bool, error) {
	return x.recordHeld(startedFile, x.rendered.Deployment)
}

// recordHeld reports whether the record under name is there and names
// deployment. The error says why a record that is there does not count, and
// names no path.
func (x *blocRun) recordHeld(name, deployment string) (bool, error) {
	path := filepath.Join(x.state, name)

	held, err := marker.Held(path)
	if err != nil {
		return false, withoutPath(err)
	}

	if !held {
		return false, nil
	}

	data, err := os.ReadFile(path) //nolint:gosec // the env's own record under ocfp's state home
	if err != nil {
		return false, withoutPath(err)
	}

	var rec startedRecord

	err = json.Unmarshal(data, &rec)
	if err != nil {
		return false, fmt.Errorf("it is not the JSON that create writes: %w", err)
	}

	if rec.Deployment != deployment {
		return false, errOtherDeployment
	}

	return true, nil
}

// withoutPath is the reason in err without the path that a file error names.
func withoutPath(err error) error {
	var at *os.PathError

	switch {
	case errors.Is(err, marker.ErrNotRegular):
		return marker.ErrNotRegular
	case errors.As(err, &at):
		return at.Err
	default:
		return err
	}
}

// removeStarted removes the record, which a missing one leaves as it is.
func (x *blocRun) removeStarted() error {
	err := os.Remove(filepath.Join(x.state, startedFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return stepFailed(fmt.Errorf("remove the record of the create of %s: %w", x.rendered.Deployment, err))
	}

	return nil
}

// noWayForward ends the refusal of a deployment that the host holds no record
// of and that no verb can take over. unread is why a record that is there
// does not count, or nil.
func noWayForward(unread error) string {
	return "ocfp has no complete way forward yet; " + checkFirst(unread)
}

// checkFirst points to the document that says what to check before anything
// is done about a missing record. It names neither the record nor its path,
// because someone would make the file to get past the refusal.
func checkFirst(unread error) string {
	msg := "docs/deployment-records.md in the ocfp-cli repository says what to check first"
	if unread != nil {
		return msg + "; the host's record of an unfinished create does not count, since " + unread.Error()
	}

	return msg
}

// recordMigration says how a host that lost the bloc's vault-migrated marker
// gets it back.
func recordMigration(bloc string) string {
	return "ocfp vault migrate --record-only --bloc " + bloc + " records again that the bloc's secrets had moved into the mgmt vault, when this host has lost its " + vault.MigratedMarkerName + " marker"
}
