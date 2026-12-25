package commands_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// errListingRefused is what a listing the test breaks returns.
var errListingRefused = errors.New("listing refused")

// tdlCloud is a cloud whose listings fail one by one. A listing not named in
// fail succeeds and finds nothing, apart from guests.
type tdlCloud struct {
	fakeProviderCreds

	// fail maps a listing's name to the error it returns.
	fail map[string]error

	// guests is what the instance listing finds.
	guests []*cpi.Instance

	// deleted records every deletion.
	deleted []string
}

type (
	tdlCompute struct {
		cpi.ComputeManager
		cloud *tdlCloud
	}
	tdlStorage struct {
		cpi.StorageManager
		cloud *tdlCloud
	}
	tdlNetwork struct {
		cpi.NetworkManager
		cloud *tdlCloud
	}
	tdlSecurity struct {
		cpi.SecurityManager
		cloud *tdlCloud
	}
)

//nolint:ireturn
func (c *tdlCloud) ComputeManager() cpi.ComputeManager { return &tdlCompute{cloud: c} }

//nolint:ireturn
func (c *tdlCloud) StorageManager() cpi.StorageManager { return &tdlStorage{cloud: c} }

//nolint:ireturn
func (c *tdlCloud) NetworkManager() cpi.NetworkManager { return &tdlNetwork{cloud: c} }

//nolint:ireturn
func (c *tdlCloud) SecurityManager() cpi.SecurityManager { return &tdlSecurity{cloud: c} }

func (m *tdlCompute) ListInstances(context.Context, map[string]string) ([]*cpi.Instance, error) {
	if err := m.cloud.fail["instances"]; err != nil {
		return nil, err
	}

	return m.cloud.guests, nil
}

func (m *tdlCompute) GetInstance(_ context.Context, id string) (*cpi.Instance, error) {
	if err := m.cloud.fail["guest config"]; err != nil {
		return nil, err
	}

	return &cpi.Instance{ID: id, AvailabilityZone: "pve1", Volumes: []string{"vmdata:vm-" + id + "-disk-0"}}, nil
}

func (m *tdlCompute) ListKeyPairs(context.Context) ([]*cpi.KeyPair, error) {
	return nil, m.cloud.fail["key pairs"]
}

func (m *tdlCompute) DeleteInstance(_ context.Context, id string) error {
	m.cloud.deleted = append(m.cloud.deleted, id)

	return nil
}

func (m *tdlStorage) ListVolumes(context.Context, map[string]string) ([]*cpi.Volume, error) {
	return nil, m.cloud.fail["volumes"]
}

func (m *tdlStorage) ListSnapshots(context.Context, string, map[string]string) ([]*cpi.Snapshot, error) {
	return nil, m.cloud.fail["snapshots"]
}

func (m *tdlStorage) ListBuckets(context.Context) ([]*cpi.Bucket, error) {
	return nil, m.cloud.fail["buckets"]
}

func (m *tdlNetwork) ListNetworks(context.Context, map[string]string) ([]*cpi.Network, error) {
	if err := m.cloud.fail["networks"]; err != nil {
		return nil, err
	}

	return []*cpi.Network{{ID: "net-1", Name: "lab-one-net"}}, nil
}

func (m *tdlNetwork) ListSubnets(context.Context, string) ([]*cpi.Subnet, error) {
	return nil, m.cloud.fail["subnets"]
}

func (m *tdlNetwork) ListFloatingIPs(context.Context, map[string]string) ([]*cpi.FloatingIP, error) {
	return nil, m.cloud.fail["floating IPs"]
}

func (m *tdlNetwork) ListLoadBalancers(context.Context, map[string]string) ([]*cpi.LoadBalancer, error) {
	return nil, m.cloud.fail["load balancers"]
}

func (m *tdlNetwork) ListNetworkInterfaces(context.Context, map[string]string) ([]*cpi.NetworkInterface, error) {
	return nil, m.cloud.fail["network interfaces"]
}

func (m *tdlNetwork) ListPublicIPsWithFilters(context.Context, map[string]string) ([]*cpi.PublicIP, error) {
	return nil, m.cloud.fail["public IPs"]
}

func (m *tdlSecurity) ListSecurityGroups(context.Context, map[string]string) ([]*cpi.SecurityGroup, error) {
	return nil, m.cloud.fail["security groups"]
}

// tdlExecute runs a dry-run teardown of lab-one with the named listing
// failing.
func tdlExecute(t *testing.T, listing string, failure error, provider string, resources []*state.Resource, opts commands.TeardownOptions) error {
	t.Helper()

	_ = initTestLogger(t)

	cloud := &tdlCloud{
		fail:   map[string]error{listing: failure},
		guests: []*cpi.Instance{{ID: "101", Name: "lab-one-bastion", AvailabilityZone: "pve1"}},
	}

	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load("lab-one"); err != nil {
		t.Fatal(err)
	}

	for _, resource := range resources {
		if err = stateManager.AddResource(resource); err != nil {
			t.Fatal(err)
		}
	}

	opts.BlocName, opts.Provider, opts.DryRun = "lab-one", provider, true

	return commands.NewTeardownManager(&config.Config{Name: "lab-one", Provider: provider}, cloud, stateManager, &opts).
		Execute(context.Background())
}

func tdlRecordedNetwork() []*state.Resource {
	return []*state.Resource{{ID: "net-1", Type: "network", Name: "lab-one-net"}}
}

// A listing that fails is not an empty bloc. Every listing teardown makes has
// to fail the command and be named in the error.
func TestTeardown_FailsWhenAListingFails(t *testing.T) {
	cases := []struct {
		listing   string
		provider  string
		resources []*state.Resource
		opts      commands.TeardownOptions
		skip      string
	}{
		{listing: "instances", skip: "instance"},
		{listing: "key pairs", skip: "keypair"},
		{listing: "volumes", skip: "volume"},
		{listing: "snapshots", skip: "snapshot"},
		{listing: "buckets", skip: "bucket"},
		{listing: "networks", skip: "network"},
		{listing: "subnets", skip: "subnet"},
		{listing: "floating IPs", skip: "floating_ip"},
		{listing: "load balancers", skip: "loadbalancer"},
		{listing: "network interfaces", skip: "network_interface"},
		{listing: "security groups", skip: "security_group"},
		{listing: "public IPs", skip: "public_ip", opts: commands.TeardownOptions{PublicIPs: true}},
		{listing: "subnets", skip: "subnet", resources: tdlRecordedNetwork()},
		{listing: "network interfaces", skip: "network_interface", resources: tdlRecordedNetwork()},
		{listing: "instances", skip: "artifacts", resources: []*state.Resource{
			{ID: "lab-one-artifacts", Type: "artifacts", Name: "lab-one-artifacts"},
			{ID: "sg-1", Type: "security_group", Name: "lab-one-bosh"},
		}},
		{listing: "instances", provider: "pve", opts: commands.TeardownOptions{Nuke: true}, skip: "instance,volume"},
		{listing: "volumes", provider: "pve", opts: commands.TeardownOptions{Nuke: true}, skip: "volume"},
		{listing: "guest config", provider: "pve", opts: commands.TeardownOptions{Nuke: true}, skip: "volume"},
	}

	for _, tc := range cases {
		if tc.provider == "" {
			tc.provider = "stackit"
		}

		name := tc.listing
		if len(tc.resources) > 0 {
			name += " from state"
		}

		if tc.opts.Nuke {
			name += " in a nuke"
		}

		t.Run(name, func(t *testing.T) {
			err := tdlExecute(t, tc.listing, errListingRefused, tc.provider, tc.resources, tc.opts)
			if err == nil {
				t.Fatal("teardown succeeded without a listing it needs")
			}

			if !errors.Is(err, errListingRefused) {
				t.Errorf("the error drops the cause: %v", err)
			}

			for _, want := range []string{tc.listing, "--skip " + tc.skip} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error lacks %q: %v", want, err)
				}
			}

			// The way out the error names has to work.
			tc.opts.Skip = strings.Split(tc.skip, ",")

			if err = tdlExecute(t, tc.listing, errListingRefused, tc.provider, tc.resources, tc.opts); err != nil {
				t.Errorf("--skip %s doesn't leave the listing out: %v", tc.skip, err)
			}
		})
	}
}

// A run that wouldn't delete a type doesn't need its listing.
func TestTeardown_IgnoresAFailedListingItDoesNotNeed(t *testing.T) {
	err := tdlExecute(t, "buckets", errListingRefused, "stackit", nil, commands.TeardownOptions{Servers: true})
	if err != nil {
		t.Fatalf("--servers failed over the bucket listing: %v", err)
	}
}

// Proxmox can't list snapshots across guests, and a snapshot goes with its
// guest, so there is nothing to read.
func TestTeardown_DoesNotListSnapshotsOnProxmox(t *testing.T) {
	if err := tdlExecute(t, "snapshots", errListingRefused, "pve", nil, commands.TeardownOptions{}); err != nil {
		t.Fatalf("teardown failed over a listing Proxmox doesn't have: %v", err)
	}
}

// Something that is already gone is an answer, not a failed read.
func TestTeardown_TakesNotFoundAsGone(t *testing.T) {
	notFound := &cpi.ProviderError{Code: "NotFound", Message: "gone"}

	if err := tdlExecute(t, "subnets", notFound, "stackit", tdlRecordedNetwork(), commands.TeardownOptions{}); err != nil {
		t.Errorf("a recorded network that is gone failed the teardown: %v", err)
	}

	if err := tdlExecute(t, "guest config", notFound, "pve", nil, commands.TeardownOptions{Nuke: true}); err != nil {
		t.Errorf("a guest that went away during a nuke failed it: %v", err)
	}
}

// A real teardown that can't list something deletes nothing at all, and that
// includes the DNS records and the tunnel, which used to go first.
func TestTeardown_FailedListingChangesNothing(t *testing.T) {
	_ = initTestLogger(t)

	var hits atomic.Int32

	vault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"data":{"data":{}}}`))
	}))
	t.Cleanup(vault.Close)

	t.Setenv("VAULT_ADDR", vault.URL)
	t.Setenv("VAULT_TOKEN", "test-token")

	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load("ocfp-cf1-lab"); err != nil {
		t.Fatal(err)
	}

	cloud := &tdlCloud{
		fail:   map[string]error{"buckets": errListingRefused},
		guests: []*cpi.Instance{{ID: "101", Name: "ocfp-cf1-lab-bastion"}},
	}

	manager := commands.NewTeardownManager(cloudflareEnabledConfig(vault.URL), cloud, stateManager,
		&commands.TeardownOptions{BlocName: "ocfp-cf1-lab", Provider: "stackit", Force: true})

	if err = manager.Execute(context.Background()); err == nil {
		t.Fatal("teardown succeeded without the bucket listing")
	}

	if hits.Load() != 0 {
		t.Errorf("teardown reached the Cloudflare step, with %d vault requests", hits.Load())
	}

	if !slices.Equal(cloud.deleted, nil) {
		t.Errorf("teardown deleted %v", cloud.deleted)
	}
}
