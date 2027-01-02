package bootstrap_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// clusterStorage is a provider whose volumes carry no tags, as on Proxmox VE.
type clusterStorage struct {
	dataVolStorage

	found  []string
	unread error
	asked  []string
}

func (c *clusterStorage) FindDataVolumes(_ context.Context, instanceID, slot, serial string) ([]string, error) {
	c.asked = []string{instanceID, slot, serial}

	return c.found, c.unread
}

// A second data disk would hide the first one and the homes that are on it,
// and a disk that only looks like the bastion's isn't ours to take.
func TestBastionDataDiskWithoutARecordStopsBootstrap(t *testing.T) {
	t.Parallel()

	const disk, other = "nfs-data:100/vm-100-data.qcow2", "local-lvm:vm-100-disk-3"

	unread := errors.New("storage nfs-data on node pve2 (timeout)")
	cases := map[string]struct {
		found  []string
		unread error
		says   []string
	}{
		"one disk":                     {found: []string{disk}, says: []string{disk, "prod.json", "block_volume.prod-bastion-data"}},
		"two disks":                    {found: []string{disk, other}, says: []string{disk, other}},
		"a storage that isn't read":    {unread: unread, says: []string{"storage nfs-data on node pve2"}},
		"a disk and an unread storage": {found: []string{disk}, unread: unread, says: []string{disk, "storage nfs-data on node pve2"}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := &clusterStorage{found: tc.found, unread: tc.unread}
			manager, sm := newDataVolManager(t, st)

			err := manager.EnsureBastionDataVolume(context.Background())
			if err == nil {
				t.Fatal("bootstrap went on without knowing that the bastion has no data disk")
			}

			for _, want := range append(tc.says, "VM 100", "stops before it makes a disk") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should say %q", err, want)
				}
			}

			if st.called("CreateVolume") || st.called("AttachVolume") {
				t.Errorf("bootstrap changed disks: %v", st.calls)
			}

			if record, _ := sm.GetResource(state.ResourceTypeVolume, "prod-bastion-data"); record != nil {
				t.Errorf("bootstrap recorded %s by itself", record.ID)
			}
		})
	}
}

func TestBastionDataDiskIsMadeWhenNoneIsFound(t *testing.T) {
	t.Parallel()

	st := &clusterStorage{}
	manager, _ := newDataVolManager(t, st)

	if err := manager.EnsureBastionDataVolume(context.Background()); err != nil {
		t.Fatal(err)
	}

	if want := []string{"CreateVolume", "AttachVolume"}; !slices.Equal(st.calls, want) {
		t.Errorf("calls = %v, want %v", st.calls, want)
	}

	if want := []string{"100", "scsi1", "ocfpdata"}; !slices.Equal(st.asked, want) {
		t.Errorf("looked for %v, want %v", st.asked, want)
	}
}

// A recorded disk is known, so nothing looks for another.
func TestRecordedBastionDataDiskIsNotLookedFor(t *testing.T) {
	t.Parallel()

	st := &clusterStorage{unread: errors.New("a node is offline")}
	manager, sm := newDataVolManager(t, st)
	recordVolume(t, sm, "prod-bastion-data", "bastion-data")

	if err := manager.EnsureBastionDataVolume(context.Background()); err != nil {
		t.Fatal(err)
	}

	if st.asked != nil || !slices.Equal(st.calls, []string{"AttachVolume"}) {
		t.Errorf("calls = %v, looked for %v", st.calls, st.asked)
	}
}
