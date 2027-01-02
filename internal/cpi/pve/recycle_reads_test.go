package pve

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestListEveryInstanceAndOfflineNamesTheOfflineNodes(t *testing.T) {
	t.Parallel()

	listed, offline, err := newReadTestManager(listEveryFake("offline"), "pve2").ListEveryInstanceAndOffline(context.Background(), nil)
	if err != nil || len(listed) != 1 || listed[0].ID != "102" || !slices.Equal(offline, []string{"pve1"}) {
		t.Errorf("the listing is %v, %v, %v, want VM 102 and the offline node pve1", listed, offline, err)
	}

	_, offline, err = newReadTestManager(listEveryFake("online"), "pve2").ListEveryInstanceAndOffline(context.Background(), nil)
	if err != nil || len(offline) != 0 {
		t.Errorf("with every node online the offline ones are %v, %v", offline, err)
	}

	_, _, err = newReadTestManager(listEveryFake("offline"), "pve1").ListEveryInstanceAndOffline(context.Background(), nil)
	if !errors.Is(err, ErrNodeNotListed) {
		t.Errorf("with the configured node offline the error is %v, want ErrNodeNotListed", err)
	}

	fake := listEveryFake("online")
	fake.errs["/nodes/pve1/qemu"] = pveAPIError(500, "no answer")

	_, _, err = newReadTestManager(fake, "pve2").ListEveryInstanceAndOffline(context.Background(), nil)
	if !errors.Is(err, ErrNodeNotListed) {
		t.Errorf("without an answer of pve1 the error is %v, want ErrNodeNotListed", err)
	}
}

func TestVolumeInSlotTellsAnEmptySlotFromAFailedRead(t *testing.T) {
	t.Parallel()

	m := movedStorage(movedDisks("lab-bastion", labMarks))

	for slot, want := range map[string]string{"scsi1": movedVolume, "scsi2": lentVolume, "scsi3": ""} {
		if volume, ok, err := m.VolumeInSlot(expectBastion(), "100", slot); err != nil || ok != (want != "") || volume != want {
			t.Errorf("slot %s has %q, %v, %v, want %q", slot, volume, ok, err, want)
		}
	}

	refused := errors.New("403 Permission check failed")

	for path, id := range map[string]string{onPVE1: "100", onPVE2Conf: "100", "": "not-a-vmid"} {
		fake := movedDisks("lab-bastion", labMarks)
		fake.errs[path] = refused

		if volume, ok, err := movedStorage(fake).VolumeInSlot(expectBastion(), id, "scsi1"); err == nil || ok || volume != "" {
			t.Errorf("without %q of %s: %q, %v, %v, want an error", path, id, volume, ok, err)
		}
	}
}

func TestInstanceLockTellsNoLockFromAFailedRead(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answer any
		want   string
		err    error
	}{
		"no lock":           {map[string]interface{}{"status": "stopped"}, "", nil},
		"a backup":          {map[string]interface{}{"status": "stopped", "lock": "backup"}, "backup", nil},
		"a lock of no text": {map[string]interface{}{"status": "stopped", "lock": 1}, "", ErrUnexpectedResponseType},
		"no status":         {map[string]interface{}{}, "", ErrUnexpectedResponseType},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := movedCluster("lab-bastion", labMarks)
			fake.getResponses[onPVE2] = c.answer

			if lock, err := movedManager(fake).InstanceLock(expectBastion(), "100"); !errors.Is(err, c.err) || lock != c.want {
				t.Errorf("the lock is %q, %v, want %q, %v", lock, err, c.want, c.err)
			}
		})
	}

	refused := errors.New("403 Permission check failed")

	for path, id := range map[string]string{onPVE1: "100", onPVE2: "100", "": "not-a-vmid"} {
		fake := movedCluster("lab-bastion", labMarks)
		fake.errs[path] = refused

		if lock, err := movedManager(fake).InstanceLock(expectBastion(), id); err == nil || lock != "" {
			t.Errorf("without %q of %s: %q, %v, want an error", path, id, lock, err)
		}
	}
}
