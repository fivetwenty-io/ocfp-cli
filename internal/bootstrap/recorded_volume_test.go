package bootstrap_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

const recordedID = "local-lvm-data:vm-100-disk-1"

// recordedStorage answers for one recorded volume.
type recordedStorage struct {
	dataVolStorage

	got    *cpi.Volume
	getErr error
}

func (r *recordedStorage) GetVolume(_ context.Context, _ string) (*cpi.Volume, error) {
	r.calls = append(r.calls, "GetVolume")

	return r.got, r.getErr
}

// nodeStorage is a provider whose volumes sit on nodes.
type nodeStorage struct {
	dataVolStorage

	location *cpi.VolumeLocation
	locErr   error
}

func (n *nodeStorage) LocateVolume(_ context.Context, _ string) (*cpi.VolumeLocation, error) {
	return n.location, n.locErr
}

func volumeNotFound() error {
	return &cpi.ProviderError{Provider: "fake", Code: "NotFound", Message: "no such volume"}
}

// newRecordedBastion builds a bloc with no bastion and a recorded data disk,
// which is what a teardown that kept the disk leaves behind.
func newRecordedBastion(t *testing.T, st cpi.StorageManager) (*bootstrap.Manager, *fakeComputeEnhanced) {
	t.Helper()

	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load("prod"); err != nil {
		t.Fatal(err)
	}

	setupBastionPrerequisites(t, stateManager)
	recordVolume(t, stateManager, "prod-bastion-data", "bastion-data")

	cfg := createComputeTestConfig()
	cfg.Bastion.Data = config.BastionDataConfig{
		Enabled: true, DiskSizeGiB: 64, StoragePool: "local-lvm-data",
		Filesystem: config.BastionFilesystemExt4, Mountpoint: "/data",
	}

	compute := newFakeComputeEnhanced()
	provider := &fakeProvWithStorage{n: &fakeNet{}, c: compute, s: st}

	return bootstrap.NewManager(cfg, provider, stateManager, &bootstrap.Options{
		BlocName: "prod", Provider: "stackit", Region: "eu01", Yes: true,
	}), compute
}

func recordVolume(t *testing.T, sm *state.Manager, name, role string) {
	t.Helper()

	err := sm.AddResource(&state.Resource{
		ID: recordedID, Type: state.ResourceTypeVolume, Name: name, State: "active",
		Properties: map[string]interface{}{"role": role, "preserve": true},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// stoppedBeforeTheVM checks that bootstrap made neither a VM nor a disk.
func stoppedBeforeTheVM(t *testing.T, err error, compute *fakeComputeEnhanced, st *dataVolStorage, says []string) {
	t.Helper()

	if err == nil {
		t.Fatal("bootstrap went on with a recorded volume it can't use")
	}

	for _, want := range says {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should say %q", err, want)
		}
	}

	// What bootstrap finds may not be the bloc's, or may hold its data.
	if strings.Contains(strings.ToLower(err.Error()), "delet") {
		t.Errorf("error %q speaks of deleting", err)
	}

	if compute.lastReq != nil {
		t.Error("a VM was made")
	}

	if st.called("CreateVolume") {
		t.Error("a disk was made")
	}
}

func TestBootstrapStopsOnARecordedVolumeItCannotUse(t *testing.T) {
	t.Parallel()

	key := "block_volume.prod-bastion-data"
	cases := map[string]struct {
		got     *cpi.Volume
		getErr  error
		listed  []*cpi.Volume
		listErr error
		says    []string
		never   string
	}{
		"gone": {
			getErr: volumeNotFound(),
			says:   []string{recordedID, "doesn't exist", "prod.json", key, "remove that record"},
		},
		"unreadable, with 404 in its text": {
			getErr: errors.New("dial: 404 page not found"),
			says:   []string{recordedID, "isn't known"},
			never:  "remove",
		},
		"no answer": {
			says:  []string{recordedID, "isn't known"},
			never: "remove",
		},
		"not found here, and the listing fails": {
			getErr:  volumeNotFound(),
			listErr: errors.New("listing refused"),
			says:    []string{recordedID, "isn't known"},
			never:   "remove",
		},
		"not found here, and listed in another zone": {
			getErr: volumeNotFound(),
			listed: []*cpi.Volume{{ID: recordedID, Zone: "eu01-2"}},
			says:   []string{recordedID, "eu01-2", "eu01-1"},
			never:  "remove",
		},
		"in another zone": {
			got:   &cpi.Volume{ID: recordedID, Zone: "eu01-2"},
			says:  []string{recordedID, "eu01-2", "eu01-1"},
			never: "remove",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := &recordedStorage{got: tc.got, getErr: tc.getErr}
			st.volumes, st.listErr = tc.listed, tc.listErr

			manager, compute := newRecordedBastion(t, st)
			err := manager.CreateBastion(context.Background())
			stoppedBeforeTheVM(t, err, compute, &st.dataVolStorage, tc.says)

			if err != nil && tc.never != "" && strings.Contains(err.Error(), tc.never) {
				t.Errorf("error %q should not say %q", err, tc.never)
			}
		})
	}
}

func TestBootstrapMakesTheBastionWhenItsVolumeIsInTheZone(t *testing.T) {
	t.Parallel()

	st := &recordedStorage{got: &cpi.Volume{ID: recordedID, Zone: "eu01-1"}}
	manager, compute := newRecordedBastion(t, st)

	if err := manager.CreateBastion(context.Background()); err != nil {
		t.Fatal(err)
	}

	if compute.lastReq == nil {
		t.Fatal("no VM was made")
	}
}

func TestBootstrapChecksTheNodeOfARecordedVolume(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		location *cpi.VolumeLocation
		locErr   error
		says     []string // empty means the VM is made
	}{
		"on the new VM's node": {location: &cpi.VolumeLocation{Nodes: []string{"pve1"}, NewVMNode: "pve1", Usable: true}},
		"on another node": {
			location: &cpi.VolumeLocation{Nodes: []string{"pve2"}, NewVMNode: "pve1"},
			says:     []string{recordedID, "on node pve2", "on node pve1"},
		},
		"on one node of several, and none is named": {
			location: &cpi.VolumeLocation{Nodes: []string{"pve2"}},
			says:     []string{recordedID, "on node pve2", "names no node", "Set the region to one of"},
		},
		"on no node": {
			location: &cpi.VolumeLocation{NewVMNode: "pve1"},
			says:     []string{recordedID, "doesn't exist", "block_volume.prod-bastion-data", "pvesm list local-lvm-data"},
		},
		"unreadable": {
			locErr: errors.New("node pve2 didn't answer"),
			says:   []string{recordedID, "isn't known", "node pve2", "pvesm list local-lvm-data"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := &nodeStorage{location: tc.location, locErr: tc.locErr}
			manager, compute := newRecordedBastion(t, st)
			err := manager.CreateBastion(context.Background())

			if len(tc.says) > 0 {
				stoppedBeforeTheVM(t, err, compute, &st.dataVolStorage, tc.says)

				return
			}

			if err != nil || compute.lastReq == nil {
				t.Fatalf("the VM should be made: %v", err)
			}
		})
	}
}

func TestBootstrapStopsBeforeTheArtifactsVMWhenItsVolumeIsGone(t *testing.T) {
	t.Parallel()

	st := &recordedStorage{getErr: volumeNotFound()}
	manager, compute, _ := newArtifactsOrderManager(t, st)
	recordVolume(t, manager.StateManager(), "prod-artifacts-data", "artifacts-data")

	err := manager.CreateArtifacts(context.Background())
	stoppedBeforeTheVM(t, err, compute, &st.dataVolStorage,
		[]string{recordedID, "doesn't exist", "block_volume.prod-artifacts-data", "remove that record"})
}
