package pve

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestRenameParams pins the config write that renames a guest.
//
// The recycle operation builds its replacement under a transient name so
// name-based discovery and teardown are not confused while both guests are
// live, then renames it once the original is gone. Without a working rename
// the bloc is left with a bastion permanently called "<bloc>-bastion-next",
// which every name-based lookup then fails to find.
func TestRenameParams(t *testing.T) {
	t.Parallel()

	params := renameParams("ocfp-lab-bastion")

	got, ok := params["name"].(string)
	if !ok {
		t.Fatalf("params carry no name: %v", params)
	}

	if got != "ocfp-lab-bastion" {
		t.Errorf("name = %q, want ocfp-lab-bastion", got)
	}

	if len(params) != 1 {
		t.Errorf("rename must write only the name, got %v", params)
	}
}

// TestVzdumpParams pins the archive request. mode=snapshot keeps the guest
// running (or, for a stopped guest, avoids a needless start), and the archive
// is marked protected so a prune cannot remove the copy a recycle depends on.
// remove=0 keeps the archive from pruning the backups that are there.
func TestVzdumpParams(t *testing.T) {
	t.Parallel()

	params := vzdumpParams(100, "nfs-backup", "pre-recycle")

	checks := map[string]interface{}{
		"vmid":      100,
		"storage":   "nfs-backup",
		"mode":      "snapshot",
		"compress":  "zstd",
		"protected": 1,
		"remove":    0,
	}

	for key, want := range checks {
		if got := params[key]; got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}

	if notes, _ := params["notes-template"].(string); notes != "pre-recycle" {
		t.Errorf("notes-template = %v, want pre-recycle", params["notes-template"])
	}
}

// archivePVE answers an archive request with task, which locks VM 100 until
// somebody reads that the task has ended with exit.
type archivePVE struct {
	*movedFakePVE

	task any
	exit string
}

func (f *archivePVE) PostCtx(ctx context.Context, path string, params map[string]interface{}) (interface{}, error) {
	if _, err := f.fakePVEClient.PostCtx(ctx, path, params); err != nil {
		return nil, err
	}

	f.getResponses[onPVE2] = map[string]interface{}{"status": "stopped", "lock": "backup"}

	return f.task, nil
}

func (f *archivePVE) GetCtx(ctx context.Context, path string, params map[string]interface{}) (interface{}, error) {
	if strings.Contains(path, "/tasks/") {
		f.getResponses[onPVE2] = map[string]interface{}{"status": "stopped"}

		return map[string]interface{}{"status": "stopped", "exitstatus": f.exit}, nil
	}

	return f.movedFakePVE.GetCtx(ctx, path, params)
}

func TestArchiveInstanceWaitsForTheEndAndPrunesNothing(t *testing.T) {
	t.Parallel()

	const task = "UPID:pve2:0001:0002:0003:vzdump:100:ocfp@pve!check:"

	for name, c := range map[string]struct {
		task any
		exit string
		says string
	}{
		"it worked":              {task, "OK", ""},
		"it failed":              {task, "job errors", "job errors"},
		"there is no task":       {nil, "OK", "no task for the archive of VM 100"},
		"the answer is no task":  {7, "OK", "archive task id"},
		"the task has no name":   {"", "OK", "no task for the archive of VM 100"},
		"it ended with warnings": {task, "WARNINGS: 1", "WARNINGS: 1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := &archivePVE{movedFakePVE: movedCluster("lab-bastion", labMarks), task: c.task, exit: c.exit}
			client := &Client{config: &Config{Node: "pve1"}, pveClient: fake}
			client.compute = &ComputeManager{client: client}

			err := client.compute.ArchiveInstance(expectBastion(), "100", "shared")
			if (err != nil) != (c.says != "") || err != nil && !strings.Contains(err.Error(), c.says) {
				t.Errorf("the error is %v, want %q", err, c.says)
			}

			if len(fake.postParams) != 1 || fake.postParams[0]["remove"] != 0 {
				t.Errorf("the requests are %v, want one with remove=0", fake.postParams)
			}

			if c.says != "" {
				return
			}

			if lock, err := client.compute.InstanceLock(expectBastion(), "100"); err != nil || lock != "" {
				t.Errorf("after the archive the lock is %q, %v, want none", lock, err)
			}
		})
	}
}

func TestArchiveInstanceNeedsAStorage(t *testing.T) {
	t.Parallel()

	fake := movedCluster("lab-bastion", labMarks)

	if err := movedManager(fake).ArchiveInstance(expectBastion(), "100", ""); !errors.Is(err, ErrArchiveStorageUnset) || len(fake.writes) != 0 {
		t.Errorf("the error is %v with the writes %v, want ErrArchiveStorageUnset and none", err, fake.writes)
	}
}
