package pve

import (
	"context"
	"strings"
	"testing"
)

// listEveryFake is a two-node cluster with one guest on pve2.
func listEveryFake(pve1Status string) *readFakePVE {
	return &readFakePVE{
		fakePVEClient: fakePVEClient{getResponses: map[string]interface{}{
			"/nodes": []interface{}{
				map[string]interface{}{"node": "pve1", "status": pve1Status},
				map[string]interface{}{"node": "pve2", "status": "online"},
			},
			"/nodes/pve1/qemu": []interface{}{},
			"/nodes/pve2/qemu": []interface{}{
				map[string]interface{}{"vmid": float64(102), "name": "lab-bastion", "status": "running"},
			},
		}},
		errs: map[string]error{},
	}
}

func TestListEveryInstance_ListsAllNodes(t *testing.T) {
	t.Parallel()

	listed, err := newReadTestManager(listEveryFake("online"), "").ListEveryInstance(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(listed) != 1 || listed[0].ID != "102" {
		t.Fatalf("ListEveryInstance = %v, want VM 102", listed)
	}
}

// A caller that is about to delete a bloc can't work from the nodes that
// happened to answer.
func TestListEveryInstance_FailsWhenANodeDoesNotAnswer(t *testing.T) {
	t.Parallel()

	fake := listEveryFake("online")
	fake.errs["/nodes/pve1/qemu"] = pveAPIError(500, "SECRET123 listing refused")

	_, err := newReadTestManager(fake, "").ListEveryInstance(context.Background(), nil)
	if err == nil {
		t.Fatal("the listing succeeded without node pve1")
	}

	if !strings.Contains(err.Error(), "pve1") || strings.Contains(err.Error(), "SECRET123") {
		t.Fatalf("the error should name the node and leave out the provider's text: %v", err)
	}

	listed, err := newReadTestManager(fake, "").ListInstances(context.Background(), nil)
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListInstances = %v, %v, want the guest from the node that answered", listed, err)
	}
}

// An answer that isn't a list says nothing about the node's guests.
func TestListEveryInstance_FailsOnAnAnswerThatIsNoList(t *testing.T) {
	t.Parallel()

	fake := listEveryFake("online")
	fake.getResponses["/nodes/pve1/qemu"] = "unexpected"

	if _, err := newReadTestManager(fake, "").ListEveryInstance(context.Background(), nil); err == nil {
		t.Fatal("the listing took an unexpected answer as an empty node")
	}
}

// A node that is offline can't list its guests. That stops the listing when it
// is the bloc's own node, and not when it is another one in a shared cluster.
func TestListEveryInstance_OfflineNode(t *testing.T) {
	t.Parallel()

	if _, err := newReadTestManager(listEveryFake("offline"), "pve1").ListEveryInstance(context.Background(), nil); err == nil {
		t.Error("the listing succeeded while the bloc's own node is offline")
	}

	if _, err := newReadTestManager(listEveryFake("offline"), "pve2").ListEveryInstance(context.Background(), nil); err != nil {
		t.Errorf("an offline node the bloc isn't configured on failed the listing: %v", err)
	}
}
