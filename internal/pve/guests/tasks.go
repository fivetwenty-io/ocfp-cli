package guests

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// The outcomes of a task. A task without an end is running.
const (
	outcomeOK       = "ok"
	outcomeWarnings = "warnings"
	outcomeFailed   = "failed"
)

// The types of the tasks that remove a VM, and that make one from a backup.
const (
	taskDestroy = "qmdestroy"
	taskRestore = "qmrestore"
)

// taskIDLen is how many characters an answer's task ID has.
const taskIDLen = 16

// madeSlack is how many seconds before the time in a guest's config the
// task that made it can have started.
const madeSlack = 10

// taskTypes are the types of task that an answer names. Any other is other.
var taskTypes = []string{
	"hamigrate", "hashutdown", "hastart", "hastop", "qmclone", "qmconfig", "qmcreate", "qmdelsnapshot",
	taskDestroy, "qmigrate", "qmmove", "qmpause", "qmreboot", "qmreset", taskRestore, "qmresume", "qmrollback",
	"qmshutdown", "qmsnapshot", "qmstart", "qmstop", "qmsuspend", "qmtemplate", "resize", "vncproxy", "vzdump",
}

// Task is one thing that Proxmox VE did, or is doing, to a guest of the
// bloc.
type Task struct {
	// ID tells the task from others. It is not the UPID of Proxmox VE, which
	// holds the name of a user.
	ID   string `json:"id"`
	VMID int    `json:"vmid"`
	Node string `json:"node"`
	Type string `json:"type"`

	StartedAt string `json:"startedAt"`
	EndedAt   string `json:"endedAt,omitempty"`

	// Outcome is running, ok, warnings, or failed. Proxmox VE says more of a
	// task that failed, in words that can name anything, so an answer leaves
	// them out.
	Outcome string `json:"outcome"`

	// ByBloc says that the task ran with the bloc's own token.
	ByBloc bool `json:"byBloc"`
}

// taskRow is one task in the cluster's list.
type taskRow struct {
	UPID    string `json:"upid"`
	Node    string `json:"node"`
	User    string `json:"user"`
	TokenID string `json:"tokenid"`
	Type    string `json:"type"`
	ID      string `json:"id"`
	Start   int64  `json:"starttime"`
	End     int64  `json:"endtime"`
	Status  string `json:"status"`
}

func (r taskRow) outcome() string {
	switch {
	case r.End == 0:
		return StateRunning
	case r.Status == "OK":
		return outcomeOK
	case strings.HasPrefix(r.Status, "WARNINGS"):
		return outcomeWarnings
	default:
		return outcomeFailed
	}
}

// tasks is the recent tasks of the guests in since, newest first. since is
// the time from which each guest's tasks are its own. The second result says
// that the token may see every task, and the third that the list was cut.
// The tasks are nil when they can't be read.
func tasks(ctx context.Context, g leftover.Getter, since map[int]int64, user string) ([]Task, bool, bool) {
	var rows []taskRow

	if err := get(ctx, g, "/cluster/tasks", nil, &rows); err != nil || rows == nil {
		return nil, false, false
	}

	since = firstSeconds(rows, since)
	out := []Task{}

	for _, r := range rows {
		vmid, err := strconv.Atoi(r.ID)
		if err != nil || !nodeName.MatchString(r.Node) {
			continue
		}

		if first, ok := since[vmid]; ok && r.Start >= first {
			out = append(out, r.task(vmid, user))
		}
	}

	slices.SortStableFunc(out, func(a, b Task) int {
		return cmp.Or(cmp.Compare(b.StartedAt, a.StartedAt), cmp.Compare(a.ID, b.ID))
	})

	if len(out) > maxTasks {
		return out[:maxTasks], seesEveryTask(ctx, g), true
	}

	return out, seesEveryTask(ctx, g), false
}

// madeTimes is when each guest was made, apart from a guest for which
// nothing says so.
//
// A VM that BOSH makes is a clone of a template. A clone whose config gives
// the same time as a template gives that template's, so it says nothing of
// the clone.
func madeTimes(configs map[int]*detail, guests []Guest) map[int]int64 {
	ofTemplates := map[int64]bool{}

	for _, g := range guests {
		if d := configs[g.VMID]; d != nil && g.Kind == KindStemcell {
			ofTemplates[d.made] = true
		}
	}

	out := map[int]int64{}

	for _, g := range guests {
		d := configs[g.VMID]
		if d == nil || d.made == 0 || (g.Kind != KindStemcell && ofTemplates[d.made]) {
			continue
		}

		out[g.VMID] = d.made - madeSlack
	}

	return out
}

// firstSeconds is the time from which the tasks of each guest in made are
// its own. Proxmox VE gives a VMID again once its guest is gone, so an
// earlier task was done to another guest, perhaps another bloc's. A restore
// starts the guest too, since the config it brings back can be older.
func firstSeconds(rows []taskRow, made map[int]int64) map[int]int64 {
	out := maps.Clone(made)

	for _, r := range rows {
		// A destroy that failed left the guest that is there now.
		if r.outcome() != outcomeOK && r.outcome() != outcomeWarnings {
			continue
		}

		from := int64(0)

		switch r.Type {
		case taskDestroy:
			from = r.End
		case taskRestore:
			from = r.Start
		}

		if vmid, err := strconv.Atoi(r.ID); err == nil {
			if first, ok := out[vmid]; ok {
				out[vmid] = max(first, from)
			}
		}
	}

	return out
}

// by is the name of the token or the user that the task ran as.
func (r taskRow) by() string {
	if r.TokenID != "" {
		return r.User + "!" + r.TokenID
	}

	return r.User
}

func (r taskRow) task(vmid int, user string) Task {
	sum := sha256.Sum256([]byte(r.UPID))

	t := Task{
		ID: hex.EncodeToString(sum[:])[:taskIDLen], VMID: vmid, Node: r.Node, Type: other,
		StartedAt: stamp(r.Start), Outcome: r.outcome(), ByBloc: user != "" && r.by() == user,
	}

	if slices.Contains(taskTypes, r.Type) {
		t.Type = r.Type
	}

	if r.End != 0 {
		t.EndedAt = stamp(r.End)
	}

	return t
}

func stamp(seconds int64) string { return time.Unix(seconds, 0).UTC().Format(time.RFC3339) }

// seesEveryTask reports whether the token may see the tasks of every user.
func seesEveryTask(ctx context.Context, g leftover.Getter) bool {
	var held map[string]map[string]any

	if err := get(ctx, g, "/access/permissions", map[string]any{"path": "/"}, &held); err != nil {
		return false
	}

	_, ok := held["/"]["Sys.Audit"]

	return ok
}
