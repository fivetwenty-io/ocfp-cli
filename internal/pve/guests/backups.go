package guests

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// Encrypted says whether backups are encrypted, as far as Proxmox VE tells.
type Encrypted string

// What is known of the encryption.
const (
	EncryptedYes     Encrypted = "yes"
	EncryptedNo      Encrypted = "no"
	EncryptedUnknown Encrypted = "unknown"
)

// StorageReason says why a storage may not take a backup. It never holds a
// number, since how full a storage is says something of others.
type StorageReason string

// The reasons that rule out a storage.
const (
	StorageInactive          StorageReason = "inactive"
	StorageNotEncrypted      StorageReason = "not-encrypted"
	StorageEncryptionUnknown StorageReason = "encryption-unknown"
	StorageNoRoom            StorageReason = "no-room"
)

// backupGood is the outcome of a backup that ended well and that a storage
// lists. The other outcomes are those of a task, and stateUnknown.
const backupGood = "good"

const (
	taskBackup = "vzdump"
	lockBackup = "backup"
	typePBS    = "pbs"
)

// freePart is the part of a storage that a backup leaves free, as one in so
// many.
const freePart = 10

// maxPlaces is the most storages of all nodes that are searched for backups.
const maxPlaces = 256

// Backups is what is known of the backups of one guest.
type Backups struct {
	VMID int `json:"vmid"`

	// Running is the backup that goes on now, or null.
	Running *BackupRun `json:"running"`

	// Asked is the last backup that the bloc's own token asked for, or null
	// when nothing shows one.
	Asked *BackupAsked `json:"asked"`

	// Last is the newest backup that somebody made of this guest. When it is
	// null, the guest was never backed up only if EveryBackup is true.
	Last *Backup `json:"last"`

	// Kept are the backups with ocfp's own note, newest first, even those of
	// an earlier guest with this VMID. They are null when they could not be
	// counted.
	Kept []Backup `json:"kept"`

	// EveryBackup says that each storage answered, and that the token may
	// see each backup of the guest.
	EveryBackup bool `json:"everyBackup"`

	// LeftOut are the slots of the disks that no backup holds.
	LeftOut []string `json:"leftOut"`

	// Storages are those of the guest's node that take backups. They are null
	// when they could not be read.
	Storages []BackupStorage `json:"storages"`
}

// BackupRun is a backup that goes on. StartedAt is null when no task says
// when it began.
type BackupRun struct {
	StartedAt *string `json:"startedAt"`
}

// BackupAsked is how a backup went that was asked for. The outcome is
// running, good, warnings, failed, or unknown.
type BackupAsked struct {
	StartedAt string `json:"startedAt"`
	EndedAt   string `json:"endedAt,omitempty"`
	Outcome   string `json:"outcome"`
}

// Backup is one backup on a storage.
type Backup struct {
	At      string `json:"at"`
	Storage string `json:"storage"`
	Size    *int64 `json:"size"`

	// Ours says that the backup has ocfp's own note for the bloc.
	Ours      bool      `json:"ours"`
	Encrypted Encrypted `json:"encrypted"`

	// Verified is ok or failed once a Proxmox Backup Server has checked the
	// backup.
	Verified string `json:"verified,omitempty"`
}

// BackupStorage is a storage that takes backups, and why it may not take
// one of this guest. The reason is empty when it may.
type BackupStorage struct {
	Name      string        `json:"name"`
	Encrypted Encrypted     `json:"encrypted"`
	OneNode   bool          `json:"oneNode"`
	Reason    StorageReason `json:"reason,omitempty"`
}

// backupMark matches the mark of one request.
const backupMark = "[0-9a-f]{16}"

// BackupNote is the note of a backup that ocfp asks for. The mark tells one
// request from another, and is 16 hexadecimal digits.
func BackupNote(bloc, mark string) string { return "ocfp backup of bloc " + bloc + ", request " + mark }

// backupRow is one backup in a storage's list.
type backupRow struct {
	VMID     json.Number `json:"vmid"`
	Time     int64       `json:"ctime"`
	Notes    string      `json:"notes"`
	Size     *int64      `json:"size"`
	Approx   *int64      `json:"approximate-size"`
	Mark     any         `json:"encrypted"`
	Verified struct {
		State string `json:"state"`
	} `json:"verification"`
}

// listed is a backup of the guest and when it was made, or 0.
type listed struct {
	Backup

	at int64
}

// whole reports whether the backup has a size, so that it can be one.
func (l listed) whole() bool { return l.Size != nil && *l.Size > 0 }

// ReadBackups reads what is known of the backups of the guest, and which
// storages may take another. user is the name of the bloc's token. What
// can't be read is null in the answer. An error is an *Error, and it means
// that the guest itself could not be read.
func ReadBackups(ctx context.Context, g leftover.Getter, bloc, user string, guest Guest) (Backups, error) {
	row := resource{VMID: guest.VMID, Node: guest.Node}
	if err := now(ctx, g, &row); err != nil {
		return Backups{}, err
	}

	var cfg map[string]any

	if err := get(ctx, g, fmt.Sprintf("/nodes/%s/qemu/%d/config", guest.Node, guest.VMID), nil, &cfg); err != nil {
		return Backups{}, err
	}

	if cfg == nil {
		return Backups{}, &Error{Code: CodeAnswerUnreadable}
	}

	leftOut, need := backedDisks(cfg)
	stores, every := readStores(ctx, g, guest.Node)
	found, all := findBackups(ctx, g, stores, guest, regexp.MustCompile("^"+regexp.QuoteMeta(BackupNote(bloc, ""))+backupMark+"$"))
	out := Backups{VMID: guest.VMID, LeftOut: leftOut, Storages: judged(ctx, g, guest.Node, stores, need)}

	if every && all && seesEveryBackup(ctx, g, guest.VMID) {
		out.EveryBackup, out.Kept = true, []Backup{}

		for _, b := range found {
			if b.Ours {
				out.Kept = append(out.Kept, b.Backup)
			}
		}
	}

	rows := backupTasks(ctx, g, guest)

	since, dated := int64(0), false
	if meta, _ := cfg["meta"].(string); guest.TasksKnown && ctime(meta) != 0 {
		since, dated = firstSeconds(rows, map[int]int64{guest.VMID: ctime(meta) - madeSlack})[guest.VMID], true
	}

	out.Running = runningBackup(rows, row.Lock, since)

	// A backup without a time or a size may be one of this guest.
	out.EveryBackup = out.EveryBackup && dated && !slices.ContainsFunc(found, func(b listed) bool { return b.at == 0 || !b.whole() })

	if dated {
		found = slices.DeleteFunc(found, func(b listed) bool { return b.at < since })
		out.Asked = askedBackup(rows, found, user, since)

		if i := slices.IndexFunc(found, listed.whole); i >= 0 {
			out.Last = &found[i].Backup
		}
	}

	if ctx.Err() != nil {
		return Backups{}, &Error{Code: CodeUnreachable}
	}

	return out, nil
}

// backedDisks are the slots of the disks that the config cfg leaves out of
// backups, and the full size of all disks, which is nil when nobody knows.
func backedDisks(cfg map[string]any) ([]string, *int64) {
	out, need, known := []string{}, int64(0), true

	for key, v := range cfg {
		value := fmt.Sprint(v)

		// A disk that isn't attached is in no backup, and a CD-ROM drive
		// holds nothing of the guest's.
		if !slotName.MatchString(key) || strings.HasPrefix(key, "unused") || option(value, "media") == "cdrom" {
			continue
		}

		if on := option(value, "backup"); on != "" && !slices.Contains([]string{"1", "yes", "on", "true"}, on) {
			out = append(out, key)
		}

		disk, ok := diskOf(key, value)
		if !ok || disk.Size == nil || need+*disk.Size < need {
			known = false

			continue
		}

		need += *disk.Size
	}

	slices.SortFunc(out, compareSlots)

	if !known {
		return out, nil
	}

	return out, &need
}

// store is one storage of the cluster that may hold backups.
type store struct {
	name      string
	kind      string
	encrypted Encrypted

	// nodes are the nodes to ask for its backups, which is one of them when
	// they share it.
	nodes []string
}

// storePlace is a storage on one node. A storage in the cluster's config has
// no node there.
type storePlace struct {
	Type    string `json:"type"`
	Storage string `json:"storage"`
	Node    string `json:"node"`
	Shared  any    `json:"shared"`
	Content string `json:"content"`
}

// storePlaces are the storages on each node, those on the guest's node first,
// and then each storage by its name alone, since one that is disabled is on
// no node. The second result says that both lists could be read.
func storePlaces(ctx context.Context, g leftover.Getter, node string) ([]storePlace, bool) {
	var names, places []storePlace

	every := get(ctx, g, "/storage", nil, &names) == nil && names != nil
	every = get(ctx, g, "/cluster/resources", map[string]any{"type": "storage"}, &places) == nil && places != nil && every

	places = slices.DeleteFunc(places, func(p storePlace) bool { return p.Type != "storage" })

	slices.SortFunc(places, func(a, b storePlace) int {
		if first := a.Node == node; first != (b.Node == node) {
			return map[bool]int{true: -1, false: 1}[first]
		}

		return cmp.Compare(a.Node, b.Node)
	})

	return slices.Concat(places, names), every
}

// readStores are the storages of the cluster that may hold backups. The
// second result says that there are no others. A storage that the nodes share
// is asked on node, which is the guest's, if it is there.
func readStores(ctx context.Context, g leftover.Getter, node string) ([]store, bool) {
	places, every := storePlaces(ctx, g, node)
	at, content := map[string][]string{}, map[string]string{}

	for _, p := range places {
		if !word.MatchString(p.Storage) || p.Node != "" && !nodeName.MatchString(p.Node) {
			every = false

			continue
		}

		if p.Node != "" && (!yes(p.Shared) || len(at[p.Storage]) == 0) {
			at[p.Storage] = append(at[p.Storage], p.Node)
		}

		content[p.Storage] = cmp.Or(content[p.Storage], p.Content)
	}

	var out []store

	for name, c := range content {
		if c == "" || holdsBackups(c) {
			out = append(out, store{name: name, nodes: at[name]})
		}
	}

	slices.SortFunc(out, func(a, b store) int { return cmp.Compare(a.name, b.name) })

	taken := make([]string, len(out))

	atOnce(len(out), func(i int) { out[i].kind, taken[i], out[i].encrypted = storeConfig(ctx, g, out[i].name) })

	for i, s := range out {
		if len(s.nodes) == 0 && (taken[i] == "" || holdsBackups(taken[i])) {
			every = false
		}
	}

	return slices.DeleteFunc(out, func(s store) bool { return len(s.nodes) == 0 }), every
}

// holdsBackups reports whether a storage with this content takes backups.
func holdsBackups(content string) bool {
	return slices.Contains(strings.Split(content, ","), "backup")
}

// storeConfig is the type of a storage, what it may hold, and whether it
// encrypts backups. What it can't read is empty or unknown. Of the key it
// keeps only whether there is one.
func storeConfig(ctx context.Context, g leftover.Getter, name string) (string, string, Encrypted) {
	var cfg struct {
		Type    string `json:"type"`
		Content string `json:"content"`
		Key     any    `json:"encryption-key"`
	}

	if err := get(ctx, g, "/storage/"+name, nil, &cfg); err != nil || cfg.Type == "" {
		return "", cfg.Content, EncryptedUnknown
	}

	if cfg.Type == typePBS && cfg.Key != nil && cfg.Key != "" {
		return cfg.Type, cfg.Content, EncryptedYes
	}

	return cfg.Type, cfg.Content, EncryptedNo
}

// findBackups are the backups of the guest on stores, newest first. A backup
// is ours when its note matches. The second result says that each storage
// answered.
func findBackups(ctx context.Context, g leftover.Getter, stores []store, guest Guest, ours *regexp.Regexp) ([]listed, bool) {
	type place struct {
		store

		node string
	}

	var places []place

	for _, s := range stores {
		for _, node := range s.nodes {
			places = append(places, place{s, node})
		}
	}

	every := len(places) <= maxPlaces
	places = places[:min(len(places), maxPlaces)]

	var (
		mu  sync.Mutex
		out []listed
	)

	atOnce(len(places), func(i int) {
		p := places[i]
		got, ok := backupsAt(ctx, g, p.store, p.node, guest.VMID, ours)

		mu.Lock()
		defer mu.Unlock()

		out, every = append(out, got...), every && ok
	})

	slices.SortFunc(out, func(a, b listed) int {
		return cmp.Or(cmp.Compare(b.at, a.at), cmp.Compare(a.Storage, b.Storage))
	})

	return out, every
}

// backupsAt are the backups of the guest vmid that node sees on s. The
// second result says that the answer is whole.
func backupsAt(ctx context.Context, g leftover.Getter, s store, node string, vmid int, ours *regexp.Regexp) ([]listed, bool) {
	var rows []backupRow

	err := get(ctx, g, "/nodes/"+node+"/storage/"+s.name+"/content", map[string]any{"content": "backup", "vmid": vmid}, &rows)
	if err != nil || rows == nil {
		return nil, false
	}

	var (
		out   []listed
		every = true
	)

	for _, r := range rows {
		if r.VMID.String() != strconv.Itoa(vmid) {
			every = every && r.VMID != ""

			continue
		}

		b := listed{at: r.Time, Backup: Backup{
			Storage: s.name, Size: cmp.Or(r.Size, r.Approx), Ours: ours.MatchString(r.Notes), Encrypted: EncryptedNo,
		}}

		switch {
		case r.Mark != nil && r.Mark != "":
			b.Encrypted = EncryptedYes
		case s.kind == "":
			b.Encrypted = EncryptedUnknown
		}

		if b.at > 0 {
			b.At = stamp(b.at)
		}

		if slices.Contains([]string{"ok", "failed"}, r.Verified.State) {
			b.Verified = r.Verified.State
		}

		out = append(out, b)
	}

	return out, every
}

// seesEveryBackup reports whether the token may see each backup of the guest
// vmid. Proxmox VE leaves the others out and doesn't say so.
func seesEveryBackup(ctx context.Context, g leftover.Getter, vmid int) bool {
	for _, need := range []struct {
		path  string
		privs []string
	}{{"/storage", []string{"Datastore.Audit", "Datastore.Allocate"}}, {fmt.Sprintf("/vms/%d", vmid), []string{"VM.Backup"}}} {
		var held map[string]map[string]any

		if err := get(ctx, g, "/access/permissions", map[string]any{"path": need.path}, &held); err != nil {
			return false
		}

		// A right that isn't passed on doesn't hold for the storages below.
		if slices.ContainsFunc(need.privs, func(p string) bool { return !yes(held[need.path][p]) }) {
			return false
		}
	}

	return true
}

// judged are the storages of node that take backups, and whether each may
// take one of a guest whose disks need so many bytes. They are nil when they
// can't be read.
func judged(ctx context.Context, g leftover.Getter, node string, stores []store, need *int64) []BackupStorage {
	var rows []storageRow

	if err := get(ctx, g, "/nodes/"+node+"/storage", nil, &rows); err != nil || rows == nil {
		return nil
	}

	out := []BackupStorage{}

	for _, r := range rows {
		if !word.MatchString(r.Storage) || !holdsBackups(r.Content) {
			continue
		}

		b := BackupStorage{Name: r.Storage, Encrypted: EncryptedUnknown, OneNode: !yes(r.Shared)}

		if i := slices.IndexFunc(stores, func(s store) bool { return s.name == r.Storage }); i >= 0 {
			b.Encrypted = stores[i].encrypted
		}

		b.Reason = r.refuses(b.Encrypted, need)
		out = append(out, b)
	}

	slices.SortFunc(out, func(a, b BackupStorage) int { return cmp.Compare(a.Name, b.Name) })

	return out
}

// storageRow is one storage in a node's list.
type storageRow struct {
	Storage string `json:"storage"`
	Content string `json:"content"`
	Shared  any    `json:"shared"`
	Active  any    `json:"active"`
	Enabled any    `json:"enabled"`
	Avail   *int64 `json:"avail"`
	Total   *int64 `json:"total"`
}

// refuses is why the storage may not take a backup of so many bytes, or
// empty. A figure that is not known leaves no room.
func (r storageRow) refuses(encrypted Encrypted, need *int64) StorageReason {
	if !yes(r.Active) || !yes(r.Enabled) {
		return StorageInactive
	}

	if why := unencrypted(encrypted); why != "" {
		return why
	}

	if need == nil || r.Avail == nil || r.Total == nil || *r.Total <= 0 || *r.Avail-*need < *r.Total/freePart {
		return StorageNoRoom
	}

	return ""
}

// unencrypted is the one rule on encryption. A backup holds the secrets on
// the guest's disks, so a storage takes one only when it is known to encrypt
// it.
func unencrypted(e Encrypted) StorageReason {
	switch e {
	case EncryptedYes:
		return ""
	case EncryptedNo:
		return StorageNotEncrypted
	case EncryptedUnknown:
	}

	return StorageEncryptionUnknown
}

// backupTasks are the backups of the guest in the cluster's list of tasks
// and in that of its node, which goes back further. The tasks that removed
// or restored a guest with its VMID are among them.
func backupTasks(ctx context.Context, g leftover.Getter, guest Guest) []taskRow {
	var cluster, node []taskRow

	// A list that can't be read adds nothing, and nothing is concluded from
	// a task that isn't there.
	_ = get(ctx, g, "/cluster/tasks", nil, &cluster)
	_ = get(ctx, g, "/nodes/"+guest.Node+"/tasks",
		map[string]any{"vmid": guest.VMID, "typefilter": taskBackup, "source": "all", "limit": 50}, &node)

	out := slices.DeleteFunc(slices.Concat(cluster, node), func(r taskRow) bool {
		return r.ID != strconv.Itoa(guest.VMID) || !slices.Contains([]string{taskBackup, taskDestroy, taskRestore}, r.Type)
	})

	slices.SortStableFunc(out, func(a, b taskRow) int { return cmp.Compare(b.Start, a.Start) })

	return out
}

// runningBackup is the backup that goes on, or nil. A backup of many guests
// is a task without a VMID, and then only the guest's lock shows it.
func runningBackup(rows []taskRow, lock string, since int64) *BackupRun {
	for _, r := range rows {
		if r.Type == taskBackup && r.End == 0 && r.Start >= since {
			at := stamp(r.Start)

			return &BackupRun{StartedAt: &at}
		}
	}

	if lock == lockBackup {
		return &BackupRun{}
	}

	return nil
}

// askedBackup is how the last backup went that user asked for, or nil when
// neither a task nor a backup in found shows one. Both are newest first.
func askedBackup(rows []taskRow, found []listed, user string, since int64) *BackupAsked {
	t := slices.IndexFunc(rows, func(r taskRow) bool {
		return r.Type == taskBackup && r.Start >= since && user != "" && r.by() == user
	})
	b := slices.IndexFunc(found, func(b listed) bool { return b.Ours })

	if t < 0 && b < 0 {
		return nil
	}

	// Proxmox VE forgets a task in time, and nothing then says how it ended.
	if t < 0 || b >= 0 && rows[t].End != 0 && found[b].at > rows[t].End {
		return &BackupAsked{StartedAt: found[b].At, Outcome: stateUnknown}
	}

	out := &BackupAsked{StartedAt: stamp(rows[t].Start), Outcome: rows[t].outcome()}
	if rows[t].End != 0 {
		out.EndedAt = stamp(rows[t].End)
	}

	if out.Outcome != outcomeOK {
		return out
	}

	out.Outcome = stateUnknown

	if slices.ContainsFunc(found, func(b listed) bool {
		return b.Ours && b.whole() && b.at >= rows[t].Start && b.at <= rows[t].End
	}) {
		out.Outcome = backupGood
	}

	return out
}

// atOnce calls do with each number below n, a few at a time, and waits for
// them all.
func atOnce(n int, do func(i int)) {
	var (
		wg   sync.WaitGroup
		slot = make(chan struct{}, configReads)
	)

	for i := range n {
		slot <- struct{}{}

		wg.Go(func() {
			defer func() { <-slot }()

			do(i)
		})
	}

	wg.Wait()
}
