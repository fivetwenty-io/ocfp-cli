package commands_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

var errNoBalancerListing = errors.New("load balancer API refused")

// stackitBalancers lists load balancers as STACKIT does. They carry no labels,
// so a filtered listing returns none.
type stackitBalancers struct {
	listedNetwork
	err error
}

func (n *stackitBalancers) ListLoadBalancers(_ context.Context, filters map[string]string) ([]*cpi.LoadBalancer, error) {
	if len(filters) > 0 {
		return nil, nil
	}

	return n.balancers, n.err
}

func balancersNamed(names ...string) *stackitBalancers {
	network := &stackitBalancers{}
	for _, name := range names {
		network.balancers = append(network.balancers, &cpi.LoadBalancer{ID: name, Name: name})
	}

	return network
}

// leftBehind runs the teardown and returns the line that names the load
// balancers it left, or "".
func leftBehind(t *testing.T, manager *commands.TeardownManager) (string, error) {
	t.Helper()

	var err error

	out := printed(t, func() { err = manager.Execute(context.Background()) })

	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Left behind") {
			return line, err
		}
	}

	return "", err
}

// A teardown can't tell by a label whose a STACKIT load balancer is, so it
// names the ones whose names fit the bloc and deletes none.
func TestTeardownNamesTheStackitLoadBalancersItLeaves(t *testing.T) {
	cfg := &config.Config{Name: "this-lab", Provider: "stackit"}
	recorded := &state.Resource{ID: "net-1", Type: "network", Name: "this-lab-net", Tags: blocTags("this-lab")}

	for name, tc := range map[string]struct {
		opts     commands.TeardownOptions
		recorded []*state.Resource
	}{
		"forced":                {opts: commands.TeardownOptions{Force: true}},
		"a dry run":             {opts: commands.TeardownOptions{DryRun: true}},
		"from the state file":   {opts: commands.TeardownOptions{DryRun: true}, recorded: []*state.Resource{recorded}},
		"the network selection": {opts: commands.TeardownOptions{DryRun: true, Network: true}},
	} {
		t.Run(name, func(t *testing.T) {
			network := balancersNamed("this-lab-web", "edge")

			got := planned(t, listedManager(t, cfg, network, tc.opts, tc.recorded...))
			if slices.ContainsFunc(got, func(entry string) bool { return strings.HasPrefix(entry, "loadbalancer:") }) {
				t.Errorf("planned %v, want no load balancer", got)
			}

			line, err := leftBehind(t, listedManager(t, cfg, network, tc.opts, tc.recorded...))
			if err != nil {
				t.Fatalf("execute: %v", err)
			}

			if !strings.Contains(line, "load balancer this-lab-web (ID this-lab-web)") || strings.Contains(line, "edge") {
				t.Errorf("left behind: %q, want this-lab-web and not edge", line)
			}
		})
	}
}

//nolint:paralleltest // it swaps standard output
func TestTeardownStopsWhenItCannotListStackitLoadBalancers(t *testing.T) {
	cfg := &config.Config{Name: "this-lab", Provider: "stackit"}
	network := balancersNamed()
	network.err = errNoBalancerListing

	for name, tc := range map[string]struct {
		opts  commands.TeardownOptions
		stops bool
	}{
		"forced":    {opts: commands.TeardownOptions{Force: true}, stops: true},
		"a dry run": {opts: commands.TeardownOptions{DryRun: true}, stops: true},
		"left out":  {opts: commands.TeardownOptions{Force: true, Skip: []string{"loadbalancer"}}},
		"volumes":   {opts: commands.TeardownOptions{Force: true, Volumes: true}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := leftBehind(t, listedManager(t, cfg, network, tc.opts))
			if errors.Is(err, errNoBalancerListing) != tc.stops || (!tc.stops && err != nil) {
				t.Errorf("err = %v, want a stop: %v", err, tc.stops)
			}
		})
	}
}
