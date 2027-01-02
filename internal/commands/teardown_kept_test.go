package commands_test

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

const (
	keptBloc    = "ocfp-cf1-lab"
	keptBastion = "20000"
	keptVolume  = "vmdata:vm-20000-disk-0"
)

// keptCloud is the nuke fixture with disks that can be detached.
type keptCloud struct {
	*nukeProvider

	detachErr error
	deleteErr error
	detached  []string
}

type keptCompute struct {
	*nukeCompute

	cloud *keptCloud
}

type keptStorage struct {
	*nukeStorage

	cloud *keptCloud
}

//nolint:ireturn
func (c *keptCloud) ComputeManager() cpi.ComputeManager {
	return &keptCompute{nukeCompute: c.compute, cloud: c}
}

//nolint:ireturn
func (c *keptCloud) StorageManager() cpi.StorageManager {
	return &keptStorage{nukeStorage: c.storage, cloud: c}
}

// DeleteInstance fails once with deleteErr, when that is set.
func (c *keptCompute) DeleteInstance(ctx context.Context, id string) error {
	if err := c.cloud.deleteErr; err != nil {
		c.cloud.deleteErr = nil

		return err
	}

	return c.nukeCompute.DeleteInstance(ctx, id)
}

func (s *keptStorage) DetachVolume(_ context.Context, volumeID, instanceID string) error {
	s.cloud.detached = append(s.cloud.detached, instanceID+"/"+volumeID)

	return s.cloud.detachErr
}

func newKeptManager(t *testing.T, opts commands.TeardownOptions, preserve interface{}, owner string) (*commands.TeardownManager, *keptCloud, string) {
	t.Helper()

	dir := t.TempDir()

	stateManager, err := state.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load(keptBloc); err != nil {
		t.Fatal(err)
	}

	err = stateManager.AddResource(&state.Resource{
		Type: state.ResourceTypeVolume, Name: keptBloc + "-bastion-data", ID: keptVolume,
		Properties: map[string]interface{}{"preserve": preserve, "vm_id": owner},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err = stateManager.Save(); err != nil {
		t.Fatal(err)
	}

	cloud := &keptCloud{nukeProvider: newNukeFixture()}
	cloud.storage.byNodeStorage["pvenode1/vmdata"] = append(cloud.storage.byNodeStorage["pvenode1/vmdata"],
		&cpi.Volume{ID: "vmdata:vm-20001-disk-0", Name: "vmdata:vm-20001-disk-0", AttachedTo: "20001"})

	opts.BlocName = keptBloc
	cfg := &config.Config{Name: keptBloc, Provider: "pve"}

	return commands.NewTeardownManager(cfg, cloud, stateManager, &opts), cloud, dir
}

func keptRecordRemains(t *testing.T, dir string) bool {
	t.Helper()

	stateManager, err := state.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}

	loaded, err := stateManager.Load(keptBloc)
	if err != nil {
		t.Fatal(err)
	}

	for _, record := range loaded.Resources {
		if record.ID == keptVolume {
			return true
		}
	}

	return false
}

func keptStdout(t *testing.T, run func()) string {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	original := os.Stdout
	os.Stdout = writer

	defer func() { os.Stdout = original }()

	done := make(chan string)

	go func() {
		out, _ := io.ReadAll(reader)
		done <- string(out)
	}()

	run()

	_ = writer.Close()

	return <-done
}

func TestTeardownNeverPlansAKeptVolume(t *testing.T) {
	for _, tc := range []struct {
		name     string
		opts     commands.TeardownOptions
		preserve interface{}
	}{
		{"full", commands.TeardownOptions{}, true},
		{"force", commands.TeardownOptions{Force: true}, "true"},
		{"volumes only", commands.TeardownOptions{Volumes: true, Force: true}, true},
		{"nuke", commands.TeardownOptions{Nuke: true}, "TRUE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, _, _ := newKeptManager(t, tc.opts, tc.preserve, keptBastion)

			planned, err := manager.PrepareResourcesForTest(context.Background())
			if err != nil {
				t.Fatal(err)
			}

			if slices.Contains(resourceNames(planned), "volume:"+keptVolume) {
				t.Errorf("the plan deletes a kept disk: %v", resourceNames(planned))
			}
		})
	}
}

func TestTeardownRefusesToDeleteAKeptVolume(t *testing.T) {
	manager, cloud, _ := newKeptManager(t, commands.TeardownOptions{Force: true}, true, keptBastion)

	err := manager.DeleteResource(context.Background(),
		&commands.ResourceToDelete{Type: "volume", ID: keptVolume, Name: "anything"})
	if err == nil || len(cloud.storage.deleted) != 0 {
		t.Fatalf("err=%v, deleted %v", err, cloud.storage.deleted)
	}
}

func TestTeardownEndsWellWithOnlyAKeptDiskLeft(t *testing.T) {
	manager, cloud, dir := newKeptManager(t, commands.TeardownOptions{Nuke: true, Force: true}, true, keptBastion)

	var err error

	out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
	if err != nil {
		t.Fatalf("execute: %v\n%s", err, out)
	}

	if slices.Contains(cloud.storage.deleted, keptVolume) {
		t.Errorf("deleted the kept disk: %v", cloud.storage.deleted)
	}

	if !slices.Equal(cloud.detached, []string{keptBastion + "/" + keptVolume}) {
		t.Errorf("detached %v", cloud.detached)
	}

	if !strings.Contains(out, "Kept") || !strings.Contains(out, "detached from guest "+keptBastion) {
		t.Errorf("the run doesn't name the kept disk and where it is:\n%s", out)
	}

	if !keptRecordRemains(t, dir) {
		t.Error("the kept disk's state record is gone")
	}
}

func TestTeardownDryRunNamesKeptDisks(t *testing.T) {
	// Nothing but the kept disk is in scope, so the plan has nothing to delete.
	manager, _, _ := newKeptManager(t,
		commands.TeardownOptions{DryRun: true, Buckets: true, Output: "json"}, true, keptBastion)

	var err error

	out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(out, keptVolume) || !strings.Contains(out, "on guest "+keptBastion) {
		t.Errorf("the plan doesn't name the kept disk:\n%s", out)
	}
}

func TestTeardownAGuestStaysWhenItsKeptDiskWontDetach(t *testing.T) {
	for name, detachErr := range map[string]error{
		"an error that reads like a 404": errors.New("task 404 failed"),
		"not found":                      &cpi.ProviderError{Code: "NotFound", Message: "no such disk"},
	} {
		// The state records the disk on the bastion, or only the guest's own
		// configuration shows that it holds it.
		for _, owner := range []string{keptBastion, ""} {
			t.Run(name+" owner "+owner, func(t *testing.T) {
				manager, cloud, dir := newKeptManager(t, commands.TeardownOptions{Nuke: true, Force: true}, true, owner)
				cloud.detachErr = detachErr

				var err error

				out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
				if err == nil {
					t.Fatalf("the run ended well:\n%s", out)
				}

				if !slices.Equal(cloud.compute.deleted, []string{"20001"}) {
					t.Errorf("deleted guests %v, want only 20001", cloud.compute.deleted)
				}

				if len(cloud.storage.deleted) != 0 {
					t.Errorf("deleted volumes around a guest that stayed: %v", cloud.storage.deleted)
				}

				if !strings.Contains(out, "still on guest "+keptBastion) {
					t.Errorf("the run doesn't say where the disk is:\n%s", out)
				}

				if !keptRecordRemains(t, dir) {
					t.Error("the kept disk's state record is gone")
				}
			})
		}
	}
}

func TestTeardownDetachesAKeptDiskOnce(t *testing.T) {
	manager, cloud, _ := newKeptManager(t, commands.TeardownOptions{Nuke: true, Force: true}, true, keptBastion)
	cloud.deleteErr = errors.New("busy")

	var err error

	out := keptStdout(t, func() { err = manager.Execute(context.Background()) })
	if err != nil {
		t.Fatalf("execute: %v\n%s", err, out)
	}

	if len(cloud.detached) != 1 || len(cloud.compute.deleted) != 2 {
		t.Errorf("detached %v, deleted guests %v", cloud.detached, cloud.compute.deleted)
	}
}

func TestTeardownDeletesNoVolumeOrGuestWithoutState(t *testing.T) {
	unloaded, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	cloud := &keptCloud{nukeProvider: newNukeFixture()}
	manager := commands.NewTeardownManager(&config.Config{Name: keptBloc, Provider: "pve"}, cloud, unloaded,
		&commands.TeardownOptions{BlocName: keptBloc, Nuke: true, Force: true})

	_, err = manager.PrepareResourcesForTest(context.Background())
	if err == nil || !strings.Contains(err.Error(), "state file") {
		t.Errorf("the plan was made without the state: %v", err)
	}

	for _, resource := range []*commands.ResourceToDelete{
		{Type: "volume", ID: keptVolume},
		{Type: "instance", ID: keptBastion, Name: keptBloc + "-bastion"},
	} {
		if err = manager.DeleteResource(context.Background(), resource); err == nil {
			t.Errorf("deleted a %s without the state", resource.Type)
		}
	}

	if len(cloud.storage.deleted)+len(cloud.compute.deleted) != 0 {
		t.Errorf("deleted %v and %v", cloud.storage.deleted, cloud.compute.deleted)
	}
}
