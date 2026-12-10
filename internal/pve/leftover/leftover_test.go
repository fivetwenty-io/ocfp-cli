package leftover_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// serverSecret is text a failed read's answer carries, which no error may
// ever repeat.
const serverSecret = "PVEAPIToken=ocfp@pve!tok=11111111-2222"

// fakePVE answers reads from a map of paths to JSON. A path it does not
// hold fails, and so does every path in fail.
type fakePVE struct {
	paths map[string]string
	fail  map[string]bool
	reads []string
}

func (f *fakePVE) GetCtx(_ context.Context, path string, _ map[string]interface{}) (interface{}, error) {
	f.reads = append(f.reads, path)

	body, ok := f.paths[path]
	if !ok || f.fail[path] {
		return nil, fmt.Errorf("500 Internal Server Error: %s", serverSecret) //nolint:err113 // a fake server error
	}

	var data interface{}

	err := json.Unmarshal([]byte(body), &data)
	if err != nil {
		return nil, err
	}

	return data, nil
}

// cluster builds a fake cluster with two online nodes and a local storage
// on each, plus whatever guests and extra paths a test adds.
type cluster struct {
	resources []map[string]interface{}
	paths     map[string]string
}

func newCluster() *cluster {
	c := &cluster{paths: map[string]string{}}
	c.resources = append(c.resources,
		map[string]interface{}{"type": "node", "node": "pve1", "status": "online"},
		map[string]interface{}{"type": "node", "node": "pve2", "status": "online"},
		map[string]interface{}{"type": "storage", "node": "pve1", "storage": "local-lvm", "status": "available", "shared": 0},
		map[string]interface{}{"type": "storage", "node": "pve2", "storage": "local-lvm", "status": "available", "shared": 0},
	)
	c.content("pve1", "local-lvm")
	c.content("pve2", "local-lvm")

	return c
}

// guest adds a guest with its config.
func (c *cluster) guest(kind, node string, vmid int, tags string, cfg map[string]interface{}) {
	c.resources = append(c.resources, map[string]interface{}{"type": kind, "node": node, "vmid": vmid, "tags": tags, "status": "running"})
	c.set(fmt.Sprintf("/nodes/%s/%s/%d/config", node, kind, vmid), cfg)
}

// content sets the volumes of a storage on a node.
func (c *cluster) content(node, storage string, volumes ...map[string]interface{}) {
	if volumes == nil {
		volumes = []map[string]interface{}{}
	}

	c.set(fmt.Sprintf("/nodes/%s/storage/%s/content", node, storage), volumes)
}

func (c *cluster) set(path string, v interface{}) {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}

	c.paths[path] = string(raw)
}

func (c *cluster) fake() *fakePVE {
	c.set("/cluster/resources", c.resources)

	return &fakePVE{paths: c.paths, fail: map[string]bool{}}
}

func vol(volid string, vmid int) map[string]interface{} {
	return map[string]interface{}{"volid": volid, "vmid": vmid, "content": "images"}
}

// pvd encodes a disk CID the way the CPI does.
func pvd(t *testing.T, volid, serial string) string {
	t.Helper()

	env := map[string]interface{}{"v": volid}
	if serial != "" {
		env["m"] = map[string]interface{}{"id": serial, "pool": "local-lvm"}
	}

	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}

	return "pvd-" + base64.RawURLEncoding.EncodeToString(raw)
}

// pvz encodes a compressed disk CID the way the CPI does.
func pvz(t *testing.T, volid, serial string) string {
	t.Helper()

	raw, err := json.Marshal(map[string]interface{}{"v": volid, "m": map[string]interface{}{"id": serial}})
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		t.Fatal(err)
	}

	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	return "pvz-" + base64.RawURLEncoding.EncodeToString(buf.Bytes())
}

const (
	directorID = "0f1e2d3c-aaaa-bbbb-cccc-000011112222"
	diskSerial = "bpd-0123456789abcdef"
	diskVolid  = "local-lvm:vm-9001-disk-0"
)

// state writes a create-env state that names VM 2271, stamped, and one
// disk.
func state(t *testing.T) []byte {
	t.Helper()

	raw, err := json.Marshal(map[string]interface{}{
		"director_id":     directorID,
		"current_vm_cid":  "2271-a1b2c3d4-deadbeef",
		"current_disk_id": "5d1f8f1a-1111-2222-3333-444455556666",
		"disks":           []map[string]interface{}{{"id": "5d1f8f1a-1111-2222-3333-444455556666", "cid": pvd(t, diskVolid, diskSerial), "size": 65536}},
		"stemcells":       []map[string]interface{}{{"id": "s1", "cid": ":light:local:import/bosh-stemcell-1.2-abcdef12.qcow2"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func identity(t *testing.T) leftover.Identity {
	t.Helper()

	id, err := leftover.ParseState(state(t))
	if err != nil {
		t.Fatal(err)
	}

	id.Deployment = "lab-one-mgmt-bosh"

	return id
}

func TestParseStateReadsTheVMDisksAndStemcells(t *testing.T) {
	id, err := leftover.ParseState(state(t))
	if err != nil {
		t.Fatal(err)
	}

	if id.VMID != 2271 || id.VMToken != "deadbeef" || id.DirectorID != directorID {
		t.Fatalf("got VMID %d token %q director %q", id.VMID, id.VMToken, id.DirectorID)
	}

	if len(id.Disks) != 1 || id.Disks[0].Volid != diskVolid || id.Disks[0].Serial != diskSerial {
		t.Fatalf("disks = %+v", id.Disks)
	}

	if len(id.Stemcells) != 1 || id.Stemcells[0] != "local:import/bosh-stemcell-1.2-abcdef12.qcow2" {
		t.Fatalf("stemcells = %v", id.Stemcells)
	}
}

func TestParseStateReadsACompressedDiskCIDAndAnUnstampedVM(t *testing.T) {
	raw := fmt.Sprintf(`{"current_vm_cid":"812","disks":[{"cid":%q}]}`, pvz(t, "ceph:vm-9100-disk-0", diskSerial))

	id, err := leftover.ParseState([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}

	if id.VMID != 812 || id.VMToken != "" || id.Disks[0].Volid != "ceph:vm-9100-disk-0" || id.Disks[0].Serial != diskSerial {
		t.Fatalf("got %+v", id)
	}
}

func TestParseStateRefusesAStateThatNamesNothing(t *testing.T) {
	_, err := leftover.ParseState([]byte(`{"director_id":"x","current_vm_cid":"","disks":[],"stemcells":[]}`))
	if !errors.Is(err, leftover.ErrStateEmpty) {
		t.Fatalf("err = %v, want ErrStateEmpty", err)
	}
}

func TestParseStateRefusesCIDsTheCPIDoesNotWrite(t *testing.T) {
	for name, raw := range map[string]string{
		"not json":      `{`,
		"vm cid":        `{"current_vm_cid":"vm-abc"}`,
		"leading zero":  `{"current_vm_cid":"0271"}`,
		"bad stamp":     `{"current_vm_cid":"2271-XYZ-deadbeef"}`,
		"bare volid":    `{"current_vm_cid":"2271","disks":[{"cid":"local-lvm:vm-9001-disk-0"}]}`,
		"bad envelope":  `{"current_vm_cid":"2271","disks":[{"cid":"pvd-!!!"}]}`,
		"stemcell form": `{"current_vm_cid":"2271","stemcells":[{"cid":"template:100"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := leftover.ParseState([]byte(raw))
			if !errors.Is(err, leftover.ErrStateInvalid) {
				t.Fatalf("err = %v, want ErrStateInvalid", err)
			}
		})
	}
}

func TestManifestNameReadsOnlyTheName(t *testing.T) {
	if got := leftover.ManifestName([]byte("name: lab-one-mgmt-bosh\nvariables: []\n")); got != "lab-one-mgmt-bosh" {
		t.Fatalf("got %q", got)
	}

	if got := leftover.ManifestName([]byte(": not yaml [")); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestCheckReportsNothingWhenTheDirectorIsGone(t *testing.T) {
	c := newCluster()
	c.guest("qemu", "pve1", 101, "ocfp;bastion", map[string]interface{}{"scsi0": "local-lvm:vm-101-disk-0,size=32G"})
	c.guest("lxc", "pve2", 300, "", map[string]interface{}{"rootfs": "local-lvm:vm-300-disk-0,size=8G"})
	c.content("pve1", "local-lvm", vol("local-lvm:vm-101-disk-0", 101))
	c.content("pve2", "local-lvm", vol("local-lvm:vm-300-disk-0", 300))

	rep, err := leftover.Check(context.Background(), c.fake(), identity(t))
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Leftovers) != 0 || len(rep.Skipped) != 0 {
		t.Fatalf("leftovers %v skipped %v", rep.Leftovers, rep.Skipped)
	}

	if rep.Nodes != 2 || rep.Guests != 2 || rep.Volumes != 2 {
		t.Fatalf("counted %d nodes, %d guests, %d volumes", rep.Nodes, rep.Guests, rep.Volumes)
	}
}

func TestCheckReportsTheDirectorVMAndEveryVolumeItHolds(t *testing.T) {
	c := newCluster()
	c.guest("qemu", "pve2", 2271, "bosh-cpi;bosh-cid--deadbeef", map[string]interface{}{
		"scsi0":  "local-lvm:vm-2271-disk-0,size=64G",
		"scsi1":  diskVolid + ",size=64G,serial=" + diskSerial,
		"scsi30": "local:iso/vm-2271-config.iso,media=cdrom",
	})
	c.content("pve2", "local-lvm", vol("local-lvm:vm-2271-disk-0", 2271), vol(diskVolid, 9001))

	rep, err := leftover.Check(context.Background(), c.fake(), identity(t))
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"VM 2271 on node pve2",
		"volume local-lvm:vm-2271-disk-0, VMID 2271, on node pve2",
		"volume " + diskVolid + ", VMID 2271, on node pve2",
		"volume local:iso/vm-2271-config.iso, VMID 2271, on node pve2",
	}

	got := strings.Join(itemStrings(rep.Leftovers), "\n")
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("leftovers lack %q:\n%s", w, got)
		}
	}

	if len(rep.Leftovers) != len(want) {
		t.Fatalf("got %d leftovers, want %d:\n%s", len(rep.Leftovers), len(want), got)
	}
}

func TestCheckSkipsANewVMThatReusedTheVMID(t *testing.T) {
	c := newCluster()
	c.guest("qemu", "pve1", 2271, "bosh-cpi;bosh-cid--0badf00d", map[string]interface{}{"scsi0": "local-lvm:vm-2271-disk-0,size=8G"})
	c.content("pve1", "local-lvm", vol("local-lvm:vm-2271-disk-0", 2271))

	rep, err := leftover.Check(context.Background(), c.fake(), identity(t))
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Leftovers) != 0 {
		t.Fatalf("leftovers = %v", rep.Leftovers)
	}

	if len(rep.Skipped) != 2 {
		t.Fatalf("skipped = %v, want the VM and its claimed disk", rep.Skipped)
	}
}

func TestCheckFindsADirectorVMTheStateRecordedUnderAStaleCID(t *testing.T) {
	c := newCluster()
	c.guest("qemu", "pve1", 2809, "bosh-cpi;bosh-owner--"+directorID, map[string]interface{}{"scsi0": "local-lvm:vm-2809-disk-0"})
	c.guest("qemu", "pve2", 2810, "bosh-cpi", map[string]interface{}{
		"description": "deployment: lab-one-mgmt-bosh\ndirector: bosh-init\njob: bosh\n",
		"scsi0":       "local-lvm:vm-2810-disk-0",
	})
	c.guest("qemu", "pve2", 2811, "bosh-cpi", map[string]interface{}{"description": "deployment: lab-two-mgmt-bosh\n"})

	rep, err := leftover.Check(context.Background(), c.fake(), identity(t))
	if err != nil {
		t.Fatal(err)
	}

	got := strings.Join(itemStrings(rep.Leftovers), "\n")
	for _, w := range []string{"VM 2809 on node pve1", "VM 2810 on node pve2", "local-lvm:vm-2809-disk-0", "local-lvm:vm-2810-disk-0"} {
		if !strings.Contains(got, w) {
			t.Errorf("leftovers lack %q:\n%s", w, got)
		}
	}

	if strings.Contains(got, "2811") {
		t.Fatalf("another bloc's director is reported:\n%s", got)
	}
}

func TestCheckReportsAnUnclaimedDiskAndSkipsOneAGuestClaims(t *testing.T) {
	c := newCluster()
	// Another guest claims a volume named for the director's VMID, with
	// no serial of the director's, so the name alone proves nothing.
	c.guest("qemu", "pve1", 500, "", map[string]interface{}{"scsi1": "local-lvm:vm-2271-disk-1,size=8G"})
	c.content("pve1", "local-lvm",
		vol(diskVolid, 9001),
		vol("local-lvm:vm-2271-disk-1", 2271),
		vol("local-lvm:vm-777-disk-0", 777),
	)

	rep, err := leftover.Check(context.Background(), c.fake(), identity(t))
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Leftovers) != 1 || rep.Leftovers[0].Volume != diskVolid || rep.Leftovers[0].Node != "pve1" || rep.Leftovers[0].VMID != "9001" {
		t.Fatalf("leftovers = %v", rep.Leftovers)
	}

	if !strings.Contains(rep.Leftovers[0].Why, "no guest claims it") {
		t.Fatalf("why = %q", rep.Leftovers[0].Why)
	}

	if len(rep.Skipped) != 1 || rep.Skipped[0].Volume != "local-lvm:vm-2271-disk-1" || rep.Skipped[0].VMID != "500" {
		t.Fatalf("skipped = %v", rep.Skipped)
	}
}

func TestCheckFindsARenamedDiskAParkerHoldsUnderTheDirectorsSerial(t *testing.T) {
	c := newCluster()
	c.guest("qemu", "pve2", 90001, "bosh-cpi;bosh-parker", map[string]interface{}{
		"protection": 1,
		"scsi0":      "local-lvm:vm-90001-disk-0,serial=" + diskSerial,
		"scsi1":      "local-lvm:vm-90001-disk-1,serial=bpd-ffffffffffffffff",
	})
	c.content("pve2", "local-lvm", vol("local-lvm:vm-90001-disk-0", 90001), vol("local-lvm:vm-90001-disk-1", 90001))

	rep, err := leftover.Check(context.Background(), c.fake(), identity(t))
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Leftovers) != 1 {
		t.Fatalf("leftovers = %v", rep.Leftovers)
	}

	it := rep.Leftovers[0]
	if it.Volume != "local-lvm:vm-90001-disk-0" || it.VMID != "90001" || it.Node != "pve2" || !strings.Contains(it.Why, "serial") {
		t.Fatalf("leftover = %+v", it)
	}
}

func TestCheckCountsSnapshotAndContainerClaims(t *testing.T) {
	c := newCluster()
	c.guest("qemu", "pve1", 600, "", map[string]interface{}{"parent": "before", "scsi0": "local-lvm:vm-600-disk-0"})
	c.set("/nodes/pve1/qemu/600/snapshot", []map[string]interface{}{{"name": "before"}, {"name": "current"}})
	c.set("/nodes/pve1/qemu/600/snapshot/before/config", map[string]interface{}{"scsi1": "local-lvm:vm-2271-disk-2"})
	c.guest("lxc", "pve2", 601, "", map[string]interface{}{"rootfs": "local-lvm:vm-2271-disk-3,size=4G"})
	c.content("pve1", "local-lvm", vol("local-lvm:vm-2271-disk-2", 2271))
	c.content("pve2", "local-lvm", vol("local-lvm:vm-2271-disk-3", 2271))

	rep, err := leftover.Check(context.Background(), c.fake(), identity(t))
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Leftovers) != 0 || len(rep.Skipped) != 2 {
		t.Fatalf("leftovers %v skipped %v", rep.Leftovers, rep.Skipped)
	}
}

func TestCheckReportsALeftStemcell(t *testing.T) {
	c := newCluster()
	c.resources = append(c.resources, map[string]interface{}{"type": "storage", "node": "pve1", "storage": "local", "status": "available", "shared": 0})
	c.content("pve1", "local", map[string]interface{}{"volid": "local:import/bosh-stemcell-1.2-abcdef12.qcow2", "content": "import"})

	rep, err := leftover.Check(context.Background(), c.fake(), identity(t))
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Leftovers) != 1 || rep.Leftovers[0].Volume != "local:import/bosh-stemcell-1.2-abcdef12.qcow2" || rep.Leftovers[0].VMID != "" {
		t.Fatalf("leftovers = %v", rep.Leftovers)
	}

	if !strings.Contains(rep.Leftovers[0].String(), "VMID none") {
		t.Fatalf("string = %q", rep.Leftovers[0].String())
	}
}

func TestCheckReadsASharedStorageOnce(t *testing.T) {
	c := newCluster()
	c.resources = append(c.resources,
		map[string]interface{}{"type": "storage", "node": "pve1", "storage": "ceph", "status": "available", "shared": 1},
		map[string]interface{}{"type": "storage", "node": "pve2", "storage": "ceph", "status": "available", "shared": 1},
	)
	c.content("pve1", "ceph", vol("ceph:vm-9001-disk-0", 9001))

	f := c.fake()

	rep, err := leftover.Check(context.Background(), f, identity(t))
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range f.reads {
		if p == "/nodes/pve2/storage/ceph/content" {
			t.Fatal("the shared storage was read twice")
		}
	}

	if len(rep.Leftovers) != 0 || rep.Volumes != 1 {
		t.Fatalf("leftovers = %v, volumes = %d (the state's disk is on local-lvm, not ceph)", rep.Leftovers, rep.Volumes)
	}
}

func TestCheckStopsOnWhatItCannotRead(t *testing.T) {
	cases := map[string]func(c *cluster, f *fakePVE){
		"offline node": func(c *cluster, _ *fakePVE) {
			c.resources[1]["status"] = "offline"
		},
		"unavailable storage": func(c *cluster, _ *fakePVE) {
			c.resources[3]["status"] = "unknown"
		},
		"guest config": func(_ *cluster, f *fakePVE) {
			f.fail["/nodes/pve1/qemu/101/config"] = true
		},
		"storage content": func(_ *cluster, f *fakePVE) {
			f.fail["/nodes/pve2/storage/local-lvm/content"] = true
		},
		"cluster resources": func(_ *cluster, f *fakePVE) {
			f.fail["/cluster/resources"] = true
		},
	}

	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			c := newCluster()
			c.guest("qemu", "pve1", 101, "", map[string]interface{}{"scsi0": "local-lvm:vm-101-disk-0"})

			f := c.fake()
			breakIt(c, f)
			c.set("/cluster/resources", c.resources)

			_, err := leftover.Check(context.Background(), f, identity(t))
			if !errors.Is(err, leftover.ErrRead) {
				t.Fatalf("err = %v, want ErrRead", err)
			}

			if strings.Contains(err.Error(), serverSecret) {
				t.Fatalf("the error repeats the server's answer: %v", err)
			}
		})
	}
}

func itemStrings(items []leftover.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.String())
	}

	return out
}
