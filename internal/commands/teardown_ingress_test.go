package commands

import (
	"context"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// teardownIngressDNS must be a no-op when the resolved ingress
// provider is not tailscale — proving teardown never blocks on ingress DNS
// cleanup for providers that don't own DNS records here.
func TestTeardownIngressDNS_SkipsWhenNotTailscale(t *testing.T) {
	t.Parallel()

	m := &TeardownManager{config: &config.Config{}}
	if failed := m.teardownIngressDNS(context.Background()); len(failed) != 0 || len(m.skipped) != 0 {
		t.Fatalf("expected nothing to do, got failed %v and skipped %v", failed, m.skipped)
	}
}
