package bootstrap_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

func newClusterArtifacts(t *testing.T, provider string, st cpi.StorageManager, offline ...[]string) (*bootstrap.Manager, *clusterCompute) {
	t.Helper()

	compute := &clusterCompute{fakeComputeEnhanced: newFakeComputeEnhanced(), offline: offline}
	compute.pveFilters = true
	manager, _, _ := newArtifactsOrderManagerOn(t, provider, "", st, compute)

	return manager, compute
}

// A second artifacts VM would take the address of the first. Bootstrap would
// have to guess the access keys of the first, so it doesn't take it either.
func TestCreateArtifactsStopsOnAVMThatIsNotRecorded(t *testing.T) {
	t.Parallel()

	own := pveTagged(map[string]string{"bloc": "prod", "managed-by": "ocfp"})
	named := func(id string, tags map[string]string) *cpi.Instance {
		return &cpi.Instance{ID: id, Name: "prod-artifacts", AvailabilityZone: "pve3", Tags: tags}
	}
	found := []string{"VM 300 on node pve3", "prod.json", "artifacts.prod-artifacts", "stops before it makes anything", "access keys",
		"put back a state file", "whose VM it is", "what its disks hold"}

	cases := map[string]struct {
		vms     []*cpi.Instance
		offline []string
		unread  error
		badDisk bool
		says    []string
	}{
		"a tagged one":               {vms: []*cpi.Instance{named("300", own)}, says: found},
		"an untagged one":            {vms: []*cpi.Instance{named("300", nil)}, says: found},
		"one, with a node offline":   {vms: []*cpi.Instance{named("300", own)}, offline: []string{"pve2"}, says: found},
		"one, before the placement":  {vms: []*cpi.Instance{named("300", own)}, badDisk: true, says: found},
		"two":                        {vms: []*cpi.Instance{named("300", own), named("301", own)}, says: []string{"multiple instances named prod-artifacts"}},
		"none, with a node offline":  {offline: []string{"pve2"}, says: []string{"pve2", "stops before it makes a VM named prod-artifacts"}},
		"none, and a node is silent": {unread: errors.New("could not list the VMs of node pve2"), says: []string{"node pve2", "prod-artifacts"}},
		"another's, and a node is off": {
			vms:     []*cpi.Instance{named("300", pveTagged(map[string]string{"bloc": "other", "managed-by": "ocfp"}))},
			offline: []string{"pve2"}, says: []string{"pve2"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// The placement stops on a bad disk, so its error would show that
			// the VM was looked for too late.
			st := &recordedStorage{getErr: volumeNotFound()}
			st.attachErr = errors.New("the run went on to the disk")
			manager, compute := newClusterArtifacts(t, "pve", st, tc.offline)
			if tc.badDisk {
				recordVolume(t, manager.StateManager(), "prod-artifacts-data", "artifacts-data")
			}

			compute.unread = tc.unread
			for _, vm := range tc.vms {
				compute.instances[vm.ID] = vm
			}

			err := manager.CreateArtifacts(context.Background())
			stoppedBeforeTheVM(t, err, compute.fakeComputeEnhanced, &st.dataVolStorage, tc.says)

			if record, _ := manager.StateManager().GetResource("artifacts", "prod-artifacts"); record != nil {
				t.Errorf("bootstrap recorded VM %v by itself", record.Properties["vm_id"])
			}
		})
	}
}

// The new VM's disk is looked for before one is made. The attachment fails
// here so that the run ends before it waits for the VM.
func TestCreateArtifactsMakesOneWhenEveryNodeWasRead(t *testing.T) {
	t.Parallel()

	st := &clusterStorage{}
	st.attachErr = errors.New("stop here")
	manager, compute := newClusterArtifacts(t, "pve", st)

	if err := manager.CreateArtifacts(context.Background()); !errors.Is(err, st.attachErr) {
		t.Fatalf("error = %v, want the failed attachment", err)
	}

	if compute.lastReq == nil || compute.reads == 0 || !st.called("CreateVolume") {
		t.Errorf("made a VM %v after %d complete listings, and then %v", compute.lastReq != nil, compute.reads, st.calls)
	}

	if len(st.asked) != 3 || !slices.Equal(st.asked[1:], []string{"scsi1", "ocfpartifacts"}) {
		t.Errorf("looked for %v", st.asked)
	}
}

// The clouds are asked in the same way as Proxmox, with the listing they have.
func TestCreateArtifactsStopsOnAnUnrecordedVMInACloud(t *testing.T) {
	t.Parallel()

	for _, provider := range []string{"aws", "azure", "gcp", "stackit", "STACKIT"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()

			st := &recordedStorage{}
			st.attachErr = errors.New("the run went on to the disk")
			manager, compute, _ := newArtifactsOrderManagerOn(t, provider, "", st)
			compute.instances["vm-1"] = &cpi.Instance{
				ID: "vm-1", Name: "prod-artifacts", AvailabilityZone: "eu01-1", State: cpi.ResourceStateStopped,
				Tags: map[string]string{"bloc": "prod", "managed-by": "ocfp"},
			}

			err := manager.CreateArtifacts(context.Background())
			stoppedBeforeTheVM(t, err, compute, &st.dataVolStorage, []string{
				"VM vm-1 in zone eu01-1", "artifacts.prod-artifacts", "stops before it makes anything", "whose VM it is",
			})
		})
	}
}

func TestCreateArtifactsStopsWhenACloudCannotListItsVMs(t *testing.T) {
	t.Parallel()

	st := &recordedStorage{}
	manager, compute, _ := newArtifactsOrderManagerOn(t, "stackit", "", st)
	compute.listErr = errors.New("the listing failed")

	err := manager.CreateArtifacts(context.Background())
	stoppedBeforeTheVM(t, err, compute, &st.dataVolStorage, []string{"the listing failed", "stops before it makes a VM named prod-artifacts"})
}

// A run that stopped right after it made the disk has recorded the VM and not
// the disk.
func TestArtifactsDataDiskWithoutARecordStopsBootstrap(t *testing.T) {
	t.Parallel()

	const disk = "nfs-data:300/vm-300-disk-1.qcow2"

	unread := errors.New("storage nfs-data on node pve2 (timeout)")
	cases := map[string]struct {
		found  []string
		unread error
		says   []string
	}{
		"a disk":                    {found: []string{disk}, says: []string{disk, "block_volume.prod-artifacts-data", `role "artifacts-data" and preserve true`, "to another VM"}},
		"a storage that isn't read": {unread: unread, says: []string{"storage nfs-data on node pve2"}},
		"nothing":                   {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := &clusterStorage{found: tc.found, unread: tc.unread}
			manager, _ := newClusterArtifacts(t, "pve", st)

			err := manager.StateManager().AddResource(&state.Resource{
				ID: "prod-artifacts", Type: "artifacts", Name: "prod-artifacts", State: "active",
				Properties: map[string]interface{}{"vm_id": "300", "attachment_pending": true},
			})
			if err != nil {
				t.Fatal(err)
			}

			err = manager.CreateArtifacts(context.Background())

			if tc.says == nil {
				if err != nil || !slices.Equal(st.calls, []string{"CreateVolume", "AttachVolume"}) {
					t.Errorf("calls = %v, error %v, want a new disk", st.calls, err)
				}

				return
			}

			if err == nil {
				t.Fatal("bootstrap went on without knowing that the VM has no data disk")
			}

			for _, want := range append(tc.says, "VM 300", "stops before it makes a disk") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should say %q", err, want)
				}
			}

			if strings.Contains(strings.ToLower(err.Error()), "delet") {
				t.Errorf("error %q speaks of deleting", err)
			}

			if st.called("CreateVolume") || st.called("AttachVolume") {
				t.Errorf("bootstrap changed disks: %v", st.calls)
			}
		})
	}
}
