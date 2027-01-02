package pve

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
)

func storageEntry(name, content string, shared, enabled, active float64) map[string]interface{} {
	return map[string]interface{}{"storage": name, "content": content, "shared": shared, "enabled": enabled, "active": active}
}

func volumeEntry(volid string, vmid float64) map[string]interface{} {
	return map[string]interface{}{"volid": volid, "vmid": vmid, "content": "images"}
}

// findDataFake is a two-node cluster with VM 100 on pve1. Each node has a local
// storage, both have a shared one, and pve1 has an ISO storage that can't hold
// a disk. The VM has a boot disk, a cloud-init drive, and no data disk.
func findDataFake() *readFakePVE {
	storages := func(more ...interface{}) []interface{} {
		return append([]interface{}{storageEntry("local-lvm", "rootdir,images", 0, 1, 1), storageEntry("nfs", "images", 1, 1, 1)}, more...)
	}

	return &readFakePVE{
		fakePVEClient: fakePVEClient{getResponses: map[string]interface{}{
			"/nodes": []interface{}{
				map[string]interface{}{"node": "pve1", "status": "online"},
				map[string]interface{}{"node": "pve2", "status": "online"},
			},
			"/nodes/pve1/qemu/100/status/current": map[string]interface{}{"status": "running"},
			"/nodes/pve1/qemu/100/config": map[string]interface{}{
				"name": "lab-bastion", "description": "nfs:100/vm-100-data.qcow2",
				"scsi0": "local-lvm:vm-100-disk-0,size=32G", "ide2": "local-lvm:vm-100-cloudinit,media=cdrom",
			},
			"/nodes/pve1/storage": storages(storageEntry("iso", "iso,vztmpl", 0, 1, 0)),
			"/nodes/pve2/storage": storages(),
			"/nodes/pve1/storage/local-lvm/content": []interface{}{
				volumeEntry("local-lvm:vm-100-disk-0", 100), volumeEntry("local-lvm:vm-100-cloudinit", 100),
				volumeEntry("local-lvm:vm-100-state-before", 100), volumeEntry("local-lvm:vm-1001-data", 1001),
			},
			"/nodes/pve2/storage/local-lvm/content": nil,
			"/nodes/pve1/storage/nfs/content":       []interface{}{volumeEntry("nfs:200/vm-200-data.qcow2", 200)},
			"/nodes/pve2/storage/nfs/content":       []interface{}{volumeEntry("nfs:200/vm-200-data.qcow2", 200)},
		}},
		errs: map[string]error{},
	}
}

func TestFindDataVolumes(t *testing.T) {
	t.Parallel()

	set := func(path string, value interface{}) func(*readFakePVE) {
		return func(fake *readFakePVE) { fake.getResponses[path] = value }
	}
	disk := func(key, value string) func(*readFakePVE) {
		return func(fake *readFakePVE) {
			config, _ := fake.getResponses["/nodes/pve1/qemu/100/config"].(map[string]interface{})
			config = maps.Clone(config)
			config[key] = value
			fake.getResponses["/nodes/pve1/qemu/100/config"] = config
		}
	}
	fail := func(path string) func(*readFakePVE) {
		return func(fake *readFakePVE) { fake.errs[path] = pveAPIError(500, "SECRET123 refused") }
	}
	nodes := func(status string) func(*readFakePVE) {
		return set("/nodes", []interface{}{
			map[string]interface{}{"node": "pve1", "status": "online"},
			map[string]interface{}{"node": "pve2", "status": status},
		})
	}

	cases := map[string]struct {
		change []func(*readFakePVE)
		found  []string
		unread string // what the error names
	}{
		"none": {},
		"detached, on a storage that isn't the default": {
			change: []func(*readFakePVE){set("/nodes/pve1/storage/nfs/content", []interface{}{volumeEntry("nfs:100/vm-100-data.qcow2", 100)})},
			found:  []string{"nfs:100/vm-100-data.qcow2"},
		},
		"detached, on the local storage of another node": {
			change: []func(*readFakePVE){set("/nodes/pve2/storage/local-lvm/content", []interface{}{volumeEntry("local-lvm:vm-100-data", 100)})},
			found:  []string{"local-lvm:vm-100-data"},
		},
		// A holder's disks are its own VM's, so neither our holder's nor
		// another bloc's is named as one to attach.
		"on two disk holders": {
			change: []func(*readFakePVE){set("/nodes/pve1/storage/nfs/content", []interface{}{
				volumeEntry("nfs:9100/vm-9100-disk-0.qcow2", 9100), volumeEntry("nfs:9200/vm-9200-disk-0.qcow2", 9200),
			})},
		},
		"renamed by a handover, and in no slot": {
			change: []func(*readFakePVE){set("/nodes/pve1/storage/nfs/content", []interface{}{volumeEntry("nfs:100/vm-100-disk-1.qcow2", 100)})},
			found:  []string{"nfs:100/vm-100-disk-1.qcow2"},
		},
		"attached in the slot without a serial": {
			change: []func(*readFakePVE){disk("scsi1", "nfs:vm-100-disk-1,size=64G")},
			found:  []string{"nfs:vm-100-disk-1"},
		},
		"attached in another slot with the serial, and listed": {
			change: []func(*readFakePVE){
				disk("scsi3", "local-lvm:vm-100-disk-7,serial=ocfpdata"),
				set("/nodes/pve1/storage/local-lvm/content", []interface{}{volumeEntry("local-lvm:vm-100-disk-7", 100)}),
			},
			found: []string{"local-lvm:vm-100-disk-7"},
		},
		"unused, on a storage that isn't read": {
			change: []func(*readFakePVE){disk("unused0", "gone:vm-100-disk-1")},
			found:  []string{"gone:vm-100-disk-1"},
		},
		"another disk of the VM": {change: []func(*readFakePVE){
			disk("virtio4", "nfs:100/vm-100-disk-4.qcow2"),
			set("/nodes/pve1/storage/nfs/content", []interface{}{volumeEntry("nfs:100/vm-100-disk-4.qcow2", 100)}),
		}},
		"a node is offline":                {change: []func(*readFakePVE){nodes("offline")}, unread: "node pve2 (offline)"},
		"a node doesn't name its storages": {change: []func(*readFakePVE){fail("/nodes/pve2/storage")}, unread: "the storages of node pve2 (HTTP 500)"},
		"a node's answer is no list":       {change: []func(*readFakePVE){set("/nodes/pve2/storage", "odd")}, unread: "the storages of node pve2"},
		"a local storage doesn't answer": {
			change: []func(*readFakePVE){fail("/nodes/pve2/storage/local-lvm/content")}, unread: "storage local-lvm on node pve2 (HTTP 500)",
		},
		"a storage isn't active": {
			change: []func(*readFakePVE){set("/nodes/pve2/storage", []interface{}{storageEntry("zfs", "images", 0, 1, 0)})},
			unread: "storage zfs on node pve2 (not active)",
		},
		"a shared storage answers on the other node": {change: []func(*readFakePVE){fail("/nodes/pve1/storage/nfs/content")}},
		"a shared storage answers on no node": {
			change: []func(*readFakePVE){fail("/nodes/pve1/storage/nfs/content"), fail("/nodes/pve2/storage/nfs/content")},
			unread: "storage nfs on node pve2 (HTTP 500)",
		},
		"a storage that the node doesn't have": {
			change: []func(*readFakePVE){set("/nodes/pve2/storage", []interface{}{storageEntry("local-lvm", "images", 0, 0, 0)})},
		},
		"a disk, and a node that is offline": {
			change: []func(*readFakePVE){nodes("offline"), disk("scsi1", "nfs:vm-100-disk-1")},
			found:  []string{"nfs:vm-100-disk-1"}, unread: "node pve2 (offline)",
		},
		"the config doesn't answer": {change: []func(*readFakePVE){fail("/nodes/pve1/qemu/100/config")}, unread: "100"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := findDataFake()
			for _, change := range tc.change {
				change(fake)
			}

			storage := &StorageManager{client: newReadTestManager(fake, "pve1").client}
			found, err := storage.FindDataVolumes(context.Background(), "100", "scsi1", "ocfpdata")

			if !slices.Equal(found, tc.found) {
				t.Errorf("found %v, want %v", found, tc.found)
			}

			switch {
			case tc.unread == "" && err != nil:
				t.Errorf("error = %v, want none", err)
			case tc.unread != "" && (err == nil || !strings.Contains(err.Error(), tc.unread)):
				t.Errorf("error = %v, want one that names %s", err, tc.unread)
			case err != nil && strings.Contains(err.Error(), "SECRET123"):
				t.Errorf("error %q repeats the provider's text", err)
			}
		})
	}
}
