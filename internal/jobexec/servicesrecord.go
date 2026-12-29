package jobexec

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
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
