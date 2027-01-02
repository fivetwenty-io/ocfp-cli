package commands_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// serialCloud is keptCloud on a provider that finds a disk by its serial.
type serialCloud struct {
	*keptCloud

	// serials maps "<guest>/<serial>" to the volume the guest holds there.
	serials map[string]string
	readErr error
	getErr  error

	// proved lists the guests whose serials were read with an expectation.
	proved []string
}

type serialStorage struct {
	*keptStorage

	cloud *serialCloud
}

//nolint:ireturn
func (c *serialCloud) StorageManager() cpi.StorageManager {
	return &serialStorage{keptStorage: &keptStorage{nukeStorage: c.storage, cloud: c.keptCloud}, cloud: c}
}

func (s *serialStorage) GetVolume(ctx context.Context, id string) (*cpi.Volume, error) {
	if s.cloud.getErr != nil {
		return nil, s.cloud.getErr
	}

	return s.nukeStorage.GetVolume(ctx, id)
}

func (s *serialStorage) VolumeBySerial(ctx context.Context, instanceID, serial string) (string, bool, error) {
	if want, ok := cpi.GuestExpectedByID(ctx, instanceID); ok {
		s.cloud.proved = append(s.cloud.proved, want.Name+" of "+want.Bloc)
	}

	if s.cloud.readErr != nil {
		return "", false, s.cloud.readErr
	}

	volume, found := s.cloud.serials[instanceID+"/"+serial]

	return volume, found, nil
}

// A state that still holds a kept disk's old ID matches nothing on the guest,
// so the guest is asked what it holds under ocfp's serials before it goes.
func TestTeardownKeepsAGuestWithADiskTheStateDoesNotKnow(t *testing.T) {
	const (
		renamed = "vmdata:vm-20000-disk-7"
		guest   = keptBastion
	)

	record := func(id string, preserve interface{}) *state.Resource {
		properties := map[string]interface{}{"vm_id": "100"}
		if preserve != nil {
			properties["preserve"] = preserve
		}

		return &state.Resource{Type: state.ResourceTypeVolume, Name: keptBloc + "-bastion-data", ID: id, Properties: properties}
	}

	stale := record("vmdata:vm-100-disk-0", true)

	for _, tc := range []struct {
		name    string
		records []*state.Resource
		// synced is a record as state sync writes it, keyed by the bare ID.
		synced  *state.Resource
		serials map[string]string
		readErr error
		stays   bool
		says    string
	}{
		{name: "the bastion's serial", records: []*state.Resource{stale},
			serials: map[string]string{guest + "/ocfpdata": renamed}, stays: true, says: "the state doesn't know"},
		{name: "the artifacts serial", records: []*state.Resource{stale},
			serials: map[string]string{guest + "/ocfpartifacts": renamed}, stays: true, says: "the state doesn't know"},
		{name: "only a synced record", records: []*state.Resource{stale},
			synced:  &state.Resource{Type: state.ResourceTypeVolume, Name: renamed, ID: renamed},
			serials: map[string]string{guest + "/ocfpdata": renamed}, stays: true, says: "the state doesn't know"},
		{name: "a record without the preserve mark", records: []*state.Resource{record(renamed, nil)},
			serials: map[string]string{guest + "/ocfpdata": renamed}},
		{name: "a failed read", records: []*state.Resource{stale}, readErr: errors.New("403 forbidden"),
			stays: true, says: "403 forbidden"},
		{name: "no such disk", records: []*state.Resource{stale}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateManager, err := state.NewManager(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			if _, err = stateManager.Load(keptBloc); err != nil {
				t.Fatal(err)
			}

			for _, resource := range tc.records {
				if err = stateManager.AddResource(resource); err != nil {
					t.Fatal(err)
				}
			}

			if tc.synced != nil {
				stateManager.Current().Resources[tc.synced.ID] = tc.synced
			}

			cloud := &serialCloud{keptCloud: &keptCloud{nukeProvider: newNukeFixture()}, serials: tc.serials, readErr: tc.readErr}
			manager := commands.NewTeardownManager(&config.Config{Name: keptBloc, Provider: "pve"}, cloud, stateManager,
				&commands.TeardownOptions{BlocName: keptBloc, Force: true})

			_ = keptStdout(t, func() {
				err = manager.DeleteResource(context.Background(),
					&commands.ResourceToDelete{Type: "instance", ID: guest, Name: keptBloc + "-bastion"})
			})

			if tc.stays != (err != nil) || tc.stays != (len(cloud.compute.deleted) == 0) {
				t.Fatalf("err=%v, deleted guests %v", err, cloud.compute.deleted)
			}

			if len(cloud.detached) != 0 {
				t.Errorf("detached %v", cloud.detached)
			}

			if tc.stays && (!strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), guest)) {
				t.Errorf("the refusal: %v", err)
			}

			if tc.says == "the state doesn't know" && !strings.Contains(err.Error(), renamed) {
				t.Errorf("the refusal doesn't name the disk: %v", err)
			}
		})
	}
}

// A disk this run took off a guest is no reason to keep the guest.
func TestTeardownDeletesAGuestAfterItTookItsDiskOff(t *testing.T) {
	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load(keptBloc); err != nil {
		t.Fatal(err)
	}

	err = stateManager.AddResource(&state.Resource{
		Type: state.ResourceTypeVolume, Name: keptBloc + "-bastion-data", ID: keptVolume,
		Properties: map[string]interface{}{"preserve": true, "vm_id": keptBastion},
	})
	if err != nil {
		t.Fatal(err)
	}

	cloud := &serialCloud{
		keptCloud: &keptCloud{nukeProvider: newNukeFixture()},
		serials:   map[string]string{keptBastion + "/ocfpdata": keptVolume},
	}
	manager := commands.NewTeardownManager(&config.Config{Name: keptBloc, Provider: "pve"}, cloud, stateManager,
		&commands.TeardownOptions{BlocName: keptBloc, Force: true})

	_ = keptStdout(t, func() {
		err = manager.DeleteResource(context.Background(),
			&commands.ResourceToDelete{Type: "instance", ID: keptBastion, Name: keptBloc + "-bastion"})
	})

	if err != nil || len(cloud.detached) != 1 || len(cloud.compute.deleted) != 1 {
		t.Fatalf("err=%v, detached %v, deleted guests %v", err, cloud.detached, cloud.compute.deleted)
	}

	// A VM that moved is read only once it is proved to be the planned one.
	if want := keptBloc + "-bastion of " + keptBloc; !slices.Contains(cloud.proved, want) {
		t.Errorf("serials were read expecting %v, want %s", cloud.proved, want)
	}
}

// newSerialManager builds a manager whose state holds records, over a cloud
// where 20000 holds serials.
func newSerialManager(t *testing.T, serials map[string]string, records ...*state.Resource) (*commands.TeardownManager, *serialCloud) {
	t.Helper()

	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load(keptBloc); err != nil {
		t.Fatal(err)
	}

	for _, resource := range records {
		if err = stateManager.AddResource(resource); err != nil {
			t.Fatal(err)
		}
	}

	cloud := &serialCloud{keptCloud: &keptCloud{nukeProvider: newNukeFixture()}, serials: serials}
	manager := commands.NewTeardownManager(&config.Config{Name: keptBloc, Provider: "pve"}, cloud, stateManager,
		&commands.TeardownOptions{BlocName: keptBloc, Nuke: true, Volumes: true, Force: true})

	return manager, cloud
}

func volumeRecord(name, id string, preserve bool) *state.Resource {
	return &state.Resource{
		Type: state.ResourceTypeVolume, Name: keptBloc + "-" + name, ID: id,
		Properties: map[string]interface{}{"preserve": preserve},
	}
}

// A volume can name a guest that stays, and be the data disk that the state
// holds an old ID for.
func TestTeardownKeepsAnUnrecordedDiskThatHasAnOcfpSerial(t *testing.T) {
	const onGuest = "vmdata:vm-20000-disk-7"

	kept := volumeRecord("bastion-data", keptVolume, true)
	serial := map[string]string{keptBastion + "/ocfpartifacts": onGuest}

	for _, tc := range []struct {
		name    string
		id      string
		records []*state.Resource
		serials map[string]string
		readErr error
		refused bool
	}{
		{name: "the serial matches", id: onGuest, records: []*state.Resource{kept}, serials: serial, refused: true},
		{name: "the serials can't be read", id: onGuest, records: []*state.Resource{kept}, readErr: errors.New("403"), refused: true},
		{name: "a record without the mark names it", id: onGuest, serials: serial,
			records: []*state.Resource{kept, volumeRecord("artifacts-data", onGuest, false)}},
		{name: "the guest holds no such disk", id: onGuest, records: []*state.Resource{kept}},
		{name: "the guest is gone", id: "vmdata:vm-999-disk-0", records: []*state.Resource{kept}, readErr: errors.New("no config")},
		{name: "the volume names no guest", id: "vmdata:orphan-disk", records: []*state.Resource{kept}, serials: serial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, cloud := newSerialManager(t, tc.serials, tc.records...)
			cloud.readErr = tc.readErr

			err := manager.DeleteResource(context.Background(), &commands.ResourceToDelete{Type: "volume", ID: tc.id})

			if tc.refused != (err != nil) || tc.refused == (len(cloud.storage.deleted) == 1) {
				t.Fatalf("err=%v, deleted %v", err, cloud.storage.deleted)
			}
		})
	}
}

// A kept record whose disk the provider doesn't show may stand for any disk
// that the state doesn't know.
func TestTeardownDeletesNoUnknownVolumeWhileAKeptRecordIsUnplaced(t *testing.T) {
	const lost = "vmdata:vm-100-disk-0"

	for _, tc := range []struct {
		name    string
		kept    string
		id      string
		getErr  error
		refused bool
	}{
		{name: "not found", kept: lost, id: "vmdata:orphan-disk", refused: true},
		{name: "not read", kept: keptVolume, id: "vmdata:orphan-disk", getErr: errors.New("403"), refused: true},
		{name: "a volume with a record of its own", kept: lost, id: "vmdata:vm-20001-disk-1"},
		{name: "every kept record found", kept: keptVolume, id: "vmdata:orphan-disk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, cloud := newSerialManager(t, nil,
				volumeRecord("bastion-data", tc.kept, true),
				volumeRecord("scratch", "vmdata:vm-20001-disk-1", false))
			cloud.getErr = tc.getErr

			err := manager.DeleteResource(context.Background(), &commands.ResourceToDelete{Type: "volume", ID: tc.id})

			if tc.refused != (err != nil) || tc.refused == (len(cloud.storage.deleted) == 1) {
				t.Fatalf("err=%v, deleted %v", err, cloud.storage.deleted)
			}

			if tc.refused && (!strings.Contains(err.Error(), tc.kept) ||
				!strings.Contains(err.Error(), "block_volume."+keptBloc+"-bastion-data")) {
				t.Errorf("the refusal doesn't name the record: %v", err)
			}
		})
	}
}
