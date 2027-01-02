package pve

import (
	"context"
	"slices"
	"strings"
	"testing"
)

const locateVolid = "data:vm-100-disk-1"

// locateFake is a two-node cluster. pve1 and pve2 say which of them list the
// volume.
func locateFake(onPve1, onPve2 bool, pve2Status string) *readFakePVE {
	listing := func(has bool) []interface{} {
		list := []interface{}{map[string]interface{}{"volid": "data:vm-100-disk-10"}}
		if has {
			list = append(list, map[string]interface{}{"volid": locateVolid})
		}

		return list
	}

	return &readFakePVE{
		fakePVEClient: fakePVEClient{getResponses: map[string]interface{}{
			"/nodes": []interface{}{
				map[string]interface{}{"node": "pve1", "status": "online"},
				map[string]interface{}{"node": "pve2", "status": pve2Status},
			},
			"/nodes/pve1/storage/data/content": listing(onPve1),
			"/nodes/pve2/storage/data/content": listing(onPve2),
		}},
		errs: map[string]error{},
	}
}

func TestLocateVolume(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		fake   *readFakePVE
		node   string // the configured node
		fails  string // a node whose listing fails
		nodes  []string
		usable bool
		err    bool
	}{
		"on the configured node":            {fake: locateFake(true, false, "online"), node: "pve1", nodes: []string{"pve1"}, usable: true},
		"shared, with the other node down":  {fake: locateFake(true, false, "offline"), node: "pve1", nodes: []string{"pve1"}, usable: true},
		"on another node":                   {fake: locateFake(false, true, "online"), node: "pve1", nodes: []string{"pve2"}},
		"on no node":                        {fake: locateFake(false, false, "online"), node: "pve1"},
		"the configured node doesn't say":   {fake: locateFake(false, true, "online"), node: "pve1", fails: "pve1", err: true},
		"missing here, other node unread":   {fake: locateFake(false, false, "online"), node: "pve1", fails: "pve2", err: true},
		"missing here, other node down":     {fake: locateFake(false, false, "offline"), node: "pve1", err: true},
		"no node named, on all of them":     {fake: locateFake(true, true, "online"), nodes: []string{"pve1", "pve2"}, usable: true},
		"no node named, on one of two":      {fake: locateFake(true, false, "online"), nodes: []string{"pve1"}},
		"no node named, on the one node up": {fake: locateFake(true, false, "offline"), nodes: []string{"pve1"}, usable: true},
		"no node named, one unread":         {fake: locateFake(true, false, "online"), fails: "pve2", err: true},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if tc.fails != "" {
				tc.fake.errs["/nodes/"+tc.fails+"/storage/data/content"] = pveAPIError(500, "SECRET123 refused")
			}

			storage := &StorageManager{client: &Client{config: &Config{Node: tc.node}, pveClient: tc.fake}}
			got, err := storage.LocateVolume(context.Background(), locateVolid)

			if tc.err {
				if err == nil || strings.Contains(err.Error(), "SECRET123") {
					t.Fatalf("LocateVolume = %v, %v, want an error without the provider's text", got, err)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(got.Nodes, tc.nodes) || got.Usable != tc.usable || got.NewVMNode != tc.node {
				t.Errorf("LocateVolume = %+v, want nodes %v, usable %v", got, tc.nodes, tc.usable)
			}
		})
	}
}

func TestLocateVolume_AnAnswerThatIsNoListSaysNothing(t *testing.T) {
	t.Parallel()

	fake := locateFake(false, false, "online")
	fake.getResponses["/nodes/pve1/storage/data/content"] = "unexpected"
	storage := &StorageManager{client: &Client{config: &Config{Node: "pve1"}, pveClient: fake}}

	if got, err := storage.LocateVolume(context.Background(), locateVolid); err == nil {
		t.Fatalf("LocateVolume = %+v, want an error", got)
	}
}
