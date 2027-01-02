package guests

import (
	"context"
	"fmt"
	"strconv"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// tagCID starts the tag that holds the token of a VM's CID, which tells the
// VM from a later one with the same VMID.
const tagCID = "bosh-cid--"

// Sight is one guest as Proxmox VE has it at this moment.
type Sight struct {
	Guest

	// Token is the token of the VM's CID. It is empty for a VM whose CID is
	// its VMID alone.
	Token string

	// Busy says that Proxmox VE is running a task on the guest.
	Busy bool
}

// Look finds the guest vmid and reads it afresh, for a change that is about
// to be made. The second result says that id proves the guest to be the
// bloc's own, and without that the first says nothing. A part that can't be
// read is an *Error, since nothing may be changed on a guess.
func Look(ctx context.Context, g leftover.Getter, id Identity, vmid int) (Sight, bool, error) {
	rows, err := list(ctx, g)
	if err != nil {
		return Sight{}, false, err
	}

	verdicts := newJudge(id).all(rows, func(r resource) []string {
		if d := readConfig(ctx, g, r); d != nil {
			return d.macs
		}

		return nil
	})

	v := verdicts[vmid]
	if v.kind == "" {
		return Sight{}, false, nil
	}

	var row resource

	for _, r := range rows {
		if r.VMID == vmid {
			row = r
		}
	}

	if err := now(ctx, g, &row); err != nil {
		return Sight{}, false, err
	}

	d := readConfig(ctx, g, row)
	if d == nil || d.digest == "" {
		return Sight{}, false, &Error{Code: CodeReadFailed}
	}

	busy, err := running(ctx, g, vmid)
	if err != nil {
		return Sight{}, false, err
	}

	return Sight{Guest: guestOf(row, v, d), Token: only(splitTags(row.Tags), tagCID), Busy: busy}, true, nil
}

// Now is the state of a guest at this moment, and how many seconds it has
// run for.
func Now(ctx context.Context, g leftover.Getter, node string, vmid int) (string, int64, error) {
	row := resource{VMID: vmid, Node: node}

	if err := now(ctx, g, &row); err != nil {
		return "", 0, err
	}

	var uptime int64
	if row.Uptime != nil {
		uptime = *row.Uptime
	}

	return guestOf(row, verdict{}, nil).State, uptime, nil
}

// now replaces the state, the lock, and the uptime that the cluster's list
// gave for r, because that list is some seconds old.
func now(ctx context.Context, g leftover.Getter, r *resource) error {
	var got struct {
		Status string `json:"status"`
		Lock   string `json:"lock"`
		Uptime *int64 `json:"uptime"`
	}

	if err := get(ctx, g, fmt.Sprintf("/nodes/%s/qemu/%d/status/current", r.Node, r.VMID), nil, &got); err != nil {
		return err
	}

	if got.Status == "" {
		return &Error{Code: CodeAnswerUnreadable}
	}

	r.Status, r.Lock, r.Uptime = got.Status, got.Lock, got.Uptime

	return nil
}

// running reports whether Proxmox VE is running a task on the guest vmid.
func running(ctx context.Context, g leftover.Getter, vmid int) (bool, error) {
	var rows []taskRow

	if err := get(ctx, g, "/cluster/tasks", nil, &rows); err != nil {
		return false, err
	}

	if rows == nil {
		return false, &Error{Code: CodeAnswerUnreadable}
	}

	for _, r := range rows {
		if r.End == 0 && r.ID == strconv.Itoa(vmid) {
			return true, nil
		}
	}

	return false, nil
}
