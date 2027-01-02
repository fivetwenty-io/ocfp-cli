package pve

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// movedFakePVE is a cluster whose VM 100 may be on another node than the
// configured one, which is pve1. writes has the method and the path of every
// request that changes something.
type movedFakePVE struct {
	readFakePVE

	writes []string
}

func (f *movedFakePVE) PostCtx(_ context.Context, path string, _ map[string]interface{}) (interface{}, error) {
	f.writes = append(f.writes, "POST "+path)

	node := strings.Split(path, "/")[2]
	task := "UPID:" + node + ":0001:0002:0003:qmtask:100:ocfp@pve!check:"
	f.getResponses["/nodes/"+node+"/tasks/"+task+"/status"] = map[string]interface{}{"status": "stopped", "exitstatus": "OK"}

	return task, nil
}

func (f *movedFakePVE) PutCtx(_ context.Context, path string, _ map[string]interface{}) (interface{}, error) {
	f.writes = append(f.writes, "PUT "+path)

	return nil, nil //nolint:nilnil // test stub
}

func (f *movedFakePVE) DeleteCtx(_ context.Context, path string, _ map[string]interface{}) (interface{}, error) {
	f.writes = append(f.writes, "DELETE "+path)

	return nil, nil //nolint:nilnil // test stub
}

const (
	labMarks   = "bloc--lab;managed-by--ocfp;role--bastion"
	onPVE1     = "/nodes/pve1/qemu/100/status/current"
	onPVE2     = "/nodes/pve2/qemu/100/status/current"
	onPVE2Conf = "/nodes/pve2/qemu/100/config"
)

// movedCluster has VM 100 on pve2, with the name and the tags given.
func movedCluster(name, tags string) *movedFakePVE {
	return &movedFakePVE{readFakePVE: readFakePVE{
		fakePVEClient: fakePVEClient{getResponses: map[string]interface{}{
			"/nodes":   twoNodes(),
			onPVE2:     map[string]interface{}{"status": "running"},
			onPVE2Conf: map[string]interface{}{"name": name, "tags": tags},
		}},
		errs: map[string]error{onPVE1: configMissing("pve1", 100)},
	}}
}

func movedManager(fake *movedFakePVE) *ComputeManager {
	client := &Client{config: &Config{Node: "pve1"}, pveClient: fake}
	client.compute = &ComputeManager{client: client}

	return client.compute
}

// guestChanges are the methods that change a VM they find by its ID.
func guestChanges() map[string]func(context.Context, *ComputeManager) error {
	return map[string]func(context.Context, *ComputeManager) error{
		"start":  func(ctx context.Context, m *ComputeManager) error { return m.StartInstance(ctx, "100") },
		"stop":   func(ctx context.Context, m *ComputeManager) error { return m.StopInstance(ctx, "100") },
		"reboot": func(ctx context.Context, m *ComputeManager) error { return m.RebootInstance(ctx, "100") },
		"delete": func(ctx context.Context, m *ComputeManager) error { return m.DeleteInstance(ctx, "100") },
		"options": func(ctx context.Context, m *ComputeManager) error {
			return m.EnsureGuestOptions(ctx, "100", cpi.GuestOptions{Protected: true})
		},
		"protection": func(ctx context.Context, m *ComputeManager) error { return m.SetProtection(ctx, "100", false) },
	}
}

func expectBastion() context.Context {
	return cpi.ExpectGuest(context.Background(), cpi.ExpectedGuest{Name: "lab-bastion", Bloc: "lab"})
}

func TestChangesFollowAMovedVMThatIsProved(t *testing.T) {
	t.Parallel()

	for name, change := range guestChanges() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := movedCluster("lab-bastion", labMarks)

			if err := change(expectBastion(), movedManager(fake)); err != nil {
				t.Fatalf("the change of a moved VM: %v", err)
			}

			if len(fake.writes) == 0 || slices.ContainsFunc(fake.writes, func(w string) bool { return !strings.Contains(w, " /nodes/pve2/qemu/100") }) {
				t.Errorf("the writes are %v, want them all on pve2", fake.writes)
			}
		})
	}
}

// A VMID goes to another guest once its first one is gone, so the number
// alone proves nothing on a node where nobody put the VM.
func TestChangesLeaveAVMElsewhereThatIsNotProved(t *testing.T) {
	t.Parallel()

	bastion := expectBastion()

	for name, c := range map[string]struct {
		ctx        context.Context //nolint:containedctx // a case of a table
		name, tags string
	}{
		"nothing is expected":       {context.Background(), "lab-bastion", labMarks},
		"no name is expected":       {cpi.ExpectGuest(context.Background(), cpi.ExpectedGuest{Bloc: "lab"}), "", labMarks},
		"no bloc is expected":       {cpi.ExpectGuest(context.Background(), cpi.ExpectedGuest{Name: "lab-bastion"}), "lab-bastion", "bloc--;managed-by--ocfp"},
		"a guest without tags":      {bastion, "lab-bastion", ""},
		"a VMID that was reused":    {bastion, "prod-db", "bosh-owner--x;deployment--prod"},
		"another VM of the bloc":    {bastion, "lab-artifacts", labMarks},
		"another bloc's bastion":    {bastion, "lab-bastion", "bloc--prod;managed-by--ocfp"},
		"a longer name of a bloc":   {bastion, "lab-bastion", "bloc--lab-two;managed-by--ocfp"},
		"two blocs":                 {bastion, "lab-bastion", "bloc--lab;bloc--prod;managed-by--ocfp"},
		"a tag that ocfp never set": {bastion, "lab-bastion", "bloc--lab"},
	} {
		for verb, change := range guestChanges() {
			t.Run(name+"/"+verb, func(t *testing.T) {
				t.Parallel()

				fake := movedCluster(c.name, c.tags)

				err := change(c.ctx, movedManager(fake))
				if !errors.Is(err, ErrGuestNotProved) || errors.Is(err, ErrVMNotFound) || cpi.IsNotFound(err) {
					t.Errorf("the error is %v, want ErrGuestNotProved", err)
				}

				if err != nil && (!strings.Contains(err.Error(), "VM 100") || !strings.Contains(err.Error(), "pve2") || strings.Contains(err.Error(), "prod")) {
					t.Errorf("the error %q has to name the VMID and the node, and nothing of the guest", err)
				}

				if len(fake.writes) != 0 {
					t.Errorf("it changed something: %v", fake.writes)
				}
			})
		}
	}
}

func TestChangesStopWhenANodeCantSay(t *testing.T) {
	t.Parallel()

	offline := []interface{}{
		map[string]interface{}{"node": "pve1", "status": "online"},
		map[string]interface{}{"node": "pve2", "status": "offline"},
	}

	for name, spoil := range map[string]func(*movedFakePVE){
		"the configured node": func(f *movedFakePVE) { f.errs[onPVE1] = pveAPIError(403, "Permission check failed") },
		"the other node":      func(f *movedFakePVE) { f.errs[onPVE2] = pveAPIError(500, "got timeout") },
		"an offline node":     func(f *movedFakePVE) { f.getResponses["/nodes"] = offline },
		"the list of nodes":   func(f *movedFakePVE) { delete(f.getResponses, "/nodes") },
		"the moved VM's own config": func(f *movedFakePVE) {
			f.errs[onPVE2Conf] = pveAPIError(403, "Permission check failed")
		},
	} {
		for verb, change := range guestChanges() {
			t.Run(name+"/"+verb, func(t *testing.T) {
				t.Parallel()

				fake := movedCluster("lab-bastion", labMarks)
				spoil(fake)

				err := change(expectBastion(), movedManager(fake))
				if err == nil || errors.Is(err, ErrVMNotFound) {
					t.Errorf("the error is %v, want a failure that is not ErrVMNotFound", err)
				}

				if len(fake.writes) != 0 {
					t.Errorf("it changed something: %v", fake.writes)
				}
			})
		}
	}
}

func TestChangesSayThatAVMIsNowhere(t *testing.T) {
	t.Parallel()

	for verb, change := range guestChanges() {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			fake := movedCluster("lab-bastion", labMarks)
			fake.errs[onPVE2] = configMissing("pve2", 100)

			if err := change(expectBastion(), movedManager(fake)); !errors.Is(err, ErrVMNotFound) {
				t.Errorf("the error is %v, want ErrVMNotFound", err)
			}

			if len(fake.writes) != 0 {
				t.Errorf("it changed something: %v", fake.writes)
			}
		})
	}
}

// A VM on the configured node is where ocfp put it, so nothing new is asked
// of it, and no other node is read.
func TestChangesOnTheConfiguredNodeStayAsTheyWere(t *testing.T) {
	t.Parallel()

	for verb, change := range guestChanges() {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			fake := movedCluster("", "")
			delete(fake.errs, onPVE1)
			fake.getResponses[onPVE1] = map[string]interface{}{"status": "running"}

			if err := change(context.Background(), movedManager(fake)); err != nil {
				t.Fatalf("the change: %v", err)
			}

			if len(fake.writes) == 0 || slices.ContainsFunc(fake.writes, func(w string) bool { return !strings.Contains(w, " /nodes/pve1/qemu/100") }) {
				t.Errorf("the writes are %v, want them all on pve1", fake.writes)
			}

			if slices.ContainsFunc(fake.gets, func(p string) bool { return p == "/nodes" || strings.HasPrefix(p, "/nodes/pve2") }) {
				t.Errorf("it read another node: %v", fake.gets)
			}
		})
	}
}

// A read changes nothing, so it gives the VM with its tags for the caller to
// judge, unless the caller said which one it expects.
func TestGetInstanceFindsAMovedVM(t *testing.T) {
	t.Parallel()

	inst, err := movedManager(movedCluster("prod-db", "bosh-owner--x")).GetInstance(context.Background(), "100")
	if err != nil || inst.AvailabilityZone != "pve2" || inst.Name != "prod-db" {
		t.Errorf("without an expectation it gives %+v, %v", inst, err)
	}

	inst, err = movedManager(movedCluster("lab-bastion", labMarks)).GetInstance(expectBastion(), "100")
	if err != nil || inst.AvailabilityZone != "pve2" {
		t.Errorf("the expected VM gives %+v, %v", inst, err)
	}

	_, err = movedManager(movedCluster("prod-db", "bosh-owner--x")).GetInstance(expectBastion(), "100")
	if !errors.Is(err, ErrGuestNotProved) {
		t.Errorf("another VM than the expected one gives %v, want ErrGuestNotProved", err)
	}
}
