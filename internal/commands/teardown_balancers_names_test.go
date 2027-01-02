package commands_test

import (
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// A longer bloc name that fits a load balancer takes it.
func TestTeardownDoesNotNameALongerBlocsLoadBalancer(t *testing.T) {
	cfg := &config.Config{Name: "this-lab", Provider: "stackit"}
	opts := commands.TeardownOptions{DryRun: true, KnownBlocs: []string{"this-lab", "this-lab-two"}}
	network := balancersNamed("this-lab-web", "this-lab-two-web")

	line, err := leftBehind(t, listedManager(t, cfg, network, opts))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	if !strings.Contains(line, "this-lab-web") || strings.Contains(line, "this-lab-two-web") {
		t.Errorf("left behind: %q, want this-lab-web only", line)
	}
}
