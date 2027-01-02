package commands_test

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// listedNetwork answers every listing with everything it holds, as a provider
// that ignores the filter does.
type listedNetwork struct {
	cpi.NetworkManager
	networks  []*cpi.Network
	floating  []*cpi.FloatingIP
	public    []*cpi.PublicIP
	balancers []*cpi.LoadBalancer
	nics      []*cpi.NetworkInterface
}

func (n *listedNetwork) ListNetworks(context.Context, map[string]string) ([]*cpi.Network, error) {
	return n.networks, nil
}

func (n *listedNetwork) ListSubnets(context.Context, string) ([]*cpi.Subnet, error) { return nil, nil }

func (n *listedNetwork) ListFloatingIPs(context.Context, map[string]string) ([]*cpi.FloatingIP, error) {
	return n.floating, nil
}

func (n *listedNetwork) ListPublicIPsWithFilters(context.Context, map[string]string) ([]*cpi.PublicIP, error) {
	return n.public, nil
}

func (n *listedNetwork) ListLoadBalancers(context.Context, map[string]string) ([]*cpi.LoadBalancer, error) {
	return n.balancers, nil
}

func (n *listedNetwork) ListNetworkInterfaces(context.Context, map[string]string) ([]*cpi.NetworkInterface, error) {
	return n.nics, nil
}

func listedManager(t *testing.T, cfg *config.Config, network cpi.NetworkManager, opts commands.TeardownOptions, recorded ...*state.Resource) *commands.TeardownManager {
	t.Helper()

	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("state manager: %v", err)
	}

	if _, err = stateManager.Load(cfg.Name); err != nil {
		t.Fatalf("load state: %v", err)
	}

	for _, resource := range recorded {
		if err = stateManager.AddResource(resource); err != nil {
			t.Fatalf("add resource: %v", err)
		}
	}

	opts.BlocName = cfg.Name

	return commands.NewTeardownManager(cfg,
		&listedProvider{network: network}, stateManager, &opts)
}

// listedProvider is a cloud with no guests and no security groups.
type listedProvider struct {
	fakeProviderCreds
	network cpi.NetworkManager
}

//nolint:ireturn
func (p *listedProvider) ComputeManager() cpi.ComputeManager { return &nukeCompute{} }

//nolint:ireturn
func (p *listedProvider) SecurityManager() cpi.SecurityManager { return listedSecurity{} }

//nolint:ireturn
func (p *listedProvider) NetworkManager() cpi.NetworkManager { return p.network }

//nolint:ireturn
func (p *listedProvider) StorageManager() cpi.StorageManager { return nil }

type listedSecurity struct{ cpi.SecurityManager }

func (listedSecurity) ListSecurityGroups(context.Context, map[string]string) ([]*cpi.SecurityGroup, error) {
	return nil, nil
}

// printed returns what run writes to stdout.
func printed(t *testing.T, run func()) string {
	t.Helper()

	out, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}

	stdout := os.Stdout
	os.Stdout = out

	defer func() { os.Stdout = stdout }()

	run()

	written, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}

	return string(written)
}

// planned returns what the teardown would delete, each as "type:id".
func planned(t *testing.T, manager *commands.TeardownManager) []string {
	t.Helper()

	resources, err := manager.PrepareResourcesForTest(context.Background())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	got := make([]string, 0, len(resources))
	for _, resource := range resources {
		got = append(got, resource.Type+":"+resource.ID)
	}

	slices.Sort(got)

	return got
}

// namedAsLeft returns the line that names what teardown left, or "".
func namedAsLeft(t *testing.T, manager *commands.TeardownManager) string {
	t.Helper()

	var err error

	out := printed(t, func() { err = manager.Execute(context.Background()) })
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Left, because nothing shows they are this bloc's: ") {
			return line
		}
	}

	return ""
}

func blocTags(bloc string) map[string]string {
	return map[string]string{"bloc": bloc, "managed-by": "ocfp"}
}

func TestTeardownChecksWhatTheListingReturns(t *testing.T) {
	network := &listedNetwork{
		networks: []*cpi.Network{{ID: "net-1", Name: "this-lab-net", Tags: blocTags("this-lab")}},
		floating: []*cpi.FloatingIP{
			{ID: "ip-own", Address: "192.0.2.1", Tags: blocTags("this-lab")},
			{ID: "ip-other", Address: "192.0.2.2", Tags: blocTags("other-lab")},
			{ID: "ip-bare", Address: "192.0.2.3"},
		},
		balancers: []*cpi.LoadBalancer{
			{ID: "this-lab-lb", Name: "this-lab-lb"},
			{ID: "lb-other", Name: "this-lab-shared", Tags: []string{"bloc=other-lab"}},
			{ID: "edge", Name: "edge"},
		},
		nics: []*cpi.NetworkInterface{
			{ID: "nic-own", NetworkID: "net-9", Labels: blocTags("this-lab")},
			{ID: "nic-other", NetworkID: "net-1", Labels: blocTags("other-lab")},
			{ID: "nic-on-own-network", NetworkID: "net-1"},
			{ID: "nic-elsewhere", Name: "spare", NetworkID: "net-9"},
		},
	}
	cfg := &config.Config{Name: "this-lab", Provider: "stackit"}

	got := planned(t, listedManager(t, cfg, network, commands.TeardownOptions{}))
	want := []string{
		"floating_ip:ip-own", "loadbalancer:this-lab-lb", "network:net-1",
		"network_interface:nic-on-own-network", "network_interface:nic-own",
	}

	if !slices.Equal(got, want) {
		t.Errorf("planned %v, want %v", got, want)
	}

	line := namedAsLeft(t, listedManager(t, cfg, network, commands.TeardownOptions{DryRun: true}))
	for _, name := range []string{"floating IP 192.0.2.3 (ID ip-bare)", "load balancer edge (ID edge)", "network interface spare (ID nic-elsewhere)"} {
		if !strings.Contains(line, name) {
			t.Errorf("%q isn't named as left: %q", name, line)
		}
	}

	if strings.Contains(line, "other") || strings.Contains(line, "192.0.2.2") {
		t.Errorf("another bloc's resource is named as left: %q", line)
	}
}

// The listings of AWS, Azure, and GCP put the bloc's tag on what they return,
// and teardown goes on deleting those.
func TestTeardownDeletesWhatEachCloudTagsAsTheBlocs(t *testing.T) {
	t.Parallel()

	for provider, tc := range map[string]struct {
		bloc, addressTag string
	}{
		"aws":   {bloc: "this-lab", addressTag: "this-lab"},
		"azure": {bloc: "this-lab", addressTag: "this-lab"},
		// GCP labels hold a cleaned form of the bloc's name.
		"gcp": {bloc: "This.Lab", addressTag: "this-lab"},
	} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()

			network := &listedNetwork{
				floating:  []*cpi.FloatingIP{{ID: "eip-1", Address: "192.0.2.1", Tags: blocTags(tc.addressTag)}},
				balancers: []*cpi.LoadBalancer{{ID: "lb-1", Name: "k8s-7f3a", Tags: []string{"managed-by=ocfp", "bloc=" + tc.bloc}}},
			}
			cfg := &config.Config{Name: tc.bloc, Provider: provider}

			got := planned(t, listedManager(t, cfg, network, commands.TeardownOptions{}))
			if want := []string{"floating_ip:eip-1", "loadbalancer:lb-1"}; !slices.Equal(got, want) {
				t.Errorf("planned %v, want %v", got, want)
			}
		})
	}
}

// An address with no label counts when the bloc's state file records its ID.
func TestTeardownDeletesARecordedAddressWithoutLabels(t *testing.T) {
	network := &listedNetwork{floating: []*cpi.FloatingIP{{ID: "ip-bare", Address: "192.0.2.3"}}}
	cfg := &config.Config{Name: "this-lab", Provider: "stackit"}
	recorded := &state.Resource{ID: "ip-bare", Type: "public_ip", Name: "this-lab-ops-0", Tags: blocTags("this-lab")}

	got := planned(t, listedManager(t, cfg, network, commands.TeardownOptions{Force: true}, recorded))
	if want := []string{"public_ip:ip-bare"}; !slices.Equal(got, want) {
		t.Errorf("planned %v, want %v", got, want)
	}

	line := namedAsLeft(t, listedManager(t, cfg, network, commands.TeardownOptions{Force: true, DryRun: true}, recorded))
	if line != "" {
		t.Errorf("a recorded address is named as left: %q", line)
	}
}

func TestTeardownCountsAnAddressFromBothListingsOnce(t *testing.T) {
	t.Parallel()

	network := &listedNetwork{
		floating: []*cpi.FloatingIP{{ID: "ip-own", Address: "192.0.2.1", Tags: blocTags("this-lab")}},
		public:   []*cpi.PublicIP{{ID: "ip-own", Address: "192.0.2.1", Labels: blocTags("this-lab")}},
	}
	cfg := &config.Config{Name: "this-lab", Provider: "stackit"}

	got := planned(t, listedManager(t, cfg, network, commands.TeardownOptions{PublicIPs: true}))
	if want := []string{"public_ip:ip-own"}; !slices.Equal(got, want) {
		t.Errorf("planned %v, want %v", got, want)
	}
}

// A network the bloc imported is shared, so a network interface on it counts
// only when its own label says so.
func TestTeardownTakesUnlabeledNICsOnlyFromItsOwnNetworks(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		properties map[string]interface{}
		want       []string
	}{
		"created": {want: []string{"network:net-1", "network_interface:nic-bare", "network_interface:nic-own"}},
		"imported": {
			properties: map[string]interface{}{"imported": true},
			want:       []string{"network_interface:nic-own"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			network := &listedNetwork{nics: []*cpi.NetworkInterface{
				{ID: "nic-own", NetworkID: "net-1", Labels: blocTags("this-lab")},
				{ID: "nic-other", NetworkID: "net-1", Labels: blocTags("other-lab")},
				{ID: "nic-bare", NetworkID: "net-1"},
			}}
			cfg := &config.Config{Name: "this-lab", Provider: "stackit"}
			recorded := &state.Resource{ID: "net-1", Type: "network", Name: "this-lab-net", Tags: blocTags("this-lab"), Properties: tc.properties}

			got := planned(t, listedManager(t, cfg, network, commands.TeardownOptions{}, recorded))
			if !slices.Equal(got, tc.want) {
				t.Errorf("planned %v, want %v", got, tc.want)
			}
		})
	}
}
