package jobexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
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

// survey asks the director for its deployments, and then by name for each
// service that its list leaves out. The list says nothing about a deployment
// that the login may not read, and a service there may work, so the run goes
// on only with the director's word that it holds none.
//
// genesis asks through the director's own env file, since the services' env
// files may not be written yet.
func (x *servicesRun) survey(ctx context.Context) error {
	defer x.use(x.rs.Services[0])

	x.repo = filepath.Join(x.d.genesis.deployments, mgmtRepo)

	ok, err := fileExists(x.envFile())
	if err != nil {
		return stepFailed(err)
	}

	if !ok {
		return mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "there is no %s in the %s repository of the deployments directory, and genesis needs that env file to ask the %s director what it holds", filepath.Base(x.envFile()), mgmtRepo, x.tier.director)
	}

	x.listed, err = x.deployments(ctx, blocStepPreflight, blocenv.CodeServicesPreflightFailed, "--self")
	if err != nil {
		return err
	}

	var hidden []string

	for _, svc := range x.rs.Services {
		if slices.Contains(x.listed, svc.Deployment) {
			continue
		}

		out, exit, err := x.boshRead(ctx, blocStepPreflight, boshinventory.HeldArgs(svc.Deployment, "--self")...)
		if err != nil {
			return err
		}

		switch boshinventory.HeldFrom(exit, out.Bytes()) {
		case boshinventory.HeldNot:
		case boshinventory.HeldHidden:
			hidden = append(hidden, svc.Deployment)
		case boshinventory.HeldUnread:
			return mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "the %s director does not list %s, and its answer to a request for it by name does not say that it is not there (genesis exited %d%s), so nothing was changed; run %s again once the director answers", x.tier.director, svc.Deployment, exit, x.fatalNote(), x.tier.verb)
		}
	}

	if len(hidden) > 0 {
		return mgmtenv.Refuse(blocenv.CodeServicesStateMissing, "the %s director does not list %s, but it says that the login genesis uses may not read %s, so a service that works may be there and nothing was changed; give that login the right to read every deployment on the director, and run %s again", x.tier.director, names(hidden), itOrThem(len(hidden)), x.tier.verb)
	}

	return nil
}

// settleRecords brings the records in line with what survey learned, once
// the director has settled every service. It runs ahead of the env files,
// because a changed env file takes a service's marker away.
func (x *servicesRun) settleRecords() error {
	err := x.recordMarked()
	if err != nil {
		return err
	}

	return x.dropUnlisted()
}

// recordMarked writes the record of each service that has its marker and that
// the director lists, since an ocfp from before the records left only the
// marker. No other file makes a record: the update record and the gate marker
// name no service.
func (x *servicesRun) recordMarked() error {
	for _, svc := range x.rs.Services {
		marked, err := x.passed(svc)
		if err != nil {
			return err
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
// list, which survey has had it say it does not hold. That deployment is
// gone, and one that appears later under its name may be somebody else's.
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
		return mgmtenv.Refuse(blocenv.CodeServicesMissing, "this host holds no record of deploying %s, and the %s director holds no manifest of %s, so there is no finished deploy to update; %s", names(unbuilt), x.tier.director, itOrThem(len(unbuilt)), checkFirst(nil))
	}

	x.unrecorded = len(unrecorded) > 0

	return nil
}

// checkRecorded refuses a create over a service that the director lists and
// this host holds no record of, since a deploy could go over one that works
// and hand it new secrets. A request that adopts what is there goes on. The
// refusal names the update only where that verb takes the tier.
func (x *servicesRun) checkRecorded(gated, resuming bool) error {
	unrecorded, unread := x.unrecordedServices()
	if len(unrecorded) == 0 || x.s.adopt {
		return nil
	}

	deployments := make([]string, 0, len(unrecorded))
	for _, svc := range unrecorded {
		deployments = append(deployments, svc.Deployment)
	}

	update := ""
	if x.wholeTierListed() && (gated || resuming || len(unrecorded) == len(x.rs.Services)) {
		update = x.tier.updateVerb() + " takes over a tier that was built before, and "
	}

	return mgmtenv.Refuse(blocenv.CodeServicesStateMissing, "the %s director lists %s, but this host holds no record of deploying %s, so a deploy could go over a service that works; %s%s", x.tier.director, names(deployments), itOrThem(len(deployments)), update, checkFirst(unread))
}

// wholeTierListed reports whether the director lists every service.
func (x *servicesRun) wholeTierListed() bool {
	return !slices.ContainsFunc(x.rs.Services, func(svc blocenv.RenderedService) bool {
		return !slices.Contains(x.listed, svc.Deployment)
	})
}

// recordAdopted records every service that the director lists, once a create
// whose request adopts them has passed its checks. A run that then fails
// partway goes on without another adoption.
func (x *servicesRun) recordAdopted() error {
	if !x.s.adopt {
		return nil
	}

	unrecorded, _ := x.unrecordedServices()
	for _, svc := range unrecorded {
		err := x.record(svc)
		if err != nil {
			return err
		}
	}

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

// itOrThem is the pronoun for n deployments.
func itOrThem(n int) string {
	if n == 1 {
		return "it"
	}

	return "them"
}
