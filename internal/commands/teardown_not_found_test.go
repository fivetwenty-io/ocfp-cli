package commands_test

import (
	"context"
	"errors"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// An error isn't a not-found because its text holds "404", as the text of any
// error about VM 40412 does.
func TestTeardownTrustsOnlyATypedNotFound(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		gone bool
	}{
		"an error that names VM 40412": {err: errors.New("failed to delete VM 40412: no answer")},
		"a not-found": {
			err:  &cpi.ProviderError{Provider: "aws", Code: "NotFound", Message: "no such instance"},
			gone: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			opts := commands.TeardownOptions{Force: true}
			// No disk is marked to be kept, so the run gets as far as the delete.
			manager, cloud, _ := newKeptManagerOn(t, "aws", opts, false, keptBastion)
			cloud.deleteErr = tc.err

			err := manager.DeleteWithRetryForTest(context.Background(),
				&commands.ResourceToDelete{Type: "instance", ID: "40412", Name: "other"})
			if tc.gone && err != nil {
				t.Errorf("err=%v, want the resource counted as gone", err)
			}

			if !tc.gone && !errors.Is(err, tc.err) {
				t.Errorf("err=%v, want the delete's own error", err)
			}
		})
	}
}
