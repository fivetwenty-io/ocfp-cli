package pve

import (
	"context"
	"testing"
)

func TestVolumeSlot(t *testing.T) {
	t.Parallel()

	fake := &readFakePVE{
		fakePVEClient: fakePVEClient{getResponses: map[string]interface{}{
			"/nodes/pve1/qemu/100/status/current": map[string]interface{}{"status": "stopped"},
			"/nodes/pve1/qemu/100/config": map[string]interface{}{
				"scsi0": "data:vm-100-disk-0,size=8G",
				"scsi1": "data:vm-100-disk-1,serial=ocfpdata,size=64G",
			},
		}},
		errs: map[string]error{},
	}
	storage := &StorageManager{client: &Client{config: &Config{Node: "pve1"}, pveClient: fake}}

	slot, ok := storage.VolumeSlot(context.Background(), "100", "data:vm-100-disk-1")
	if !ok || slot != "scsi1" {
		t.Errorf("VolumeSlot = %q, %v, want scsi1", slot, ok)
	}

	if slot, ok = storage.VolumeSlot(context.Background(), "100", "data:vm-100-disk-2"); ok {
		t.Errorf("VolumeSlot found %q for a disk the guest doesn't hold", slot)
	}

	if slot, ok = storage.VolumeSlot(context.Background(), "101", "data:vm-100-disk-1"); ok {
		t.Errorf("VolumeSlot found %q in a configuration it couldn't read", slot)
	}
}

func TestVolumeSlotFollowsAMovedVM(t *testing.T) {
	t.Parallel()

	fake := movedDisks("lab-bastion", labMarks)
	delete(fake.getResponses, "/nodes/pve1/qemu/100/config")

	slot, ok := movedStorage(fake).VolumeSlot(expectBastion(), "100", movedVolume)
	if !ok || slot != "scsi1" {
		t.Errorf("VolumeSlot of a moved VM = %q, %v, want scsi1", slot, ok)
	}

	fake = movedDisks("another", "")

	if slot, ok = movedStorage(fake).VolumeSlot(expectBastion(), "100", movedVolume); ok {
		t.Errorf("VolumeSlot found %q on a VM that isn't the one expected", slot)
	}
}
