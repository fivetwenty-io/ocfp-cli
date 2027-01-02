package commands

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
)

// scaleCompute is a Proxmox cluster's VMs. Its listing filters them with the
// Proxmox provider's own rule.
type scaleCompute struct {
	cpi.ComputeManager

	vms     []*cpi.Instance
	leaky   bool                     // the listing returns every VM, whatever the filters
	reread  map[string]*cpi.Instance // what GetInstance answers in place of the listed VM
	gone    map[string]bool          // GetInstance fails for these
	listed  int
	created []string
	deleted []string
}

func (c *scaleCompute) ListInstances(_ context.Context, filters map[string]string) ([]*cpi.Instance, error) {
	c.listed++

	out := []*cpi.Instance{}

	for _, inst := range c.vms {
		tags := make([]string, 0, len(inst.Tags))
		for tag := range inst.Tags {
			tags = append(tags, tag)
		}

		if c.leaky || pve.MatchesLabelFilters(tags, filters) {
			out = append(out, inst)
		}
	}

	return out, nil
}

func (c *scaleCompute) GetInstance(_ context.Context, id string) (*cpi.Instance, error) {
	if c.gone[id] {
		return nil, errors.New("no such VM")
	}

	if inst, ok := c.reread[id]; ok {
		return inst, nil
	}

	for _, inst := range c.vms {
		if inst.ID == id {
			return inst, nil
		}
	}

	return nil, errors.New("no such VM")
}

func (c *scaleCompute) CreateInstance(_ context.Context, req *cpi.InstanceRequest) (*cpi.Instance, error) {
	c.created = append(c.created, req.Name)

	return &cpi.Instance{ID: "new", Name: req.Name}, nil //nolint:exhaustruct // only the id and the name are read
}

func (c *scaleCompute) DeleteInstance(_ context.Context, id string) error {
	c.deleted = append(c.deleted, id)

	return nil
}

type scaleProvider struct {
	cpi.Provider

	compute cpi.ComputeManager
	network cpi.NetworkManager
}

func (p *scaleProvider) ComputeManager() cpi.ComputeManager { return p.compute }
func (p *scaleProvider) NetworkManager() cpi.NetworkManager { return p.network }

// pveVM is a VM carrying the tags Proxmox writes for the pairs.
func pveVM(id int, name string, pairs ...string) *cpi.Instance {
	tags := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		tags[pve.FormatTag(pairs[i], pairs[i+1])] = ""
	}

	return &cpi.Instance{ID: strconv.Itoa(id), Name: name, Tags: tags} //nolint:exhaustruct // scaling reads these
}

// sharedCluster holds two routers and two cells of scaleTestBloc among the
// VMs of others. The ids of the bloc's own are 101, 102, 201, and 202.
func sharedCluster() []*cpi.Instance {
	return []*cpi.Instance{
		pveVM(101, "this-lab-router-1", "role", "router", "deployment", scaleTestBloc),
		pveVM(102, "this-lab-router-2", "role", "router", "deployment", scaleTestBloc),
		pveVM(201, "this-lab-diego-cell-1", "role", "diego-cell", "deployment", scaleTestBloc),
		pveVM(202, "this-lab-diego-cell-2", "role", "diego-cell", "deployment", scaleTestBloc),
		pveVM(301, "other-lab-router-1", "role", "router", "deployment", "other-lab"),
		pveVM(302, "other-lab-diego-cell-1", "role", "diego-cell", "deployment", "other-lab"),
		pveVM(401, "this-lab-bastion", "role", "bastion", "bloc", scaleTestBloc),
		pveVM(501, "bosh-vm", "deployment", "this-lab-ocf-cf", "job", "router"),
		pveVM(601, "someones-database"),
	}
}

func scaleConfig() *config.Config {
	return &config.Config{Name: scaleTestBloc} //nolint:exhaustruct // scaling reads the name and the sizes
}

type scaleKind struct {
	scale func(context.Context, cpi.Provider, *config.Config, int, bool, bool) error
	own   []string // the bloc's VMs of the kind, in listing order
	next  string   // the name a scale from two to three creates
}

func scaleKinds() map[string]scaleKind {
	return map[string]scaleKind{
		"routers": {scale: scaleRouters, own: []string{"101", "102"}, next: "this-lab-router-3"},
		"cells":   {scale: scaleCells, own: []string{"201", "202"}, next: "this-lab-diego-cell-3"},
	}
}

func TestScaleCountsAndDeletesOnlyTheBlocsOwnVMs(t *testing.T) {
	for kind, k := range scaleKinds() {
		cases := map[string]struct {
			target  int
			deleted []string
			created []string
		}{
			"to one":   {target: 1, deleted: k.own[1:]},
			"to none":  {target: 0, deleted: []string{k.own[1], k.own[0]}},
			"to two":   {target: 2},
			"to three": {target: 3, created: []string{k.next}},
		}

		for name, tc := range cases {
			t.Run(kind+" "+name, func(t *testing.T) {
				compute := &scaleCompute{vms: sharedCluster()} //nolint:exhaustruct // the rest starts empty

				err := k.scale(context.Background(), &scaleProvider{compute: compute}, scaleConfig(), tc.target, false, false) //nolint:exhaustruct // compute only
				if err != nil {
					t.Fatalf("scale: %v", err)
				}

				if !slices.Equal(compute.deleted, tc.deleted) {
					t.Errorf("deleted %v, want %v", compute.deleted, tc.deleted)
				}

				if !slices.Equal(compute.created, tc.created) {
					t.Errorf("created %v, want %v", compute.created, tc.created)
				}
			})
		}
	}
}

func TestScaleRefusesAListedVMWithoutExactlyOneMark(t *testing.T) {
	cases := map[string]struct {
		extra *cpi.Instance
		leaky bool
	}{
		"two bloc marks": {extra: pveVM(103, "both", "role", "router", "deployment", scaleTestBloc, "deployment", "other-lab")},
		"two roles":      {extra: pveVM(103, "both", "role", "router", "role", "bastion", "deployment", scaleTestBloc)},
		"a listing that returns a VM with no mark": {extra: pveVM(103, "plain"), leaky: true},
	}

	for name, tc := range cases {
		for _, target := range []int{0, 9} {
			t.Run(name+" to "+strconv.Itoa(target), func(t *testing.T) {
				vms := []*cpi.Instance{sharedCluster()[0], tc.extra}
				compute := &scaleCompute{vms: vms, leaky: tc.leaky} //nolint:exhaustruct // the rest starts empty

				err := scaleRouters(context.Background(), &scaleProvider{compute: compute}, scaleConfig(), target, false, false) //nolint:exhaustruct // compute only

				if !errors.Is(err, ErrScaleNotOwned) {
					t.Errorf("error = %v, want %v", err, ErrScaleNotOwned)
				}

				if len(compute.deleted)+len(compute.created) != 0 {
					t.Errorf("deleted %v and created %v, want nothing", compute.deleted, compute.created)
				}
			})
		}
	}
}

func TestScaleReadsTheMarkAgainBeforeEachDeletion(t *testing.T) {
	cases := map[string]func(*scaleCompute){
		"the mark is another bloc's": func(c *scaleCompute) {
			c.reread = map[string]*cpi.Instance{"101": pveVM(101, "x", "role", "router", "deployment", "other-lab")}
		},
		"the mark is gone": func(c *scaleCompute) {
			c.reread = map[string]*cpi.Instance{"101": pveVM(101, "x")}
		},
		"the VM has a second mark": func(c *scaleCompute) {
			c.reread = map[string]*cpi.Instance{"101": pveVM(101, "x", "role", "router", "deployment", scaleTestBloc, "deployment", "other-lab")}
		},
		"the VM can't be read": func(c *scaleCompute) { c.gone = map[string]bool{"101": true} },
	}

	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			compute := &scaleCompute{vms: sharedCluster()} //nolint:exhaustruct // the rest starts empty
			change(compute)

			err := scaleRouters(context.Background(), &scaleProvider{compute: compute}, scaleConfig(), 0, false, false) //nolint:exhaustruct // compute only
			if err == nil {
				t.Error("no error")
			}

			// 102 goes first and is the bloc's, and 101 is then refused.
			if !slices.Equal(compute.deleted, []string{"102"}) {
				t.Errorf("deleted %v, want only 102", compute.deleted)
			}
		})
	}
}

func TestScaleRefusesAConfigurationThatNamesNoBloc(t *testing.T) {
	compute := &scaleCompute{vms: sharedCluster()} //nolint:exhaustruct // the rest starts empty
	cfg := &config.Config{}                        //nolint:exhaustruct // no name

	err := scaleRouters(context.Background(), &scaleProvider{compute: compute}, cfg, 0, false, false) //nolint:exhaustruct // compute only

	if !errors.Is(err, ErrScaleNoBlocName) {
		t.Errorf("error = %v, want %v", err, ErrScaleNoBlocName)
	}

	if compute.listed != 0 || len(compute.deleted) != 0 {
		t.Errorf("listed %d times and deleted %v, want neither", compute.listed, compute.deleted)
	}
}

type scaleUnreadableCompute struct{ *scaleCompute }

func (scaleUnreadableCompute) ListEveryInstance(context.Context, map[string]string) ([]*cpi.Instance, error) {
	return nil, errors.New("a node was not read")
}

func TestScaleStopsWhenNotEveryVMCouldBeListed(t *testing.T) {
	compute := &scaleCompute{vms: sharedCluster()} //nolint:exhaustruct // the rest starts empty

	err := scaleRouters(context.Background(), &scaleProvider{compute: scaleUnreadableCompute{compute}}, scaleConfig(), 3, false, false) //nolint:exhaustruct // compute only
	if err == nil {
		t.Error("no error")
	}

	if len(compute.deleted)+len(compute.created) != 0 {
		t.Errorf("deleted %v and created %v, want nothing", compute.deleted, compute.created)
	}
}

func TestScalePlanListsOnlyTheBlocsOwnVMs(t *testing.T) {
	builders := map[string]func(context.Context, *ui.Table, cpi.Provider, *config.Config, int) error{
		"router": buildRouterScalePlan,
		"cell":   buildCellScalePlan,
	}

	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			compute := &scaleCompute{vms: sharedCluster()} //nolint:exhaustruct // the rest starts empty
			table := &ui.Table{}                           //nolint:exhaustruct // filled by the builder

			err := build(context.Background(), table, &scaleProvider{compute: compute}, scaleConfig(), 0) //nolint:exhaustruct // compute only
			if err != nil {
				t.Fatalf("build: %v", err)
			}

			if !strings.Contains(table.Summary, "current=2 ") {
				t.Errorf("summary = %q, want current=2", table.Summary)
			}
		})
	}
}

// scaleNetwork is an account's load balancers.
type scaleNetwork struct {
	cpi.NetworkManager

	lbs     []*cpi.LoadBalancer
	reread  map[string]*cpi.LoadBalancer
	removed []string // "<lb>/<address>"
	added   []string
}

func (n *scaleNetwork) ListLoadBalancers(context.Context, map[string]string) ([]*cpi.LoadBalancer, error) {
	return n.lbs, nil
}

func (n *scaleNetwork) GetLoadBalancer(_ context.Context, id string) (*cpi.LoadBalancer, error) {
	if lb, ok := n.reread[id]; ok {
		return lb, nil
	}

	for _, lb := range n.lbs {
		if lb.ID == id {
			return lb, nil
		}
	}

	return nil, errors.New("no such load balancer")
}

func (n *scaleNetwork) GetBackendPools(context.Context, string) ([]*cpi.BackendPool, error) {
	return []*cpi.BackendPool{{Name: "pool", Members: []*cpi.BackendMember{ //nolint:exhaustruct // scaling reads the members
		{IPAddress: "10.9.0.1"}, {IPAddress: "10.9.0.2"}, //nolint:exhaustruct // the address names a member
	}}}, nil
}

func (n *scaleNetwork) RemoveBackendMember(_ context.Context, id, address string) error {
	n.removed = append(n.removed, id+"/"+address)

	return nil
}

func (n *scaleNetwork) AddBackendMember(_ context.Context, id string, _ *cpi.BackendMember) error {
	n.added = append(n.added, id)

	return nil
}

func scaleLB(id string, tags ...string) *cpi.LoadBalancer {
	return &cpi.LoadBalancer{ID: id, Name: id, Tags: tags} //nolint:exhaustruct // scaling reads these
}

func TestScaleLoadBalancerTouchesOnlyTheBlocsOwn(t *testing.T) {
	theirs := scaleLB("theirs", "bloc=other-lab")
	plain := scaleLB("plain")
	mine := scaleLB("mine", "bloc="+scaleTestBloc, "managed-by=ocfp")

	cases := map[string]struct {
		lbs     []*cpi.LoadBalancer
		reread  map[string]*cpi.LoadBalancer
		target  int
		want    error
		removed []string
		added   []string
	}{
		"down, past another bloc's and an unmarked one": {lbs: []*cpi.LoadBalancer{theirs, plain, mine}, target: 1, removed: []string{"mine/10.9.0.2"}},
		"up, past another bloc's":                       {lbs: []*cpi.LoadBalancer{theirs, mine}, target: 3, added: []string{"mine"}},
		"none is the bloc's":                            {lbs: []*cpi.LoadBalancer{theirs, plain}, target: 0, want: ErrNoBlocLoadBalancer},
		"one has two marks":                             {lbs: []*cpi.LoadBalancer{mine, scaleLB("both", "bloc="+scaleTestBloc, "bloc=other-lab")}, target: 0, want: ErrScaleNotOwned},
		"the mark is gone when read again":              {lbs: []*cpi.LoadBalancer{mine}, reread: map[string]*cpi.LoadBalancer{"mine": scaleLB("mine")}, target: 0, want: ErrScaleNotOwned},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			network := &scaleNetwork{lbs: tc.lbs, reread: tc.reread} //nolint:exhaustruct // the rest starts empty

			err := scaleLoadBalancer(context.Background(), &scaleProvider{network: network}, scaleConfig(), tc.target, false, false) //nolint:exhaustruct // network only

			if !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}

			if !slices.Equal(network.removed, tc.removed) {
				t.Errorf("removed %v, want %v", network.removed, tc.removed)
			}

			if !slices.Equal(network.added, tc.added) {
				t.Errorf("added to %v, want %v", network.added, tc.added)
			}
		})
	}
}
