package commands

import (
	"context"
	"net/http"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cloudflare"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// DeleteWithRetryForTest runs the deletion loop a teardown runs for one
// resource. A nil error is what removes the resource's state record.
func (m *TeardownManager) DeleteWithRetryForTest(ctx context.Context, resource *ResourceToDelete) error {
	return m.deleteResourceWithRetry(ctx, resource, logger.Get())
}

// FakeCloudflare puts an HTTP client in place of the one that a teardown
// deletes DNS records with, for the length of the test.
func FakeCloudflare(t *testing.T, client interface {
	Do(req *http.Request) (*http.Response, error)
}) {
	t.Helper()

	original := newCloudflareClient
	newCloudflareClient = func(token string) *cloudflare.Client { return cloudflare.NewClient(token, client) }

	t.Cleanup(func() { newCloudflareClient = original })
}

// ReportKeptForTest prints what a run says about the disks it kept.
func (m *TeardownManager) ReportKeptForTest() {
	m.reportKept()
}
