package jobexec

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestpower"
)

// pvePowerRecord is a request that a run sent, or was about to send, and
// whose end it has not seen. UPID is empty until Proxmox VE has taken the
// request. It holds the name of a user, so the record never leaves this
// host.
type pvePowerRecord struct {
	Action guestpower.Action `json:"action"`
	UPID   string            `json:"upid"`
	Asked  time.Time         `json:"asked"`

	// Target is the node that a move goes to.
	Target string `json:"target,omitempty"`

	// Storage is where a backup goes to.
	Storage string `json:"storage,omitempty"`
}

func (x *pvePowerRun) recordPath() string {
	return filepath.Join(pvePowerPath(x.s.locks.stateHome, x.bloc), fmt.Sprintf("%d.json", x.vmid))
}

// record writes the run's request down. The file is whole or is not there,
// so a run that dies while it writes leaves the record before it.
func (x *pvePowerRun) record() error {
	b, err := json.Marshal(pvePowerRecord{Action: x.s.action, UPID: x.upid, Asked: x.asked, Target: x.s.target, Storage: x.s.storage})
	if err != nil {
		return fmt.Errorf("encode the record: %w", err)
	}

	path := x.recordPath()

	err = os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return fmt.Errorf("make the directory of the record: %w", err)
	}

	f, err := os.CreateTemp(filepath.Dir(path), ".record-*")
	if err != nil {
		return fmt.Errorf("make the record: %w", err)
	}
	defer os.Remove(f.Name()) //nolint:errcheck // it is gone once it is renamed

	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}

	cerr := f.Close()
	if err == nil {
		err = cerr
	}

	if err == nil {
		err = os.Rename(f.Name(), path)
	}

	if err != nil {
		return fmt.Errorf("write the record: %w", err)
	}

	return nil
}

// forget removes the record of a request whose end is known.
func (x *pvePowerRun) forget() { _ = os.Remove(x.recordPath()) }

// earlier looks for a request that an earlier run sent and did not see the
// end of. It reports true when Proxmox VE is still at work on the same
// action, and for a move or a backup to the same place. The run then follows
// that work and sends nothing. Otherwise the guest's present state says what
// there is to do.
func (x *pvePowerRun) earlier(ctx context.Context) (bool, error) {
	b, err := os.ReadFile(x.recordPath())
	if err != nil {
		return false, nil //nolint:nilerr // most runs follow none that died
	}

	var (
		r   pvePowerRecord
		end guestpower.Ended
	)

	if json.Unmarshal(b, &r) == nil && r.UPID != "" {
		end, err = guestpower.Status(ctx, x.pve, r.UPID)
		if err == nil && end == guestpower.Running && r.Action == x.s.action && r.Target == x.s.target && r.Storage == x.s.storage {
			x.upid, x.asked = r.UPID, r.Asked

			return true, nil
		}
	}

	// A record stays for as long as it can still lead to work that goes on.
	if err == nil && end != guestpower.Running {
		x.forget()
	}

	return false, x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: pvePowerStepCheck, Message: fmt.Sprintf("an earlier run asked for a change of VM %d and did not see how it ended, so this run goes by how the VM is now", x.vmid)}) //nolint:exhaustruct // a warning
}
