package commands

import (
	"context"

	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// DeleteWithRetryForTest runs the deletion loop a teardown runs for one
// resource. A nil error is what removes the resource's state record.
func (m *TeardownManager) DeleteWithRetryForTest(ctx context.Context, resource *ResourceToDelete) error {
	return m.deleteResourceWithRetry(ctx, resource, logger.Get())
}
