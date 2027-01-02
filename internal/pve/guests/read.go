package guests

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// The bounds of an answer. A cluster with more gives a shorter list that
// says it was cut.
const (
	maxGuests = 2000
	maxTasks  = 200
	maxTags   = 32
	maxDrives = 64
)

// seenLen is how many characters a guest's Seen has.
const seenLen = 32

// configReads is how many guests' configs are read at a time.
const configReads = 8

// The states of a guest.
const (
	StateRunning = "running"
	StateStopped = "stopped"
	stateUnknown = "unknown"
)

// other stands for a word of Proxmox VE's that this package does not know.
const other = "other"

// Result is the guests of one bloc and what Proxmox VE did to them lately.
type Result struct {
	ReadAt string `json:"readAt"`
	Bloc   string `json:"bloc"`

	// Guests are in the order of their VMIDs.
	Guests []Guest `json:"guests"`

	// Tasks are newest first. They are null when they could not be read.
	Tasks []Task `json:"tasks"`

	// Unclear counts the guests that bear the bloc's marks and that nothing
	// proves to be the bloc's.
	Unclear int `json:"unclear"`

	// DirectorsUnread names the bloc's directors whose guests could not be
	// told from others. The list may lack their guests.
	DirectorsUnread []string `json:"directorsUnread"`

	// EveryGuest and EveryTask say that the token may see each guest of the
	// cluster, and each task. Without them the lists may lack some.
	EveryGuest bool `json:"everyGuest"`
	EveryTask  bool `json:"everyTask"`

	// Truncated says that a list reached its bound.
	Truncated bool `json:"truncated"`
}

// Guest is one guest of the bloc. What Proxmox VE did not say is null, so
// that nobody takes it for a zero.
type Guest struct {
	VMID  int    `json:"vmid"`
	Name  string `json:"name"`
	Node  string `json:"node"`
	State string `json:"state"`

	Kind       Kind   `json:"kind"`
	Director   string `json:"director,omitempty"`
	Deployment string `json:"deployment,omitempty"`
	Group      string `json:"group,omitempty"`
	Index      string `json:"index,omitempty"`

	// CPUPercent is how much of its own CPUs the guest uses. It, MemoryUsed,
	// and UptimeSeconds are given only for a guest that runs.
	CPUs          *float64 `json:"cpus"`
	CPUPercent    *float64 `json:"cpuPercent"`
	Memory        *int64   `json:"memory"`
	MemoryUsed    *int64   `json:"memoryUsed"`
	UptimeSeconds *int64   `json:"uptimeSeconds"`

	// Lock is what Proxmox VE keeps the guest locked for.
	Lock string   `json:"lock,omitempty"`
	Tags []string `json:"tags"`

	// Disks are null when the guest's config could not be read.
	Disks []Disk `json:"disks"`

	// Seen stands for the guest as this read found it. A change is asked for
	// with it, and is refused once the guest is another. It is empty when
	// the guest's config could not be read.
	Seen string `json:"seen"`

	// TasksKnown says that the guest's tasks can be told from those of an
	// earlier guest with its VMID. Without it the tasks are left out.
	TasksKnown bool `json:"tasksKnown"`
}

// Disk is one disk of a guest, and its size in bytes.
type Disk struct {
	Slot    string `json:"slot"`
	Storage string `json:"storage"`
	Size    *int64 `json:"size"`
}

var (
	// nodeName matches a node's name, which goes into the path of a read.
	nodeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,62}$`)
	// word matches the names and the tags that an answer repeats.
	word = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]{0,127}$`)
	// slotName matches the config keys of a VM that hold a disk.
	slotName = regexp.MustCompile(`^(scsi|virtio|sata|ide|efidisk|tpmstate|unused)([0-9]{1,3})$`)
	diskSize = regexp.MustCompile(`^([0-9]{1,15})([KMGT]?)$`)
	netName  = regexp.MustCompile(`^net[0-9]{1,2}$`)
	madeAt   = regexp.MustCompile(`(?:^|,)ctime=([0-9]{1,12})(?:,|$)`)
)

// locks are the reasons for which Proxmox VE locks a VM.
var locks = []string{"backup", "clone", "create", "migrate", "rollback", "snapshot", "snapshot-delete", "suspended", "suspending"}

// detail is what the config of one guest says. Every other key is left
// unread, since a config can hold a password.
type detail struct {
	disks []Disk
	macs  []string
	made  int64 // when the guest was made, or 0

	// digest is Proxmox VE's own digest of the config.
	digest string
}

// Read reads the guests that id marks as the bloc's own. user is the name
// of the token that the bloc uses, such as ocfp@pve!cpi, which tells the
// bloc's own tasks from those of others. An error is an *Error.
func Read(ctx context.Context, g leftover.Getter, id Identity, user string, now time.Time) (Result, error) {
	rows, err := list(ctx, g)
	if err != nil {
		return Result{}, err
	}

	out := Result{
		ReadAt: now.UTC().Format(time.RFC3339), Bloc: id.Bloc, Guests: []Guest{},
		DirectorsUnread: append([]string{}, id.Unread...), EveryGuest: seesEveryGuest(ctx, g),
	}

	configs := map[int]*detail{}
	verdicts := newJudge(id).all(rows, func(r resource) []string {
		configs[r.VMID] = readConfig(ctx, g, r)
		if configs[r.VMID] == nil {
			return nil
		}

		return configs[r.VMID].macs
	})

	var own []resource

	for _, r := range rows {
		switch v := verdicts[r.VMID]; {
		case v.unclear:
			out.Unclear++
		case v.kind != "":
			own = append(own, r)
		}
	}

	slices.SortFunc(own, func(a, b resource) int { return cmp.Compare(a.VMID, b.VMID) })

	if len(own) > maxGuests {
		own, out.Truncated = own[:maxGuests], true
	}

	readConfigs(ctx, g, own, configs)

	if ctx.Err() != nil {
		return Result{}, &Error{Code: CodeUnreachable}
	}

	for _, r := range own {
		out.Guests = append(out.Guests, guestOf(r, verdicts[r.VMID], configs[r.VMID]))
	}

	since := madeTimes(configs, out.Guests)
	for i, guest := range out.Guests {
		_, out.Guests[i].TasksKnown = since[guest.VMID]
	}

	var cut bool

	out.Tasks, out.EveryTask, cut = tasks(ctx, g, since, user)
	out.Truncated = out.Truncated || cut

	return out, nil
}

// list is every guest of the cluster that the token may see.
func list(ctx context.Context, g leftover.Getter) ([]resource, error) {
	// Proxmox VE gives a number as a text in some of its answers.
	var rows []struct {
		resource

		VMID json.Number `json:"vmid"`
	}

	if err := get(ctx, g, "/cluster/resources", map[string]any{"type": "vm"}, &rows); err != nil {
		return nil, err
	}

	if rows == nil {
		return nil, &Error{Code: CodeAnswerUnreadable}
	}

	out := make([]resource, 0, len(rows))

	for _, r := range rows {
		vmid, err := r.VMID.Int64()
		if err != nil || vmid < 1 || vmid > math.MaxInt32 || !nodeName.MatchString(r.Node) {
			return nil, &Error{Code: CodeAnswerUnreadable}
		}

		r.resource.VMID = int(vmid)
		out = append(out, r.resource)
	}

	return out, nil
}

// get reads path into out.
func get(ctx context.Context, g leftover.Getter, path string, params map[string]any, out any) error {
	data, err := g.GetCtx(ctx, path, params)
	if err != nil {
		return coded(err)
	}

	raw, err := json.Marshal(data)
	if err != nil {
		return &Error{Code: CodeAnswerUnreadable}
	}

	if err := json.Unmarshal(raw, out); err != nil {
		return &Error{Code: CodeAnswerUnreadable}
	}

	return nil
}

// seesEveryGuest reports whether the token may see every guest. A read that
// fails is no proof that it may.
func seesEveryGuest(ctx context.Context, g leftover.Getter) bool {
	all, err := leftover.SeesEveryVM(ctx, g)

	return err == nil && all
}

// readConfigs adds the config of each of rows to configs, apart from those
// it has already. A config that can't be read is nil.
func readConfigs(ctx context.Context, g leftover.Getter, rows []resource, configs map[int]*detail) {
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		slot = make(chan struct{}, configReads)
	)

	for _, r := range rows {
		mu.Lock()
		_, done := configs[r.VMID]
		mu.Unlock()

		if done {
			continue
		}

		slot <- struct{}{}

		wg.Go(func() {
			defer func() { <-slot }()

			d := readConfig(ctx, g, r)

			mu.Lock()
			defer mu.Unlock()

			configs[r.VMID] = d
		})
	}

	wg.Wait()
}

// readConfig reads the config of one guest, and is nil when it can't.
func readConfig(ctx context.Context, g leftover.Getter, r resource) *detail {
	var cfg map[string]any

	err := get(ctx, g, fmt.Sprintf("/nodes/%s/qemu/%d/config", r.Node, r.VMID), nil, &cfg)
	if err != nil || cfg == nil {
		return nil
	}

	d := &detail{disks: []Disk{}}

	for key, v := range cfg {
		value, ok := v.(string)
		if !ok {
			continue
		}

		switch {
		case key == "digest":
			d.digest = value
		case key == "meta":
			d.made = ctime(value)
		case netName.MatchString(key):
			d.macs = append(d.macs, mac(value))
		case slotName.MatchString(key):
			if disk, ok := diskOf(key, value); ok {
				d.disks = append(d.disks, disk)
			}
		}
	}

	slices.SortFunc(d.disks, func(a, b Disk) int { return compareSlots(a.Slot, b.Slot) })

	if len(d.disks) > maxDrives {
		d.disks = d.disks[:maxDrives]
	}

	return d
}

// ctime is when the guest with the config value meta was made.
func ctime(meta string) int64 {
	m := madeAt.FindStringSubmatch(meta)
	if m == nil {
		return 0
	}

	n, _ := json.Number(m[1]).Int64()

	return n
}

// mac is the address in a config value such as virtio=BC:24:11:00:00:01,
// followed by options.
func mac(value string) string {
	card, _, _ := strings.Cut(value, ",")
	_, addr, _ := strings.Cut(card, "=")

	return addr
}

// diskOf is the disk that a config value names. A CD-ROM drive, which also
// holds the cloud-init data, is none.
func diskOf(slot, value string) (Disk, bool) {
	fields := strings.Split(value, ",")
	if slices.Contains(fields, "media=cdrom") {
		return Disk{}, false
	}

	volume := strings.TrimPrefix(fields[0], "file=")

	storage, _, ok := strings.Cut(volume, ":")
	if !ok || !word.MatchString(storage) {
		return Disk{}, false
	}

	d := Disk{Slot: slot, Storage: storage}

	for _, f := range fields[1:] {
		if size, ok := strings.CutPrefix(f, "size="); ok {
			d.Size = bytesOf(size)
		}
	}

	return d, true
}

// bytesOf is a size such as 32G in bytes, or nil when it is none.
func bytesOf(s string) *int64 {
	m := diskSize.FindStringSubmatch(s)
	if m == nil {
		return nil
	}

	n, err := json.Number(m[1]).Int64()
	shift := 10 * strings.Index(" KMGT", cmp.Or(m[2], " "))

	if err != nil || n > math.MaxInt64>>shift {
		return nil
	}

	n <<= shift

	return &n
}

// compareSlots orders scsi2 before scsi10.
func compareSlots(a, b string) int {
	x, y := slotName.FindStringSubmatch(a), slotName.FindStringSubmatch(b)

	return cmp.Or(cmp.Compare(x[1], y[1]), cmp.Compare(len(x[2]), len(y[2])), cmp.Compare(x[2], y[2]))
}

// guestOf is the guest r, whose config is d or could not be read.
func guestOf(r resource, v verdict, d *detail) Guest {
	out := Guest{
		VMID: r.VMID, Name: shown(r.Name), Node: r.Node, State: stateUnknown,
		Kind: v.kind, Director: v.director,
		CPUs: r.MaxCPU, Memory: r.MaxMem,
		Tags: []string{},
	}

	switch r.Status {
	case StateRunning:
		out.State = StateRunning
		out.MemoryUsed, out.UptimeSeconds = r.Mem, r.Uptime

		if r.CPU != nil {
			percent := math.Round(*r.CPU*1000) / 10
			out.CPUPercent = &percent
		}
	case StateStopped:
		out.State = StateStopped
	}

	if r.Lock != "" {
		out.Lock = other
		if slices.Contains(locks, r.Lock) {
			out.Lock = r.Lock
		}
	}

	tags := splitTags(r.Tags)
	for _, t := range tags {
		if len(out.Tags) < maxTags && word.MatchString(t) {
			out.Tags = append(out.Tags, t)
		}
	}

	if v.kind == KindBosh || v.kind == KindDirector {
		out.Deployment, out.Group, out.Index = only(tags, tagDeployment), only(tags, "instance-group--"), only(tags, "index--")
	}

	if d != nil {
		out.Disks = d.disks
		out.Seen = seen(out, d.digest)
	}

	return out
}

// seen stands for the guest g, whose config has the given digest. It covers
// what a person decides by, and leaves out what changes all the time, such
// as how much memory is in use.
func seen(g Guest, digest string) string {
	if digest == "" {
		return ""
	}

	sum := sha256.Sum256(fmt.Appendf(nil, "%d\n%s\n%s\n%s\n%s\n%s\n%s", g.VMID, g.Node, g.State, g.Lock, g.Kind, g.Director, digest))

	return hex.EncodeToString(sum[:])[:seenLen]
}

// only is the value of the one tag that starts with prefix, or empty when
// the guest has none or several.
func only(tags []string, prefix string) string {
	if v := values(tags, prefix); len(v) == 1 {
		return shown(v[0])
	}

	return ""
}

// shown is s when it is a name that a screen can show, and empty otherwise.
func shown(s string) string {
	if IsName(s) {
		return s
	}

	return ""
}

// IsName reports whether s is a name that a Guest can have here. Proxmox VE
// may hold a name that isn't one, and the Guest then has none.
func IsName(s string) bool { return word.MatchString(s) }
