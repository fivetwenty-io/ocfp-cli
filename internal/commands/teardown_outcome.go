package commands

import (
	"fmt"
	"os"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// incompleteError names the resources that teardown couldn't delete, or
// returns nil when there are none. The reason for each is printed as it fails.
func incompleteError(failed []*ResourceToDelete) error {
	if len(failed) == 0 {
		return nil
	}

	return fmt.Errorf("%w, and these are still there: %s", ErrTeardownIncomplete, nameResources(failed))
}

// nameResources lists resources by type and name, with the ID where it differs
// from the name.
func nameResources(resources []*ResourceToDelete) string {
	names := make([]string, 0, len(resources))

	for _, resource := range resources {
		name := resource.Type + " " + resource.Name
		if resource.ID != "" && resource.ID != resource.Name {
			name += " (ID " + resource.ID + ")"
		}

		names = append(names, name)
	}

	return strings.Join(names, ", ")
}

// tellFinished prints how a teardown that didn't fail ended. It calls the
// teardown successful only when nothing was left in place along the way.
func (m *TeardownManager) tellFinished() {
	// A dry run says so on stderr, because its plan on stdout may be JSON.
	if m.options.DryRun {
		_, _ = fmt.Fprintf(os.Stderr, "\nDry run finished for bloc=%s. Nothing was deleted.\n", m.options.BlocName)

		return
	}

	if len(m.skipped) > 0 {
		logger.Get().Infow("Teardown completed, with resources left in place", "skipped", len(m.skipped))

		_, _ = fmt.Fprintf(os.Stdout, "\nTeardown completed for bloc=%s, and left these in place: %s\n",
			m.options.BlocName, nameResources(m.skipped))

		return
	}

	logger.Get().Info("✅ Teardown completed successfully!")

	_, _ = fmt.Fprintf(os.Stdout, "\n✅ Teardown completed successfully for bloc=%s\n", m.options.BlocName)
}
