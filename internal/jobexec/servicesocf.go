package jobexec

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// verbServicesOCFCreate deploys the ocf tier's platform services through
// the bloc's OCF director: the Blacksmith broker, the app autoscaler, and
// the scheduler, in that order.
const verbServicesOCFCreate = "services.ocf.create"

// servicesPrivateNets are the private ranges that the ocf tier's addons
// reach directly, with the edge kept for CF's names alone. The director,
// the vault, and the broker all sit in them.
var servicesPrivateNets = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8", "localhost"} //nolint:gochecknoglobals // fixed ranges

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbServicesOCFCreate, cancelBudget: servicesBudget, run: runServicesOCFCreate})

// servicesOCFTier is the ocf tier.
//
//nolint:gochecknoglobals // the tier's fixed description
var servicesOCFTier = servicesTier{verb: verbServicesOCFCreate, render: blocenv.RenderServicesOCF, director: "OCF", ocf: true}

// servicesOCFNames are the ocf tier's steps, one per service, in order.
var servicesOCFNames = []string{"blacksmith", "autoscaler", "scheduler"} //nolint:gochecknoglobals // the verb's fixed steps

// runServicesOCFCreate deploys the ocf tier's services onto the bloc of the
// host it runs on. It takes no arguments: the bloc comes from the host's
// enrollment, and the env files from the bloc config and vault.
func runServicesOCFCreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostServicesDeploy().create(ctx, servicesOCFTier, servicesOCFNames, j)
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
		u, err := url.Parse(addr)
		if err == nil && u.Hostname() != "" {
			direct = append(direct, u.Hostname())
		}
	}

	direct = append(direct, servicesPrivateNets...)

	kept := make([]string, 0, len(direct))
	for _, d := range direct {
		if d != "" && !slices.Contains(kept, d) {
			kept = append(kept, d)
		}
	}

	none := strings.Join(kept, ",")

	return append(cfChildEnv(x.environ, x.edge.URL(), x.home), "NO_PROXY="+none, "no_proxy="+none)
}
