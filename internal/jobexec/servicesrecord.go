package jobexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// serviceRecord is the name of the record that this host deployed svc. A
// services verb writes it, under the tier's state directory, right before it
// deploys the service, and it stays until a teardown removes the service.
// The service's marker cannot say this, because it goes whenever the service
// is about to change.
//
// The director lists a tier's deployments by names that any host would give
// them, so a listed service without a record may be somebody else's.
func serviceRecord(service string) string { return service + ".started" }

// recorded reports whether this host holds the record of svc. The error says
// why a record that is there does not count.
func (x *servicesRun) recorded(svc blocenv.RenderedService) (bool, error) {
	return x.recordHeld(serviceRecord(svc.Service), svc.Deployment)
}

// record writes the record of svc, unless this host holds it already.
func (x *servicesRun) record(svc blocenv.RenderedService) error {
	// A record that does not count is written again.
	if held, _ := x.recorded(svc); held {
		return nil
	}

	err := x.writeRecord(serviceRecord(svc.Service), startedRecord{Verb: x.tier.verb, Deployment: svc.Deployment})
	if err != nil {
		return stepFailed(fmt.Errorf("record that this host deploys %s: %w", svc.Deployment, err))
	}

	return nil
}

// recordMarked writes the record of each service that has its marker, since
// an ocfp from before the records left only that. It runs ahead of the env
// files, because a changed env file takes the marker away. genesis needs an
// env file to ask the director, so what the director lists is not known yet,
// and dropUnlisted settles that. No other file makes a record: the update
// record and the gate marker name no service.
func (x *servicesRun) recordMarked() error {
	for _, svc := range x.rs.Services {
		marked, err := fileExists(x.marker(svc))
		if err != nil {
			return stepFailed(err)
		}

		if !marked {
			continue
		}

		err = x.record(svc)
		if err != nil {
			return err
		}
	}

	return nil
}

// dropUnlisted removes the record of each service that the director does not
// list. That deployment is gone, and one that appears later under its name
// may be somebody else's.
func (x *servicesRun) dropUnlisted() error {
	for _, svc := range x.rs.Services {
		if slices.Contains(x.listed, svc.Deployment) {
			continue
		}

		err := os.Remove(filepath.Join(x.state, serviceRecord(svc.Service)))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return stepFailed(fmt.Errorf("remove the record of %s: %w", svc.Deployment, err))
		}
	}

	return nil
}

// checkBuilt refuses the update of a tier that did not pass its gate and
// whose first deploy did not finish. A tier with a record and no update under
// way belongs to a create that has not finished. A service without a record
// was deployed by a host that lost its state, by an earlier ocfp, or by
// somebody else, so the director says whether a deploy of it ever finished,
// by the manifest it holds only then. The update record alone does not count,
// since an earlier ocfp left it behind when it tore a tier down.
func (x *servicesRun) checkBuilt(ctx context.Context, resuming bool) error {
	unrecorded, _ := x.unrecordedServices()

	if !resuming && len(unrecorded) < len(x.rs.Services) {
		return mgmtenv.Refuse(blocenv.CodeServicesMissing, "%s has not finished building %s, so there is nothing to update; %s goes on with it", x.tier.createVerb(), x.rs.Env, x.tier.createVerb())
	}

	defer x.use(x.rs.Services[0])

	var unbuilt []string

	for _, svc := range unrecorded {
		x.use(svc)

		groups, err := x.manifestGroups(ctx, blocStepPreflight, blocenv.CodeServicesPreflightFailed)
		if err != nil {
			return err
		}

		if len(groups) == 0 {
			unbuilt = append(unbuilt, svc.Deployment)
		}
	}

	if len(unbuilt) > 0 {
		return mgmtenv.Refuse(blocenv.CodeServicesMissing, "this host holds no record of deploying %s, and the %s director holds no manifest of it, so no deploy of it ever finished and there is nothing to update; %s", names(unbuilt), x.tier.director, checkFirst(nil))
	}

	x.unrecorded = len(unrecorded) > 0

	return nil
}

// unrecordedServices returns the services that the director lists and this
// host holds no record of, with why the first record that is there and does
// not count does not.
func (x *servicesRun) unrecordedServices() ([]blocenv.RenderedService, error) {
	var (
		out    []blocenv.RenderedService
		unread error
	)

	for _, svc := range x.rs.Services {
		if !slices.Contains(x.listed, svc.Deployment) {
			continue
		}

		held, err := x.recorded(svc)
		if held {
			continue
		}

		out = append(out, svc)

		if unread == nil {
			unread = err
		}
	}

	return out, unread
}
