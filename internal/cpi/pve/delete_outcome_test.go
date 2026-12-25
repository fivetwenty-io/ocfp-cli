package pve

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// destroyTask is the task ID the fake answers a guest's destroy with.
const destroyTask = "UPID:pve1:0001:0002:0003:qmdestroy:20000:ocfp@pve!check:"

// A group whose rules can't be read is not a group that is gone, unless the
// list of groups says so.
func TestDeleteSecurityGroup_AFailedReadIsNotAMissingGroup(t *testing.T) {
	t.Parallel()

	const groups = "/cluster/firewall/groups"

	listed := []interface{}{map[string]interface{}{"group": "lab-one-bosh"}}

	cases := []struct {
		name      string
		responses map[string]interface{}
		wantErr   bool
	}{
		{name: "still listed", responses: map[string]interface{}{groups: listed}, wantErr: true},
		{name: "no list either", responses: map[string]interface{}{}, wantErr: true},
		{name: "not listed", responses: map[string]interface{}{groups: []interface{}{}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakePVEClient{getResponses: tc.responses}
			manager := &SecurityManager{client: &Client{config: &Config{Node: "pve1"}, pveClient: fake}}

			err := manager.DeleteSecurityGroup(context.Background(), "lab-one-bosh")
			if (err != nil) != tc.wantErr {
				t.Fatalf("DeleteSecurityGroup = %v, want an error: %v", err, tc.wantErr)
			}

			if tc.wantErr && !errors.Is(err, errFakeNoCannedResponse) {
				t.Errorf("the error drops the cause: %v", err)
			}
		})
	}
}

// Proxmox destroys a guest in a task of its own, and the guest is still there
// when that task fails.
func TestDeleteInstance_WaitsForTheDestroyTask(t *testing.T) {
	t.Parallel()

	const statusPath = "/nodes/pve1/tasks/" + destroyTask + "/status"

	cases := []struct {
		exit    string
		wantErr bool
	}{
		{exit: "OK"},
		{exit: "WARNINGS: 1"},
		{exit: "can't remove VM 20000 - it is locked (backup)", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.exit, func(t *testing.T) {
			t.Parallel()

			manager, fake := newOptionsTestManager()
			fake.deleteResponse = destroyTask
			fake.getResponses = map[string]interface{}{
				statusPath: map[string]interface{}{"status": "stopped", "exitstatus": tc.exit},
			}

			err := manager.DeleteInstance(context.Background(), "20000")
			if (err != nil) != tc.wantErr {
				t.Fatalf("DeleteInstance = %v, want an error: %v", err, tc.wantErr)
			}

			if tc.wantErr && !strings.Contains(err.Error(), "locked") {
				t.Errorf("the error drops the reason: %v", err)
			}

			if !slices.Equal(fake.deletePaths, []string{"/nodes/pve1/qemu/20000"}) {
				t.Errorf("DELETE paths = %v", fake.deletePaths)
			}
		})
	}
}
