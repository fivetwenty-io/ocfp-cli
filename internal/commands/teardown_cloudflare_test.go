package commands

import (
	"context"
	"testing"
)

// teardownCloudflare must be a no-op when cloudflare is disabled, proving
// teardown never blocks on a missing tunnel.
func TestTeardownCloudflare_NoopWhenDisabled(t *testing.T) {
	m := &TeardownManager{options: &TeardownOptions{BlocName: "ocfp-lab-test"}}
	if failed := m.teardownCloudflare(context.Background()); len(failed) != 0 || len(m.skipped) != 0 {
		t.Fatalf("expected nothing to do, got failed %v and skipped %v", failed, m.skipped)
	}
}
