package pve

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// wrotePut reports whether any recorded PUT targeted path and carried key set
// to want. Tests use it to assert a config write happened without pinning the
// order of the other writes around it.
func (f *fakePVEClient) wrotePut(path, key string, want interface{}) bool {
	for _, call := range f.putParams {
		if call.Path != path {
			continue
		}

		if got, ok := call.Params[key]; ok && got == want {
			return true
		}
	}

	return false
}

// TestDetachVolumeClearsProtectionFirst covers the other operation PVE gates
// on the protection flag.
//
// A detach is two drive removals: `delete: scsiN` moves the volume into an
// unusedN slot, and a second `delete: unusedN` clears that. Both are refused
// on a protected guest ("can't remove drive", "can't remove unused disk").
//
// The volume here belongs to VM 30000. Proxmox makes no unusedN entry for a
// volume of another VM, so this detach leaves the volume alone.
func TestDetachVolumeClearsProtectionFirst(t *testing.T) {
	t.Parallel()

	const (
		volID  = "local-lvm:vm-30000-data"
		config = "/nodes/pve1/qemu/20000/config"
	)

	fake := &fakePVEClient{
		getResponses: map[string]interface{}{
			config: map[string]interface{}{
				"scsi1": volID + ",serial=ocfpdata",
			},
			"/nodes/pve1/qemu/20000/status/current": map[string]interface{}{"status": "stopped"},
		},
	}

	manager := &StorageManager{client: &Client{
		config:    &Config{Node: "pve1", DefaultStorage: "local-lvm"},
		pveClient: fake,
	}}

	err := manager.DetachVolume(context.Background(), volID, "20000")
	if err != nil {
		t.Fatalf("DetachVolume: %v", err)
	}

	if !fake.wrotePut(config, pveKeyProtection, 0) {
		t.Errorf("detach must clear protection first, PUTs: %v", fake.putParams)
	}

	if !fake.wrotePut(config, "delete", "scsi1") {
		t.Errorf("detach must remove the drive from its slot, PUTs: %v", fake.putParams)
	}
}

// Proxmox frees a volume when the VM that owns it loses its unusedN entry, and
// a detach removes that entry. So a detach of a VM's own disk deletes the disk.
func TestDetachVolumeRefusesToDeleteTheDisk(t *testing.T) {
	t.Parallel()

	const config = "/nodes/pve1/qemu/100/config"

	for name, c := range map[string]struct {
		volume  string
		refused bool
	}{
		"its own":                             {"local-lvm:vm-100-data", true},
		"its own in a folder":                 {"nfs:100/vm-100-disk-0.raw", true},
		"its own as a template":               {"local-zfs:base-100-disk-0", true},
		"its own linked clone":                {"local-zfs:base-9000-disk-0/vm-100-disk-0", true},
		"its own linked clone in a folder":    {"nfs:9000/base-9000-disk-0.qcow2/100/vm-100-disk-0.qcow2", true},
		"its own folder, another VM's name":   {"nfs:100/vm-900-disk-0.raw", true},
		"its own name, another VM's folder":   {"nfs:900/vm-100-disk-0.raw", true},
		"its own folder, a name without a VM": {"nfs:100/data.raw", true},
		"a name without a VM":                 {"local-lvm:data", true},
		"a name that only holds a VMID":       {"local-lvm:old-vm-900-data", true},
		"a path":                              {"/dev/disk/by-id/ata-1", true},
		"another VM's":                        {"local-lvm:vm-900-data", false},
		"a VM's whose ID starts the same":     {"local-lvm:vm-1001-data", false},
		"another VM's in a folder":            {"nfs:900/vm-900-disk-0.raw", false},
		"another VM's clone of its template":  {"local-zfs:base-100-disk-0/vm-900-disk-0", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := &fakePVEClient{getResponses: map[string]interface{}{
				config:                                map[string]interface{}{"scsi1": c.volume + ",serial=ocfpdata", "protection": 1},
				"/nodes/pve1/qemu/100/status/current": map[string]interface{}{"status": "stopped"},
			}}

			manager := &StorageManager{client: &Client{
				config:    &Config{Node: "pve1", DefaultStorage: "local-lvm"},
				pveClient: fake,
			}}

			err := manager.DetachVolume(context.Background(), c.volume, "100")

			if !c.refused {
				if err != nil || !fake.wrotePut(config, "delete", "scsi1") {
					t.Errorf("the error is %v with the PUTs %v, want a detach", err, fake.putParams)
				}

				return
			}

			if !errors.Is(err, ErrDetachDeletesVolume) || !strings.Contains(err.Error(), c.volume) {
				t.Errorf("the error is %v, want ErrDetachDeletesVolume with the volume", err)
			}

			if fake.putCalls+fake.postCalls+fake.deleteCalls != 0 {
				t.Errorf("it changed something, and protection may be off: %v", fake.putParams)
			}
		})
	}
}
