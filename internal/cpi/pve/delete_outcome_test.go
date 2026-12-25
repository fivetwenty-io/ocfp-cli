package pve

import (
	"context"
	"errors"
	"testing"
)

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
