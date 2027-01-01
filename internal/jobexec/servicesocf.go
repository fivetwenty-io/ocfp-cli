package jobexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// verbServicesOCFCreate deploys the ocf tier's platform services through
// the bloc's OCF director: the Blacksmith broker, the app autoscaler, and
// the scheduler, in that order.
const verbServicesOCFCreate = "services.ocf.create"

// verbServicesOCFUpdate deploys every service of the ocf tier again, once
// services.ocf.create built and checked the tier, so that a changed env or
// kit reaches it.
const verbServicesOCFUpdate = "services.ocf.update"

//nolint:gochecknoglobals // the verbs' registrations, which the table needs
var (
	_ = registerVerb(verbs, &verbErrs, verb{name: verbServicesOCFCreate, cancelBudget: servicesBudget, run: runServicesOCFCreate})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbServicesOCFUpdate, cancelBudget: servicesBudget, run: runServicesOCFUpdate})
)

// servicesOCFTier is the ocf tier.
//
//nolint:gochecknoglobals // the tier's fixed description
var servicesOCFTier = servicesTier{verb: verbServicesOCFCreate, render: blocenv.RenderServicesOCF, director: "OCF", ocf: true}

// servicesOCFUpdateTier is the ocf tier, for the update verb.
//
//nolint:gochecknoglobals // the tier's fixed description
var servicesOCFUpdateTier = servicesTier{verb: verbServicesOCFUpdate, render: blocenv.RenderServicesOCF, director: "OCF", ocf: true, update: true}

// servicesOCFNames are the ocf tier's steps, one per service, in order.
var servicesOCFNames = []string{"blacksmith", "autoscaler", "scheduler"} //nolint:gochecknoglobals // the verb's fixed steps

// runServicesOCFCreate deploys the ocf tier's services onto the bloc of the
// host it runs on. It takes no arguments: the bloc comes from the host's
// enrollment, and the env files from the bloc config and vault.
func runServicesOCFCreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostServicesDeploy().create(ctx, servicesOCFTier, servicesOCFNames, j)
}

// runServicesOCFUpdate deploys the ocf tier's services again, onto the bloc
// of the host it runs on. It takes no arguments.
func runServicesOCFUpdate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostServicesDeploy().create(ctx, servicesOCFUpdateTier, servicesOCFNames, j)
}

// checkOCF refuses until CF has passed its gate and the OCF director lists
// it, since the broker's registration and the autoscaler's binding both
// need it, and checks that the tools those addons run are on this host.
func (x *servicesRun) checkOCF(context.Context) (string, error) {
	cfDeployment := x.in.Bloc + blocenv.OCFSuffix + "-" + cfState
	marker := filepath.Join(x.d.stateHome, cfState, x.in.Bloc+blocenv.OCFSuffix, "gate-passed")

	gated, err := fileExists(marker)
	if err != nil {
		return "", stepFailed(err)
	}

	if !gated {
		return "", mgmtenv.Refuse(blocenv.CodeServicesCFNotReady, "Cloud Foundry has not passed cf.create's gate on this bloc, and the broker's registration and the autoscaler's binding need it")
	}

	if !slices.Contains(x.listed, cfDeployment) {
		return "", mgmtenv.Refuse(blocenv.CodeServicesCFNotReady, "the OCF director lists no deployment %s, and the broker's registration and the autoscaler's binding need it", cfDeployment)
	}

	for _, tool := range []string{"cf", "jq"} {
		_, err = x.d.genesis.lookPath(tool)
		if err != nil {
			return "", mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "the %s CLI is not on this host's PATH, and the broker's registration runs it", tool)
		}
	}

	return "Cloud Foundry passed its gate and the OCF director lists it, and the cf and jq CLIs are on this host", nil
}

// dnsAliases gives the OCF director the bloc's runtime config of bosh-dns
// aliases before the tier deploys anything, so each service resolves CF's
// names and the other services' UIs through CF's HAProxy. cf.create gave it
// the same config, so this changes nothing unless the bloc's domains moved.
func (x *servicesRun) dnsAliases(ctx context.Context) (string, int, error) {
	msg, err := x.ensureDNSAliases(ctx, x.aliases, "the OCF director", blocenv.CodeServicesDNSAliasesFailed)

	return msg, 0, err
}

// cfAddon runs `genesis <env> do <name>` in the service's repository with
// CF's names reaching HAProxy through the run's edge, since the bloc's DNS
// does not yet name CF, and every private address reached directly.
func (x *servicesRun) cfAddon(name string) serviceAddon {
	run := x.addon(name)

	return func(ctx context.Context, svc blocenv.RenderedService) error {
		err := x.openEdge()
		if err != nil {
			return err
		}

		x.d.genesis.environ = x.edgeEnv()
		defer func() { x.d.genesis.environ = x.environ }()

		return run(ctx, svc)
	}
}

// cfTrustBroker redeploys Cloud Foundry so that its router trusts the
// broker's certificate. Blacksmith's broker CA is first generated during
// Blacksmith's own deploy, after CF was deployed, so until CF is deployed
// again the router does not trust it and the broker's registration fails
// with "526 Invalid SSL Certificate". The CF kit adds the Blacksmith CA to
// its trust once Blacksmith's exodus data holds it. CF's env has the same
// name as the service's, and its env file was rendered by the CF create
// step, so this only runs the deploy in CF's repository.
//
// The deploy takes CF's lock, which the CF verbs and the console's deploy
// take, so that nothing else deploys CF at the same time. It does not wait
// for another run to give the lock back, past the brief retry every claim
// of a lock makes, and refuses. It is an update of CF, so it
// writes CF's update record first. A deploy that fails leaves CF partway
// through that update, so CF loses its gate, and cf.update finishes it. A
// deploy that succeeds leaves CF's gate as it was.
func (x *servicesRun) cfTrustBroker(ctx context.Context, svc blocenv.RenderedService) error {
	dir := filepath.Join(x.d.stateHome, cfState, x.in.Bloc+blocenv.OCFSuffix)

	unlock, err := lockEnvState(ctx, dir)
	if errors.Is(err, errEnvLockHeld) {
		// The lock says nothing of its holder.
		return mgmtenv.Refuse(blocenv.CodeServicesEnvBusy, "another job on this host holds CF's lock, and this run can't tell which job, so this run leaves CF alone and has not deployed it to trust %s's broker; run this verb again once that job ends", svc.Deployment)
	}

	if err != nil {
		return err
	}

	defer unlock()

	record := filepath.Join(dir, updatePendingFile)

	updating, err := fileExists(record)
	if err != nil {
		return stepFailed(err)
	}

	if !updating {
		err = os.WriteFile(record, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
		if err != nil {
			return stepFailed(fmt.Errorf("write CF's update record: %w", err))
		}
	}

	repo := x.repo
	x.repo = filepath.Join(x.d.genesis.deployments, "cf")

	defer func() { x.repo = repo }()

	code, err := x.runGenesis(ctx, svc.Service, nil, genesisDeployArgs()...)
	if err != nil || code != 0 {
		gone := os.Remove(filepath.Join(dir, "gate-passed"))
		if gone != nil && !errors.Is(gone, os.ErrNotExist) {
			return stepFailed(fmt.Errorf("remove CF's gate marker after its deploy failed: %w", gone))
		}
	}

	if err != nil {
		return err
	}

	if code != 0 {
		return mgmtenv.Refuse(svc.Code, "genesis deploy of CF exited %d, so its router would not trust %s's broker, and CF no longer passes its gate; %s finishes CF's deploy, and then this verb registers the broker; the job's log holds its output", code, svc.Deployment, verbCFUpdate)
	}

	if !updating {
		err = os.Remove(record)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return stepFailed(fmt.Errorf("remove CF's update record: %w", err))
		}
	}

	return nil
}

// openEdge gives the run its CF_HOME and its edge.
func (x *servicesRun) openEdge() error {
	if x.edge != nil {
		return nil
	}

	home := filepath.Join(x.state, "cf-home")

	err := os.RemoveAll(home)
	if err == nil {
		err = os.MkdirAll(home, 0o700)
	}

	if err != nil {
		return stepFailed(fmt.Errorf("make the CF_HOME of the run: %w", err))
	}

	x.home = home

	e, err := startCFEdge(x.s.dial, x.rs.HAProxyIP, x.rs.SystemDomain)
	if err != nil {
		return stepFailed(err)
	}

	x.edge = e

	return nil
}

// edgeEnv is the host's environment with the edge as the HTTPS proxy, the
// run's CF_HOME, and every address the addons reach directly kept off the
// proxy: the directors, the bloc's vault, the broker, and the private
// ranges. The edge forwards CF's names alone, so anything else sent to it
// would be refused.
func (x *servicesRun) edgeEnv() []string {
	direct := []string{x.rs.DirectorIP, x.rs.MgmtDirectorIP}

	for _, svc := range x.rs.Services {
		if svc.StaticIP != "" {
			direct = append(direct, svc.StaticIP)
		}
	}

	addr, err := x.s.vaultAddr(x.in.Bloc)
	if err == nil {
		direct = append(direct, addrHost(addr))
	}

	return cfAddonEnv(x.environ, x.edge.URL(), x.home, direct)
}
