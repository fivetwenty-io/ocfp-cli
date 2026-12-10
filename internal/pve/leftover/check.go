package leftover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Getter reads one path of the Proxmox VE API and returns the data of its
// answer. The proxmox-apiclient-go client is one. The check needs nothing
// else of it, so it cannot write.
type Getter interface {
	GetCtx(ctx context.Context, path string, params map[string]interface{}) (interface{}, error)
}

// ErrRead is a read of the Proxmox VE API that failed, or a node or a
// storage the check could not see. A check that could not read everything
// never reports that nothing is left.
var ErrRead = errors.New("the check could not read all of Proxmox VE")

// The kinds of item a report lists.
const (
	KindVM     = "vm"
	KindVolume = "volume"
)

// Item is one VM or volume of the director that is still on Proxmox VE,
// or one that looked like the director's and was skipped.
type Item struct {
	Kind string

	// VMID is the VM's ID. For a volume it is the guest that holds the
	// volume, or the guest Proxmox VE names as its owner, or "".
	VMID string

	Node string

	// Volume is the volume's ID, for a volume.
	Volume string

	// Why says how the check knows the item is the director's, or why it
	// was skipped.
	Why string
}

// String names the item by its VMID, node, and volume ID.
func (it Item) String() string {
	vmid := it.VMID
	if vmid == "" {
		vmid = "none"
	}

	if it.Kind == KindVM {
		return fmt.Sprintf("VM %s on node %s (%s)", vmid, it.Node, it.Why)
	}

	return fmt.Sprintf("volume %s, VMID %s, on node %s (%s)", it.Volume, vmid, it.Node, it.Why)
}

// Report is what the check found.
type Report struct {
	// Leftovers are the director's VMs and volumes that are still there.
	Leftovers []Item

	// Skipped are volumes whose names looked like the director's but that
	// a surviving guest still claims without proof that they are the
	// director's.
	Skipped []Item

	// Nodes, Guests, and Volumes count what the check read.
	Nodes, Guests, Volumes int
}

// resource is one row of /cluster/resources.
type resource struct {
	Type    string      `json:"type"`
	Node    string      `json:"node"`
	VMID    json.Number `json:"vmid"`
	Name    string      `json:"name"`
	Status  string      `json:"status"`
	Tags    string      `json:"tags"`
	Storage string      `json:"storage"`
	Shared  json.Number `json:"shared"`
}

// guest is a QEMU VM or an LXC container with what its configs claim.
type guest struct {
	kind   string
	node   string
	vmid   string
	tags   []string
	desc   string
	drives []drive
}

// drive is one volume a guest's config, or one of its snapshots, refers to.
type drive struct {
	slot   string
	volid  string
	serial string
}

// content is one volume of a storage.
type content struct {
	Volid string      `json:"volid"`
	VMID  json.Number `json:"vmid"`
}

// driveKey matches the config keys of a guest that name a volume.
var driveKey = regexp.MustCompile(`^((scsi|virtio|sata|ide|efidisk|tpmstate|unused|mp)\d+|rootfs)$`)

// checker holds one run of the check.
type checker struct {
	g  Getter
	id Identity

	guests []*guest
	ours   map[string]bool
	report Report
}

// Check reads the Proxmox VE cluster and reports every VM and volume of
// the director that id describes.
//
// A VM is the director's when its VMID is the one the state names, unless
// the state's CID carries a token the VM's tags do not, which means the
// VMID was given to a new VM. A VM is also the director's when its tags
// carry the director's bosh-owner-- tag or its description names the
// director's deployment, which finds a director VM the state recorded
// under a stale CID.
//
// A volume is a candidate when it is a disk or stemcell volume the state
// names, when Proxmox VE names one of the director's VMs as its owner, or
// when its name carries one of their VMIDs. Proxmox VE renames a volume
// when it moves to another guest, so a name is not proof. Before a
// candidate counts as a leftover, the check reads the config of every
// guest on the cluster, containers included, and of every snapshot they
// hold. A candidate no guest claims is a leftover. One that the director's
// own VM claims, or that a guest holds under the director's disk serial,
// is a leftover too. One that any other guest claims is skipped. A volume
// any guest holds under the director's disk serial is a leftover wherever
// it is.
//
// Any read that fails stops the check with ErrRead, as does a node that is
// not online or a storage that is not available, because what the check
// cannot see it cannot report as gone.
func Check(ctx context.Context, g Getter, id Identity) (Report, error) {
	c := &checker{g: g, id: id, ours: map[string]bool{}}

	return c.run(ctx)
}

func (c *checker) run(ctx context.Context) (Report, error) {
	var rows []resource

	err := c.get(ctx, "/cluster/resources", &rows)
	if err != nil {
		return Report{}, err
	}

	storages := map[string][]resource{}

	for _, r := range rows {
		switch r.Type {
		case "node":
			c.report.Nodes++

			if r.Status != "online" {
				return Report{}, fmt.Errorf("%w: node %s is %s, so its guests and storage cannot be read", ErrRead, r.Node, orUnknown(r.Status))
			}
		case "qemu", "lxc":
			c.guests = append(c.guests, &guest{kind: r.Type, node: r.Node, vmid: r.VMID.String(), tags: splitTags(r.Tags)})
		case "storage":
			storages[r.Node] = append(storages[r.Node], r)
		}
	}

	c.report.Guests = len(c.guests)

	for _, gu := range c.guests {
		err = c.readGuest(ctx, gu)
		if err != nil {
			return Report{}, err
		}
	}

	c.findVMs()

	vols, err := c.listVolumes(ctx, storages)
	if err != nil {
		return Report{}, err
	}

	c.findVolumes(vols)

	sortItems(c.report.Leftovers)
	sortItems(c.report.Skipped)

	return c.report, nil
}

// readGuest reads a guest's config and the configs of its snapshots.
func (c *checker) readGuest(ctx context.Context, gu *guest) error {
	base := "/nodes/" + url.PathEscape(gu.node) + "/" + gu.kind + "/" + url.PathEscape(gu.vmid)

	var cfg map[string]interface{}

	err := c.get(ctx, base+"/config", &cfg)
	if err != nil {
		return err
	}

	gu.desc, _ = cfg["description"].(string)
	gu.drives = drives(cfg, "")

	if _, ok := cfg["parent"]; !ok {
		return nil
	}

	var snaps []struct {
		Name string `json:"name"`
	}

	err = c.get(ctx, base+"/snapshot", &snaps)
	if err != nil {
		return err
	}

	for _, s := range snaps {
		if s.Name == "" || s.Name == "current" {
			continue
		}

		var snap map[string]interface{}

		err = c.get(ctx, base+"/snapshot/"+url.PathEscape(s.Name)+"/config", &snap)
		if err != nil {
			return err
		}

		gu.drives = append(gu.drives, drives(snap, s.Name)...)
	}

	return nil
}

// drives lists the volumes a config refers to. A snapshot's drives carry
// the snapshot's name in their slot.
func drives(cfg map[string]interface{}, snapshot string) []drive {
	var out []drive

	for key, v := range cfg {
		if !driveKey.MatchString(key) {
			continue
		}

		value, ok := v.(string)
		if !ok {
			continue
		}

		fields := strings.Split(value, ",")

		volid := fields[0]
		volid = strings.TrimPrefix(volid, "file=")
		volid = strings.TrimPrefix(volid, "volume=")

		if !strings.Contains(volid, ":") {
			continue
		}

		d := drive{slot: key, volid: volid}
		if snapshot != "" {
			d.slot = key + " of snapshot " + snapshot
		}

		for _, f := range fields[1:] {
			if serial, ok := strings.CutPrefix(f, "serial="); ok {
				d.serial = serial
			}
		}

		out = append(out, d)
	}

	return out
}

// findVMs reports the director's VMs and records their VMIDs.
func (c *checker) findVMs() {
	owner := ""
	if c.id.DirectorID != "" {
		owner = "bosh-owner--" + c.id.DirectorID
	}

	for _, gu := range c.guests {
		if gu.kind != "qemu" {
			continue
		}

		var why string

		switch {
		case c.id.VMID != 0 && gu.vmid == strconv.Itoa(c.id.VMID):
			if c.id.VMToken != "" && !hasTag(gu.tags, "bosh-cid--"+c.id.VMToken) {
				c.report.Skipped = append(c.report.Skipped, Item{
					Kind: KindVM, VMID: gu.vmid, Node: gu.node,
					Why: "it has the VMID the rescued state names, but its tags lack the state's VM token, so it is a newer VM",
				})

				continue
			}

			why = "the VM the rescued state names"
		case owner != "" && hasTag(gu.tags, owner):
			why = "its tags name the director as its owner"
		case c.id.Deployment != "" && namesDeployment(gu.desc, c.id.Deployment):
			why = "its description names the director's deployment"
		default:
			continue
		}

		c.ours[gu.vmid] = true
		c.report.Leftovers = append(c.report.Leftovers, Item{Kind: KindVM, VMID: gu.vmid, Node: gu.node, Why: why})
	}
}

// listVolumes reads every available storage. A shared storage is read once.
func (c *checker) listVolumes(ctx context.Context, storages map[string][]resource) (map[string]volumeAt, error) {
	vols := map[string]volumeAt{}
	sharedDone := map[string]bool{}

	nodes := make([]string, 0, len(storages))
	for n := range storages {
		nodes = append(nodes, n)
	}

	sort.Strings(nodes)

	for _, node := range nodes {
		for _, s := range storages[node] {
			shared := s.Shared.String() == "1"
			if shared && sharedDone[s.Storage] {
				continue
			}

			if s.Status != "available" {
				return nil, fmt.Errorf("%w: storage %s on node %s is %s, so its volumes cannot be read", ErrRead, s.Storage, node, orUnknown(s.Status))
			}

			var items []content

			path := "/nodes/" + url.PathEscape(node) + "/storage/" + url.PathEscape(s.Storage) + "/content"

			err := c.get(ctx, path, &items)
			if err != nil {
				return nil, err
			}

			sharedDone[s.Storage] = shared

			for _, it := range items {
				if it.Volid == "" {
					continue
				}

				if _, seen := vols[it.Volid]; !seen {
					vols[it.Volid] = volumeAt{node: node, owner: it.VMID.String()}
				}
			}
		}
	}

	c.report.Volumes = len(vols)

	return vols, nil
}

// volumeAt is where a volume was listed and the guest Proxmox VE names as
// its owner.
type volumeAt struct {
	node  string
	owner string
}

// findVolumes reports the director's volumes.
func (c *checker) findVolumes(vols map[string]volumeAt) {
	done := map[string]bool{}

	c.heldVolumes(done)
	c.listedVolumes(vols, done)
}

// heldVolumes reports the volumes a guest holds as the director's: a drive
// that carries one of the director's disk serials, wherever it sits and
// whatever it is named now, and every drive of the director's own VMs.
func (c *checker) heldVolumes(done map[string]bool) {
	serials := map[string]bool{}

	for _, d := range c.id.Disks {
		if d.Serial != "" {
			serials[d.Serial] = true
		}
	}

	for _, gu := range c.guests {
		for _, d := range gu.drives {
			if d.serial == "" || !serials[d.serial] || done[d.volid] {
				continue
			}

			done[d.volid] = true
			c.report.Leftovers = append(c.report.Leftovers, Item{
				Kind: KindVolume, VMID: gu.vmid, Node: gu.node, Volume: d.volid,
				Why: fmt.Sprintf("%s %s holds it at %s under the director's disk serial", gu.kind, gu.vmid, d.slot),
			})
		}
	}

	for _, gu := range c.guests {
		if !c.ours[gu.vmid] || gu.kind != "qemu" {
			continue
		}

		for _, d := range gu.drives {
			if done[d.volid] {
				continue
			}

			done[d.volid] = true
			c.report.Leftovers = append(c.report.Leftovers, Item{
				Kind: KindVolume, VMID: gu.vmid, Node: gu.node, Volume: d.volid,
				Why: fmt.Sprintf("the director's VM %s holds it at %s", gu.vmid, d.slot),
			})
		}
	}
}

// listedVolumes reports each listed volume that looks like the director's
// and that no surviving guest claims, and notes the ones a guest claims.
func (c *checker) listedVolumes(vols map[string]volumeAt, done map[string]bool) {
	claims := map[string]claim{}

	for _, gu := range c.guests {
		for _, d := range gu.drives {
			if _, seen := claims[d.volid]; !seen {
				claims[d.volid] = claim{guest: gu, drive: d}
			}
		}
	}

	volids := make([]string, 0, len(vols))
	for v := range vols {
		volids = append(volids, v)
	}

	sort.Strings(volids)

	for _, volid := range volids {
		at := vols[volid]

		why := c.candidate(volid, at)
		if done[volid] || why == "" {
			continue
		}

		done[volid] = true

		if cl, held := claims[volid]; held {
			c.report.Skipped = append(c.report.Skipped, Item{
				Kind: KindVolume, VMID: cl.guest.vmid, Node: cl.guest.node, Volume: volid,
				Why: fmt.Sprintf("%s, but %s %s claims it at %s, so it is treated as that guest's", why, cl.guest.kind, cl.guest.vmid, cl.drive.slot),
			})

			continue
		}

		owner := at.owner
		if owner == "0" {
			owner = ""
		}

		c.report.Leftovers = append(c.report.Leftovers, Item{
			Kind: KindVolume, VMID: owner, Node: at.node, Volume: volid,
			Why: why + ", and no guest claims it",
		})
	}
}

// candidate says why a listed volume looks like the director's, or returns
// "" when it does not.
func (c *checker) candidate(volid string, at volumeAt) string {
	for _, d := range c.id.Disks {
		if d.Volid == volid {
			return "a disk the rescued state names"
		}
	}

	for _, s := range c.id.Stemcells {
		if s == volid {
			return "a stemcell the rescued state names"
		}
	}

	if c.vmids()[at.owner] {
		return "Proxmox VE names the director's VM " + at.owner + " as its owner"
	}

	if vmid := c.vmidInName(volid); vmid != "" {
		return "its name carries the director's VMID " + vmid
	}

	return ""
}

// claim is a guest's drive that refers to a volume.
type claim struct {
	guest *guest
	drive drive
}

// vmidInName returns the director VMID that a volume's name carries the
// way Proxmox VE names a guest's volumes, or "".
func (c *checker) vmidInName(volid string) string {
	ids := make([]string, 0, len(c.ours)+1)
	for vmid := range c.vmids() {
		ids = append(ids, vmid)
	}

	sort.Strings(ids)

	for _, vmid := range ids {
		if strings.Contains(volid, "vm-"+vmid+"-") ||
			strings.Contains(volid, "base-"+vmid+"-") ||
			strings.Contains(volid, ":"+vmid+"/") ||
			strings.Contains(volid, "/"+vmid+"/") {
			return vmid
		}
	}

	return ""
}

// vmids are the VMIDs of the director's VMs that are still there, and the
// VMID the state names.
func (c *checker) vmids() map[string]bool {
	out := make(map[string]bool, len(c.ours)+1)
	for vmid := range c.ours {
		out[vmid] = true
	}

	if c.id.VMID != 0 {
		out[strconv.Itoa(c.id.VMID)] = true
	}

	return out
}

// get reads path into out. Its error names the path and the class of the
// failure, and never the text of the answer, which can carry what the
// server said.
func (c *checker) get(ctx context.Context, path string, out interface{}) error {
	data, err := c.g.GetCtx(ctx, path, nil)
	if err != nil {
		return fmt.Errorf("%w: reading %s failed (%s)", ErrRead, path, describe(err))
	}

	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("%w: the answer to %s cannot be read", ErrRead, path)
	}

	err = json.Unmarshal(raw, out)
	if err != nil {
		return fmt.Errorf("%w: the answer to %s has an unexpected shape", ErrRead, path)
	}

	return nil
}

// namesDeployment reports whether a VM description written by the CPI
// names the deployment.
func namesDeployment(desc, deployment string) bool {
	for _, line := range strings.Split(desc, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "deployment:"); ok && strings.TrimSpace(v) == deployment {
			return true
		}
	}

	return false
}

// splitTags splits a guest's tags, which Proxmox VE joins with ";".
func splitTags(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ';' || r == ',' || r == ' ' })
	out := make([]string, 0, len(fields))

	for _, t := range fields {
		out = append(out, strings.ToLower(t))
	}

	return out
}

func hasTag(tags []string, want string) bool {
	want = strings.ToLower(want)

	for _, t := range tags {
		if t == want {
			return true
		}
	}

	return false
}

func orUnknown(s string) string {
	if s == "" {
		return "in an unknown state"
	}

	return s
}

func sortItems(items []Item) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Kind != items[j].Kind {
			return items[i].Kind == KindVM
		}

		if items[i].VMID != items[j].VMID {
			return items[i].VMID < items[j].VMID
		}

		return items[i].Volume < items[j].Volume
	})
}
