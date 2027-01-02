package guests

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// Held says why a guest can't go to any other node.
type Held string

// The reasons that hold a guest where it is.
const (
	// HeldHA is a guest that the high availability manager looks after,
	// which would move it back.
	HeldHA Held = "ha-managed"
	// HeldVolume is a guest with a volume on a storage of its node alone.
	HeldVolume Held = "local-volume"
	// HeldDevice is a guest that uses a device of its node.
	HeldDevice Held = "local-device"
	// HeldSnippet is a guest that reads a file on a storage of its node
	// alone when it starts.
	HeldSnippet Held = "local-snippet"
	// HeldState is a guest that neither runs nor is stopped.
	HeldState Held = "state"
	// HeldProtected is a guest that the rules for its kind never move.
	HeldProtected Held = "protected"
)

// Reason says why a guest can't go to one node. It never holds a number,
// since how full a node is says something of the guests of others.
type Reason string

// The reasons that rule out a node.
const (
	ReasonOffline Reason = "offline"
	ReasonNoRoom  Reason = "no-room"
	ReasonStorage Reason = "storage-missing"
	ReasonBridge  Reason = "bridge-missing"
	ReasonCPU     Reason = "other-cpu"
	// ReasonUnread is a node that is online and didn't answer a check.
	ReasonUnread Reason = "unread"
	// ReasonRefused is a node that Proxmox VE itself rules out.
	ReasonRefused Reason = "refused"
)

// Target is another node, and why the guest can't go there. The reason is
// empty when it can.
type Target struct {
	Node   string `json:"node"`
	Reason Reason `json:"reason,omitempty"`
}

// Move is where one guest can go. Targets are the cluster's other nodes in
// the order of their names, and there are none when the guest is held.
type Move struct {
	VMID    int      `json:"vmid"`
	Held    Held     `json:"held,omitempty"`
	Targets []Target `json:"targets"`
}

// reserve is the part of a node's memory that a move leaves free, as one in
// so many.
const reserve = 20

// ReadMove reads where the guest can go. It judges the node only alone, or
// every other node when only is empty. An error is an *Error, and it means
// that nobody knows, so nothing may be moved.
func ReadMove(ctx context.Context, g leftover.Getter, guest Guest, only string) (Move, error) {
	out := Move{VMID: guest.VMID, Targets: []Target{}}

	n, err := needsOf(ctx, g, guest)
	if err != nil {
		return Move{}, err
	}

	if out.Held = n.held; n.held != "" {
		return out, nil
	}

	var rows []nodeRow

	if err := get(ctx, g, "/nodes", nil, &rows); err != nil {
		return Move{}, err
	}

	if len(rows) == 0 || len(rows) > maxNodes {
		return Move{}, &Error{Code: CodeAnswerUnreadable}
	}

	rows = slices.DeleteFunc(rows, func(r nodeRow) bool { return r.Node == guest.Node || only != "" && r.Node != only })

	for _, r := range rows {
		if !nodeName.MatchString(r.Node) {
			return Move{}, &Error{Code: CodeAnswerUnreadable}
		}
	}

	slices.SortFunc(rows, func(a, b nodeRow) int { return cmp.Compare(a.Node, b.Node) })

	out.Targets = make([]Target, len(rows))

	var (
		wg   sync.WaitGroup
		slot = make(chan struct{}, configReads)
	)

	for i, r := range rows {
		slot <- struct{}{}

		wg.Go(func() {
			defer func() { <-slot }()

			out.Targets[i] = Target{Node: r.Node, Reason: n.reason(ctx, g, r, guest)}
		})
	}

	wg.Wait()

	if ctx.Err() != nil {
		return Move{}, &Error{Code: CodeUnreachable}
	}

	return out, nil
}

// needs is what a guest takes of the node that it is on.
type needs struct {
	held Held

	storages, bridges []string

	// cpu is the CPU of the guest's node, when the guest runs on a copy of
	// it. It is empty when any CPU will do.
	cpu string

	// refused are the nodes that Proxmox VE rules out, and why.
	refused map[string]refusal
}

// refusal is why Proxmox VE rules a node out.
type refusal struct {
	Storages []any `json:"unavailable_storages"`
}

// haRow is one guest that the high availability manager looks after.
type haRow struct {
	SID string `json:"sid"`
}

// needsOf reads what the guest takes of its node, and what holds it there.
func needsOf(ctx context.Context, g leftover.Getter, guest Guest) (needs, error) {
	if guest.State != StateRunning && guest.State != StateStopped {
		return needs{held: HeldState}, nil
	}

	var (
		at     = fmt.Sprintf("/nodes/%s/qemu/%d", guest.Node, guest.VMID)
		status struct {
			QMP string `json:"qmpstatus"`
		}
		ha  []haRow
		cfg map[string]any
	)

	for _, r := range []struct {
		path string
		out  any
	}{{at + "/status/current", &status}, {"/cluster/ha/resources", &ha}, {at + "/config", &cfg}} {
		if err := get(ctx, g, r.path, nil, r.out); err != nil {
			return needs{}, err
		}
	}

	if ha == nil || cfg == nil {
		return needs{}, &Error{Code: CodeAnswerUnreadable}
	}

	switch {
	// A guest that is paused counts as one that runs.
	case status.QMP != "" && status.QMP != guest.State:
		return needs{held: HeldState}, nil
	case slices.ContainsFunc(ha, func(r haRow) bool { return r.SID == fmt.Sprintf("vm:%d", guest.VMID) }):
		return needs{held: HeldHA}, nil
	}

	use := usesOf(cfg)
	if use.device {
		return needs{held: HeldDevice}, nil
	}

	shared, err := storages(ctx, g, guest.Node)
	if err != nil {
		return needs{}, err
	}

	for _, s := range []struct {
		names []string
		held  Held
	}{{use.volumes, HeldVolume}, {use.snippets, HeldSnippet}} {
		if slices.ContainsFunc(s.names, func(n string) bool { return !slices.Contains(shared, n) }) {
			return needs{held: s.held}, nil
		}
	}

	out := needs{storages: slices.Concat(use.volumes, use.snippets), bridges: use.bridges}

	err = out.ask(ctx, g, at)
	if err != nil || out.held != "" {
		return out, err
	}

	if use.hostCPU && guest.State == StateRunning {
		out.cpu, err = cpuOf(ctx, g, guest.Node)
	}

	return out, err
}

// ask adds what Proxmox VE itself says of a move of the guest at, which is
// a read. It knows volumes that the guest's config doesn't name, such as
// those of its snapshots.
func (n *needs) ask(ctx context.Context, g leftover.Getter, at string) error {
	var got *struct {
		Disks   []any              `json:"local_disks"`
		Local   []any              `json:"local_resources"`
		Mapped  []any              `json:"mapped-resources"`
		Refused map[string]refusal `json:"not_allowed_nodes"`
	}

	if err := get(ctx, g, at+"/migrate", nil, &got); err != nil {
		return err
	}

	switch {
	case got == nil:
		return &Error{Code: CodeAnswerUnreadable}
	case len(got.Disks) > 0:
		n.held = HeldVolume
	case len(got.Local)+len(got.Mapped) > 0:
		n.held = HeldDevice
	}

	n.refused = got.Refused

	return nil
}

// reason is why the guest can't go to the node r, or empty.
func (n *needs) reason(ctx context.Context, g leftover.Getter, r nodeRow, guest Guest) Reason {
	switch {
	case r.Status != NodeOnline:
		return ReasonOffline
	case !room(r, guest):
		return ReasonNoRoom
	}

	has, err := storages(ctx, g, r.Node)
	if err != nil {
		return ReasonUnread
	}

	why, refused := n.refused[r.Node]

	if len(why.Storages) > 0 || !within(n.storages, has) {
		return ReasonStorage
	}

	has, err = bridges(ctx, g, r.Node)
	if err != nil {
		return ReasonUnread
	}

	if !within(n.bridges, has) {
		return ReasonBridge
	}

	if n.cpu != "" {
		cpu, err := cpuOf(ctx, g, r.Node)
		if err != nil {
			return ReasonUnread
		}

		if cpu != n.cpu {
			return ReasonCPU
		}
	}

	if refused {
		return ReasonRefused
	}

	return ""
}

// within reports whether has holds each of names.
func within(names, has []string) bool {
	return !slices.ContainsFunc(names, func(n string) bool { return !slices.Contains(has, n) })
}

// room reports whether the node has room for the guest. A figure that is
// not known leaves none.
func room(r nodeRow, g Guest) bool {
	if r.MaxCPU == nil || r.Mem == nil || r.MaxMem == nil || g.CPUs == nil || g.Memory == nil || *r.Mem < 0 {
		return false
	}

	return *g.CPUs <= *r.MaxCPU && *g.Memory <= *r.MaxMem-*r.Mem-*r.MaxMem/reserve
}

// storages are the storages of node that other nodes share with it and that
// work at the moment.
func storages(ctx context.Context, g leftover.Getter, node string) ([]string, error) {
	var rows []struct {
		Storage string `json:"storage"`
		Shared  any    `json:"shared"`
		Active  any    `json:"active"`
		Enabled any    `json:"enabled"`
	}

	if err := get(ctx, g, "/nodes/"+node+"/storage", nil, &rows); err != nil {
		return nil, err
	}

	var out []string

	for _, r := range rows {
		if yes(r.Shared) && yes(r.Active) && yes(r.Enabled) {
			out = append(out, r.Storage)
		}
	}

	return out, nil
}

// bridges are the bridges of node that a guest can be on.
func bridges(ctx context.Context, g leftover.Getter, node string) ([]string, error) {
	var rows []struct {
		Name string `json:"iface"`
	}

	if err := get(ctx, g, "/nodes/"+node+"/network", map[string]any{"type": "any_bridge"}, &rows); err != nil {
		return nil, err
	}

	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}

	return out, nil
}

// cpuOf is the model and the flags of a node's CPU, as one text. A node that
// doesn't give both is an error, since nobody can compare it.
func cpuOf(ctx context.Context, g leftover.Getter, node string) (string, error) {
	var got struct {
		CPU struct {
			Model string `json:"model"`
			Flags string `json:"flags"`
		} `json:"cpuinfo"`
	}

	if err := get(ctx, g, "/nodes/"+node+"/status", nil, &got); err != nil {
		return "", err
	}

	if got.CPU.Model == "" || got.CPU.Flags == "" {
		return "", &Error{Code: CodeAnswerUnreadable}
	}

	return got.CPU.Model + "\n" + got.CPU.Flags, nil
}

// yes reads a flag, which Proxmox VE gives as a number, a text, or a truth
// value.
func yes(v any) bool {
	s := fmt.Sprint(v)

	return s == "1" || s == "true"
}

// uses is what the config of a guest names of its node.
type uses struct {
	volumes, snippets, bridges []string

	// device says that the guest uses a device of the node, and hostCPU that
	// it sees the node's own CPU.
	device, hostCPU bool
}

var (
	// deviceKey matches the config keys of a VM that can name a device of
	// its node.
	deviceKey = regexp.MustCompile(`^(hostpci|usb|parallel|serial|virtiofs)[0-9]{1,3}$`)
	// virtual matches the values of those keys that name none.
	virtual = regexp.MustCompile(`^((host=)?spice(,.*)?|socket)$`)
	// nodeCPU matches the CPU types that copy the CPU of the node. A type
	// that somebody defined can be made from the node's own.
	nodeCPU = regexp.MustCompile(`^(host|max|custom-.*)$`)
)

// usesOf reads the config cfg. Whatever it can't place counts as a device,
// so that the guest stays where it is.
func usesOf(cfg map[string]any) uses {
	var out uses

	for key, v := range cfg {
		value := fmt.Sprint(v)

		switch {
		case slotName.MatchString(key), key == "vmstate":
			out.volume(value)
		case deviceKey.MatchString(key):
			out.device = out.device || !virtual.MatchString(value)
		case netName.MatchString(key):
			if b := option(value, "bridge"); b != "" {
				out.bridges = append(out.bridges, b)
			}
		case key == "args":
			// A path in them is a file or a device of the node.
			out.device = out.device || strings.Contains(value, "/")
		case key == "cicustom", key == "hookscript":
			out.snippet(value)
		case key == "cpu":
			first, _, _ := strings.Cut(value, ",")
			out.hostCPU = nodeCPU.MatchString(cmp.Or(option(value, "cputype"), first))
		}
	}

	return out
}

// volume adds the volume that the value of a drive names.
func (u *uses) volume(value string) {
	first, _, _ := strings.Cut(value, ",")
	first = strings.TrimPrefix(first, "file=")

	if first == "none" {
		return
	}

	storage, _, ok := strings.Cut(first, ":")
	if !ok || !word.MatchString(storage) {
		u.device = true

		return
	}

	u.volumes = append(u.volumes, storage)
}

// snippet adds the files that value names, each as a volume of its own or
// after the word that says what it is for.
func (u *uses) snippet(value string) {
	for f := range strings.SplitSeq(value, ",") {
		if _, file, ok := strings.Cut(f, "="); ok {
			f = file
		}

		storage, _, ok := strings.Cut(f, ":")
		if !ok || !word.MatchString(storage) {
			u.device = true

			continue
		}

		u.snippets = append(u.snippets, storage)
	}
}

// option is what name is set to in a config value such as
// virtio=BC:24:11:00:00:01,bridge=vmbr0, or empty.
func option(value, name string) string {
	for f := range strings.SplitSeq(value, ",") {
		if v, ok := strings.CutPrefix(f, name+"="); ok {
			return v
		}
	}

	return ""
}

// At reports whether the guest vmid is on node as a move leaves it, which
// is in the state it had and with no lock. An error is an *Error, and a
// node that doesn't have the guest gives one too.
func At(ctx context.Context, g leftover.Getter, node string, vmid int, state string) (bool, error) {
	row := resource{VMID: vmid, Node: node}

	if err := now(ctx, g, &row); err != nil {
		return false, err
	}

	return row.Lock == "" && row.Status == state, nil
}

// IsNode reports whether s is a name that a node can have.
func IsNode(s string) bool { return nodeName.MatchString(s) }
