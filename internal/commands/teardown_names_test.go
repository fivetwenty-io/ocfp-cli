package commands_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// namesCompute lists key pairs and no guests.
type namesCompute struct {
	nukeCompute
	keyPairs []string
}

func (c *namesCompute) ListKeyPairs(_ context.Context) ([]*cpi.KeyPair, error) {
	pairs := make([]*cpi.KeyPair, 0, len(c.keyPairs))
	for _, name := range c.keyPairs {
		pairs = append(pairs, &cpi.KeyPair{ID: name, Name: name})
	}

	return pairs, nil
}

// namesStorage lists buckets.
type namesStorage struct {
	nukeStorage
	buckets []string
}

func (s *namesStorage) ListBuckets(_ context.Context) ([]*cpi.Bucket, error) {
	buckets := make([]*cpi.Bucket, 0, len(s.buckets))
	for _, name := range s.buckets {
		buckets = append(buckets, &cpi.Bucket{Name: name})
	}

	return buckets, nil
}

type namesProvider struct {
	fakeProviderCreds
	compute *namesCompute
	storage *namesStorage
}

//nolint:ireturn
func (p *namesProvider) ComputeManager() cpi.ComputeManager { return p.compute }

//nolint:ireturn
func (p *namesProvider) StorageManager() cpi.StorageManager { return p.storage }

// A key pair or a bucket has no tag, so its name has to be one that ocfp gives
// bloc "lab", whole. A name that only holds the bloc's name isn't enough.
func TestTeardownTakesOnlyTheNamesOcfpGivesTheBloc(t *testing.T) {
	t.Parallel()

	own := []string{
		"lab-mgmt-bosh", "lab-ocf-bosh", "lab-mgmt-artifacts", "lab-ocf-artifacts",
		"lab-mgmt-shield", "lab-ocf-shield", "lab-ocf-cf", "lab-ocf-cf-droplets",
		"lab-ocf-cf-packages", "lab-ocf-cf-buildpacks", "lab-ocf-cf-resource-pool",
		"lab-bosh", "lab-shield-backups", "lab-extra-data",
	}
	others := []string{
		"x-lab-mgmt-bosh", "lab-two-mgmt-bosh", "lab-two-ocf-cf-droplets", "collaboration",
		"lab", "lab-mgmt-bosh-old", "shared-data",
	}

	provider := &namesProvider{
		compute: &namesCompute{keyPairs: []string{"lab-keypair", "x-lab-keypair", "lab-keypair-old", "lab-two-keypair"}},
		storage: &namesStorage{buckets: append(slices.Clone(own), others...)},
	}

	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("state manager: %v", err)
	}

	if _, err = stateManager.Load("lab"); err != nil {
		t.Fatalf("load state: %v", err)
	}

	cfg := &config.Config{Name: "lab", Provider: "stackit"}
	cfg.Buckets = []config.BucketConfig{{Name: "lab-extra-data"}, {Name: "shared-data"}}

	manager := commands.NewTeardownManager(cfg, provider, stateManager, &commands.TeardownOptions{BlocName: "lab"})

	planned, err := manager.DiscoverResourcesForTest(context.Background())
	if err != nil {
		t.Fatalf("discover: %v", err)
	}

	var got []string

	for _, resource := range planned {
		got = append(got, resource.Type+":"+resource.Name)
	}

	want := []string{"keypair:lab-keypair"}
	for _, name := range own {
		want = append(want, "bucket:"+name)
	}

	slices.Sort(got)
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Errorf("planned\n got: %s\nwant: %s", strings.Join(got, " "), strings.Join(want, " "))
	}
}
