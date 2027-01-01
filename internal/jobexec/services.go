package jobexec

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// servicesBudget is how long a services verb has to stop once a cancel
// arrives. Genesis gets an interrupt and most of it to stop, and the ocf
// tier's addons may be partway through a cf command when it comes.
const servicesBudget = 120 * time.Second

// servicesState is the directory under ocfp's state home that holds each
// tier's lock, the record of each service this host deployed, the marker of
// each one that passed its check, and the tier's gate marker.
const servicesState = "services"

// servicesDeployArgs are what every service's deploy runs: Genesis fixes
// what its checks find, answers yes, and keeps secrets out of its output.
func servicesDeployArgs() []string { return []string{"deploy", "-F", "-y", "--redact"} }

// servicesDeploy is the services verbs, with what they read from their
// host made explicit. Its blocDeploy's inputs is not read, since the
// services render from inputs of their own.
type servicesDeploy struct {
	blocDeploy

	// inputs gathers what the tier's env files are rendered from.
	inputs func(bloc string) (blocenv.ServicesInputs, error)

	// migrated reports whether the bloc's vault-migrated marker exists,
	// which every step that writes a secret needs.
	migrated func(bloc string) (bool, error)

	// vaultAddr is the address of the vault that holds the bloc's secrets.
	vaultAddr func(bloc string) (string, error)

	// missingBuckets returns which of names the artifacts store lacks.
	missingBuckets func(ctx context.Context, ep artifacts.Endpoint, creds artifacts.Credentials, names []string) ([]string, error)

	// capabilities returns what the host's token for the bloc's vault may
	// do at each of paths.
	capabilities func(ctx context.Context, bloc string, paths []string) (map[string][]string, error)

	// writeSecret writes data at path in the bloc's vault.
	writeSecret func(bloc, path string, data map[string]any) error

	// password makes a new password.
	password func() (string, error)

	// dial opens the edge's connections to HAProxy.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)

	// shieldDial opens the connections to SHIELD's API, which the store
	// step registers SHIELD's store through.
	shieldDial func(ctx context.Context, network, addr string) (net.Conn, error)

	// jumpboxUsers is the request's envJumpboxUsers, which the mgmt tier
	// renders the jumpbox's logins from.
	jumpboxUsers string

	// agentExcludedRequest is the request's envShieldAgentExcluded, the
	// deployments the run adds to the bloc config's agent-excluded ones.
	agentExcludedRequest string

	// adopt is whether the request says that the services the director
	// lists were built elsewhere and are to be taken over.
	adopt bool
}

// servicesTier is what tells the two verbs apart.
type servicesTier struct {
	// verb is the verb's name.
	verb string

	// render renders the tier's env files.
	render func(blocenv.ServicesInputs) (blocenv.RenderedServices, error)

	// director names the director that deploys the tier, as the verb's
	// messages say it.
	director string

	// ocf is set for the ocf tier, whose director is the OCF director and
	// whose preflight checks CF in place of the SHIELD buckets and the
	// approle policy.
	ocf bool

	// update is set for the update verbs, which deploy every service of a
	// tier that was built and checked, and refuse a tier that was not.
	update bool
}

// createVerb is the verb that builds the tier.
func (t servicesTier) createVerb() string {
	if t.ocf {
		return verbServicesOCFCreate
	}

	return verbServicesMgmtCreate
}

// updateVerb is the verb that deploys the tier again.
func (t servicesTier) updateVerb() string {
	if t.ocf {
		return verbServicesOCFUpdate
	}

	return verbServicesMgmtUpdate
}

// servicesRun is one run of either verb.
type servicesRun struct {
	*blocRun

	s    servicesDeploy
	tier servicesTier

	// rs is the tier's rendered services.
	rs blocenv.RenderedServices

	// aliases is the OCF director's runtime config of bosh-dns aliases,
	// which the ocf tier renders.
	aliases blocenv.RenderedDNSAliases

	// agentExcluded are the bloc's agent-excluded deployments, which the
	// SHIELD step checks the agent's runtime config keeps the agent off.
	agentExcluded []string

	// listed is what the director listed in the preflight, and pending
	// the services whose step will deploy them.
	listed  []string
	pending map[string]bool

	// updateAll is set for an update of a tier that passed its gate, which
	// deploys every service. An update that finishes one that stopped
	// partway deploys only the services that run did not finish.
	updateAll bool

	// unrecorded is set for an update that takes over services this host
	// holds no record of.
	unrecorded bool

	// edge and home are the CONNECT proxy and the CF_HOME of the ocf
	// tier's addons, which the first addon that reaches CF opens and the
	// run's end closes. environ is the host's environment.
	edge    *cfEdge
	home    string
	environ []string
}

// newRun starts a run of the tier's verb.
func (s servicesDeploy) newRun(t servicesTier, j Job) *servicesRun {
	k := blocKind{
		verb: t.verb, state: servicesState,
		configMissing: blocenv.CodeServicesConfigMissing, handEdited: blocenv.CodeServicesEnvHandEdited,
		busy: blocenv.CodeServicesEnvBusy, mgmtDown: blocenv.CodeServicesDirectorDown,
		deployFailed: blocenv.CodeServicesPreflightFailed,
	}

	return &servicesRun{blocRun: newBlocRun(s.blocDeploy, k, j), s: s, tier: t, environ: s.genesis.environ}
}

// create runs the tier's steps: render, preflight, one step per service,
// and the gate. For an update tier it is the update's steps, which are the
// same.
func (s servicesDeploy) create(ctx context.Context, t servicesTier, names []string, j Job) (int, error) {
	x := s.newRun(t, j)
	defer x.close()

	steps := []blocStep{
		{blocStepRender, x.coded(blocenv.CodeServicesConfigMissing, x.render)},
		{blocStepPreflight, x.coded(blocenv.CodeServicesPreflightFailed, x.preflight)},
	}

	if t.ocf {
		steps = append(steps, blocStep{blocStepDNSAliases, x.coded(blocenv.CodeServicesDNSAliasesFailed, x.dnsAliases)})
	}

	for _, name := range names {
		steps = append(steps, blocStep{name, func(ctx context.Context) (string, int, error) {
			svc, ok := x.service(name)
			if !ok {
				return "", 0, mgmtenv.Refuse(blocenv.CodeServicesConfigMissing, "the %s tier rendered no env file for %s", x.tier.director, name)
			}

			return x.coded(svc.Code, func(ctx context.Context) (string, int, error) { return x.deployService(ctx, svc) })(ctx)
		}})
	}

	steps = append(steps, blocStep{blocStepGate, x.coded(blocenv.CodeServicesGateFailed, x.gate)})

	return x.runSteps(ctx, steps)
}

// coded makes every failure of fn leave as a refusal, as the CF verbs do.
func (x *servicesRun) coded(code string, fn func(context.Context) (string, int, error)) func(context.Context) (string, int, error) {
	return codedStep(code, fn)
}

// close stops the run's edge and removes its CF_HOME.
func (x *servicesRun) close() {
	if x.edge != nil {
		x.edge.Close()
		x.edge = nil
	}

	if x.home != "" {
		_ = os.RemoveAll(x.home)
	}
}

// service is the rendered service of name.
func (x *servicesRun) service(name string) (blocenv.RenderedService, bool) {
	i := slices.IndexFunc(x.rs.Services, func(s blocenv.RenderedService) bool { return s.Service == name })
	if i < 0 {
		return blocenv.RenderedService{}, false
	}

	return x.rs.Services[i], true
}

// use points the run's genesis calls and env file at svc's repository.
func (x *servicesRun) use(svc blocenv.RenderedService) {
	x.rendered = svc.Rendered
	x.repo = filepath.Join(x.d.genesis.deployments, svc.Repo)
}

// marker is the file that records that svc passed its check.
func (x *servicesRun) marker(svc blocenv.RenderedService) string {
	return filepath.Join(x.state, svc.Service+".passed")
}

// render renders every env file of the tier in memory, from the bloc config
// and vault, and checks that each service's repository exists. The
// preflight writes them, once it knows nothing else acts on the tier.
func (x *servicesRun) render(context.Context) (string, int, error) {
	bloc, err := x.d.bloc()
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeServicesConfigMissing, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	in, err := x.s.inputs(bloc)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if !x.tier.ocf {
		in.JumpboxUsers, err = blocenv.DecodeJumpboxUsers(x.s.jumpboxUsers)
		if err != nil {
			return "", 0, stepFailed(err)
		}
	}

	in.AgentExcludedDeployments, err = agentExcluded(in.AgentExcludedDeployments, x.s.agentExcludedRequest)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	x.in = in.Inputs
	x.agentExcluded = in.AgentExcludedDeployments

	x.rs, err = x.tier.render(in)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if x.tier.ocf {
		x.aliases, err = blocenv.RenderOCFDNSAliases(in.Inputs, blocenv.CodeServicesConfigMissing)
		if err != nil {
			return "", 0, stepFailed(err)
		}
	}

	for _, svc := range x.rs.Services {
		info, err := os.Stat(filepath.Join(x.d.genesis.deployments, svc.Repo, ".genesis"))
		if err != nil || !info.IsDir() {
			return "", 0, mgmtenv.Refuse(blocenv.CodeServicesConfigMissing, "the deployments directory has no %s repository, a directory with a .genesis directory in it, to hold the env file", svc.Repo)
		}
	}

	x.use(x.rs.Services[0])
	x.state = filepath.Join(x.d.stateHome, servicesState, x.rs.Env)

	names := make([]string, 0, len(x.rs.Services))
	for _, svc := range x.rs.Services {
		names = append(names, svc.Repo)
	}

	return fmt.Sprintf("rendered %s.yml in the %s repositories from the bloc config and vault", x.rs.Env, strings.Join(names, ", ")), 0, nil
}

// preflight claims the tier, checks the vault has migrated, asks the director
// what it holds of the tier, writes every env file, checks what the tier
// needs, and refuses a tier that this verb already built and checked. It
// writes no record and no env file before the director has said, for every
// service, that it lists it or that it does not hold it.
func (x *servicesRun) preflight(ctx context.Context) (string, int, error) {
	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.checkMigrated(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.survey(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.settleRecords()
	if err != nil {
		return "", 0, err
	}

	passed, err := fileExists(x.gatePassed())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	resuming, err := fileExists(x.updatePending())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if !x.tier.update {
		err = x.checkRecorded(passed, resuming)
		if err != nil {
			return "", 0, err
		}
	}

	written, err := x.writeEnvFiles(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.markPending()
	if err != nil {
		return "", 0, err
	}

	if x.tier.update {
		err = x.claimUpdate(ctx, passed, resuming)
	} else {
		err = x.claimCreate(passed, resuming)
	}

	if err != nil {
		return "", 0, err
	}

	var checked string

	if x.tier.ocf {
		checked, err = x.checkOCF(ctx)
	} else {
		checked, err = x.checkMgmt(ctx)
	}

	if err != nil {
		return "", 0, err
	}

	if x.tier.update {
		err = x.startUpdate()
	} else {
		err = x.recordAdopted()
	}

	if err != nil {
		return "", 0, err
	}

	known := ""
	if x.unrecorded {
		known = "this host holds no record of deploying some of the tier's services, but the " + x.tier.director + " director holds the manifest of a deploy of each that finished, "
	}

	return known + fmt.Sprintf("the bloc's vault has migrated, the %s director answers, %s, and %s", x.tier.director, checked, written), 0, nil
}

// removeGate removes the tier's gate marker, which a missing one leaves as
// it is.
func (x *servicesRun) removeGate() error {
	err := os.Remove(x.gatePassed())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return stepFailed(fmt.Errorf("remove the gate marker of %s: %w", x.rs.Env, err))
	}

	return nil
}

// claimCreate refuses a tier that create already built and checked. A tier
// partway through an update has services that the update has not reached, so
// create deploys them in place of refusing the tier.
//
// The gate marker of any other tier belongs to one that has lost a service,
// so it goes, because a run that stops short of the gate must not leave it
// behind. An update keeps the marker of the healthy tier until every check
// has passed, since a refusal before then has changed nothing.
func (x *servicesRun) claimCreate(gated, resuming bool) error {
	if gated && len(x.pending) == 0 && !resuming {
		return mgmtenv.Refuse(blocenv.CodeServicesExists, "%s already built and checked every service of %s, and the %s director still lists each one", x.tier.verb, x.rs.Env, x.tier.director)
	}

	return x.removeGate()
}

// claimUpdate refuses a tier that the update has nothing to update: one
// whose director no longer lists every service, or whose first deploy did not
// finish as far as checkBuilt can tell. A service whose env file just changed
// has lost its marker, which is no reason to refuse. For a tier that passed
// its gate, it then marks every service pending, so that each one is
// deployed, whether or not its env file changed. For any other, the services
// without a marker are the ones left to deploy, and the listing already
// marked them pending.
func (x *servicesRun) claimUpdate(ctx context.Context, gated, resuming bool) error {
	var gone []string

	for _, svc := range x.rs.Services {
		if !slices.Contains(x.listed, svc.Deployment) {
			gone = append(gone, svc.Deployment)
		}
	}

	if len(gone) > 0 {
		return mgmtenv.Refuse(blocenv.CodeServicesMissing, "the %s director does not list %s, so the tier is not whole and there is nothing to update; %s builds it", x.tier.director, names(gone), x.tier.createVerb())
	}

	if !gated {
		return x.checkBuilt(ctx, resuming)
	}

	x.updateAll = true

	for _, svc := range x.rs.Services {
		x.pending[svc.Service] = true
	}

	return nil
}

// startUpdate is the last thing the update's preflight does, once every
// check has passed, since the next step changes the tier. It writes the
// update record, writes the record of each service that has none, removes
// the marker of every service when the update deploys them all, so that each
// marker from here on records a service that took the update, and only then
// removes the gate. Each comes before
// the next, so that a run stopped between them still leaves the update or
// create something to finish.
func (x *servicesRun) startUpdate() error {
	err := x.writeUpdatePending()
	if err != nil {
		return err
	}

	for _, svc := range x.rs.Services {
		err = x.record(svc)
		if err != nil {
			return err
		}
	}

	if x.updateAll {
		for _, svc := range x.rs.Services {
			err = os.Remove(x.marker(svc))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return stepFailed(fmt.Errorf("remove the marker of %s: %w", svc.Deployment, err))
			}
		}
	}

	return x.removeGate()
}

// claim takes the tier's lock, refuses while genesis acts on the env, and
// refuses a director that does not answer.
func (x *servicesRun) claim(ctx context.Context) error {
	err := os.MkdirAll(x.state, 0o700)
	if err != nil {
		return stepFailed(fmt.Errorf("make the state directory of %s: %w", x.rs.Env, err))
	}

	f, err := os.OpenFile(filepath.Join(x.state, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the tier's own lock under ocfp's state home
	if err != nil {
		return stepFailed(fmt.Errorf("open the lock of %s: %w", x.rs.Env, err))
	}

	err = lockServices(ctx, f)
	if err != nil {
		_ = f.Close()

		// The lock says nothing of its holder.
		return mgmtenv.Refuse(blocenv.CodeServicesEnvBusy, "another job on this host holds the lock of %s, and this run can't tell which job", x.rs.Env)
	}

	x.unlock = func() { unlockClose(f) }

	procs, err := x.d.procs()
	if err != nil {
		return stepFailed(fmt.Errorf("list the host's processes: %w", err))
	}

	for _, p := range procs {
		if p.pid != x.d.self && actsOnEnv(p, x.rs.Env, x.repo) && (x.d.aside == nil || !x.d.aside(p.pid)) {
			return mgmtenv.Refuse(blocenv.CodeServicesEnvBusy, "genesis is running for %s as process %d, so this run leaves the env alone", x.rs.Env, p.pid)
		}
	}

	if !x.d.probe(ctx, net.JoinHostPort(x.rs.DirectorIP, mgmtDirectorPort)) {
		return mgmtenv.Refuse(blocenv.CodeServicesDirectorDown, "the %s director of the bloc does not answer on port %s, and the services of %s deploy through it", x.tier.director, mgmtDirectorPort, x.rs.Env)
	}

	return nil
}

// servicesLockTries and servicesLockPause bound how long the claim waits
// for the tier's lock. A run gives its lock back through unlockClose, which
// a forked copy of its file cannot hold up. A run that was killed never
// gives it back, and the lock then stays held while a process it started
// still holds a copy of its file before running its program, so the claim
// tries again briefly before it calls the tier busy.
const (
	servicesLockTries = 20
	servicesLockPause = 50 * time.Millisecond
)

// lockServices takes the exclusive lock on f, trying again briefly while
// it is held.
func lockServices(ctx context.Context, f *os.File) error { return tryLock(ctx, f, lockOut) }

// errEnvLockHeld is lockEnvState's error for a lock that another run
// holds, or that ctx ended the wait for.
var errEnvLockHeld = errors.New("another run holds the env's lock")

// lockEnvState takes the lock of the env whose state directory is dir, as
// lockServices takes it, and returns what gives it back. Its error wraps
// errEnvLockHeld when the lock was not taken. The console's deploy takes
// CF's lock through it, and so does the CF redeploy of the ocf tier.
func lockEnvState(ctx context.Context, dir string) (func(), error) {
	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return nil, stepFailed(fmt.Errorf("make the state directory %s: %w", dir, err))
	}

	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // an env's own lock under ocfp's state home
	if err != nil {
		return nil, stepFailed(fmt.Errorf("open the lock in %s: %w", dir, err))
	}

	err = lockServices(ctx, f)
	if err != nil {
		_ = f.Close()

		return nil, fmt.Errorf("%w: %w", errEnvLockHeld, err)
	}

	return func() { unlockClose(f) }, nil
}

// checkMigrated refuses a bloc whose vault-migrated marker is missing, so
// that no service's secret lands in the inception vault. Each service step
// calls it, and so does the preflight, before anything runs.
func (x *servicesRun) checkMigrated(context.Context) error {
	migrated, err := x.s.migrated(x.in.Bloc)
	if err != nil {
		return vaultRefusal(err, stepFailed(err))
	}

	if !migrated {
		return mgmtenv.Refuse(blocenv.CodeServicesVaultNotMigrated, "the bloc %s has no vault-migrated marker; vault.mgmt.migrate moves its secrets out of the inception vault and records the marker, and %s", x.in.Bloc, recordMigration(x.in.Bloc))
	}

	return nil
}

// writeEnvFiles fetches the kit each service's env file pins when its
// repository lacks it, writes the env file of every service, and commits
// each one to its repository when the repository is a git checkout. A
// service whose env file changed loses its marker, so that its step deploys
// the change. A commit that fails is a warning, since the env file is in
// place either way. Nothing is ever pushed. It returns how the preflight's
// summary ends.
func (x *servicesRun) writeEnvFiles(ctx context.Context) (string, error) {
	changed := 0

	var fetched []string

	for _, svc := range x.rs.Services {
		x.use(svc)

		kit, err := x.ensureKit(ctx, blocStepPreflight, svc.Kit, svc.KitVersion)
		if err != nil {
			return "", serviceKitRefusal(svc, err)
		}

		if kit != "" {
			fetched = append(fetched, kit)
		}

		wrote, err := blocenv.Write(x.envFile(), svc.Body, blocenv.CodeServicesEnvHandEdited)
		if err != nil {
			return "", stepFailed(err)
		}

		if !wrote {
			continue
		}

		changed++

		// The service's deployment no longer matches its env file, so its
		// marker goes and its step deploys it again.
		err = os.Remove(x.marker(svc))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", stepFailed(fmt.Errorf("remove the marker of %s: %w", svc.Deployment, err))
		}

		err = x.commitEnvFile(ctx)
		if err != nil {
			return "", err
		}
	}

	x.use(x.rs.Services[0])

	summary := "every env file is unchanged"
	if changed > 0 {
		summary = fmt.Sprintf("%d of %d env files were written", changed, len(x.rs.Services))
	}

	switch len(fetched) {
	case 0:
	case 1:
		summary += ", and genesis fetched kit " + fetched[0]
	case 2:
		summary += ", and genesis fetched kits " + fetched[0] + " and " + fetched[1]
	default:
		summary += ", and genesis fetched kits " + strings.Join(fetched[:len(fetched)-1], ", ") + ", and " + fetched[len(fetched)-1]
	}

	return summary, nil
}

// serviceKitRefusal names the service whose kit could not be fetched in the
// refusal, which already names the kit and its release. Any other error,
// such as the job's cancellation, leaves as it came.
func serviceKitRefusal(svc blocenv.RenderedService, err error) error {
	var refusal *mgmtenv.Refusal
	if !errors.As(err, &refusal) {
		return err
	}

	return mgmtenv.Refuse(refusal.Code, "for the %s service, %s", svc.Service, refusal.Reason)
}

// commitEnvFile commits the env file that the run points at, when its
// repository is a git checkout, and warns when the commit fails.
func (x *servicesRun) commitEnvFile(ctx context.Context) error {
	git, err := fileExists(filepath.Join(x.repo, ".git"))
	if err != nil || !git || x.d.commit == nil {
		return nil //nolint:nilerr // a repository that cannot be read as a checkout is not one
	}

	err = x.d.commit(ctx, x.repo, filepath.Base(x.envFile()))
	if err != nil {
		return x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: blocStepPreflight, Message: fmt.Sprintf(
			"the env file was written but not committed to the %s repository: %s", x.rendered.Repo, quote(err.Error()))})
	}

	return nil
}

// markPending marks as pending each service that has no marker or that the
// director no longer lists. It runs after writeEnvFiles, which takes the
// marker of a service whose env file changed.
func (x *servicesRun) markPending() error {
	x.pending = map[string]bool{}

	for _, svc := range x.rs.Services {
		ok, err := x.passed(svc)
		if err != nil {
			return err
		}

		if !ok {
			x.pending[svc.Service] = true
		}
	}

	return nil
}

// passed reports whether svc's marker exists and the director lists its
// deployment, as the last listing read it.
func (x *servicesRun) passed(svc blocenv.RenderedService) (bool, error) {
	marked, err := fileExists(x.marker(svc))
	if err != nil {
		return false, stepFailed(err)
	}

	return marked && slices.Contains(x.listed, svc.Deployment), nil
}

// deployments lists the names of the director's deployments for step,
// refusing with code when the listing fails. The flags are genesis's own,
// which go ahead of bosh's command.
func (x *servicesRun) deployments(ctx context.Context, step, code string, flags ...string) ([]string, error) {
	rows, exit, err := x.boshList(ctx, step, append(flags, "deployments")...)
	if err != nil {
		return nil, err
	}

	if exit != 0 {
		return nil, mgmtenv.Refuse(code, "genesis bosh deployments exited %d for %s; the job's log holds its output%s", exit, x.rs.Env, x.fatalNote())
	}

	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, rowString(r, "name"))
	}

	return names, nil
}

// addSecrets adds the secrets that svc's env lacks to the bloc's vault, and
// leaves those it has. Genesis exits non-zero when it cannot read the vault,
// so no deploy follows a vault that did not answer.
func (x *servicesRun) addSecrets(ctx context.Context, svc blocenv.RenderedService) error {
	code, err := x.runGenesis(ctx, svc.Service, nil, "add-secrets")
	if err != nil {
		return err
	}

	if code != 0 {
		return mgmtenv.Refuse(svc.Code, "genesis add-secrets exited %d for %s; the job's log holds its output%s", code, svc.Deployment, x.fatalNote())
	}

	return nil
}

// deployService adds svc's secrets and deploys it unless it already passed,
// runs its addons, and checks it from the director side. Its marker is written once the check
// passes.
func (x *servicesRun) deployService(ctx context.Context, svc blocenv.RenderedService) (string, int, error) {
	x.use(svc)
	defer x.use(x.rs.Services[0])

	if !x.pending[svc.Service] {
		return fmt.Sprintf("skipped, since %s already passed its check and the %s director still lists it", svc.Deployment, x.tier.director), 0, nil
	}

	err := x.checkMigrated(ctx)
	if err != nil {
		return "", 0, err
	}

	// The marker belongs to a deployment that is gone, so a run that stops
	// short of the check must not leave it behind.
	err = os.Remove(x.marker(svc))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", 0, stepFailed(fmt.Errorf("remove the marker of %s: %w", svc.Deployment, err))
	}

	before, after := x.addons(svc)

	for _, a := range before {
		err = a(ctx, svc)
		if err != nil {
			return "", 0, err
		}
	}

	// The addons above write what the kit reads as it lists its secrets.
	err = x.addSecrets(ctx, svc)
	if err != nil {
		return "", 0, err
	}

	err = x.record(svc)
	if err != nil {
		return "", 0, err
	}

	code, err := x.runGenesis(ctx, svc.Service, nil, servicesDeployArgs()...)
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(svc.Code, "genesis deploy exited %d for %s; the job's log holds its output%s", code, svc.Deployment, x.fatalNote())
	}

	for _, a := range after {
		err = a(ctx, svc)
		if err != nil {
			return "", 0, err
		}
	}

	checked, err := x.verify(ctx, svc)
	if err != nil {
		return "", 0, err
	}

	err = os.WriteFile(x.marker(svc), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("write the marker of %s: %w", svc.Deployment, err))
	}

	return "genesis deployed " + svc.Deployment + ", and " + checked, 0, nil
}

// serviceAddon is one thing a service's step runs besides its deploy.
type serviceAddon func(ctx context.Context, svc blocenv.RenderedService) error

// addons returns what svc's step runs before its deploy and after it.
func (x *servicesRun) addons(svc blocenv.RenderedService) ([]serviceAddon, []serviceAddon) {
	switch svc.Service {
	case "shield":
		return []serviceAddon{x.shieldAdmin}, []serviceAddon{x.addon("rc", "--yes"), x.shieldAgentExclude, x.shieldStore}
	case "doomsday", "concourse":
		return []serviceAddon{x.addon("setup-approle", "--yes")}, nil
	case "blacksmith":
		return []serviceAddon{x.forgeRanges}, []serviceAddon{x.cfTrustBroker, x.cfAddon("register")}
	case "autoscaler":
		return nil, []serviceAddon{x.cfAddon("bind-autoscaler")}
	}

	return nil, nil
}

// addon runs `genesis <env> do <name> <args...>` in the service's
// repository.
func (x *servicesRun) addon(name string, args ...string) serviceAddon {
	return func(ctx context.Context, svc blocenv.RenderedService) error {
		code, err := x.runGenesis(ctx, svc.Service, nil, append([]string{"do", name}, args...)...)
		if err != nil {
			return err
		}

		if code != 0 {
			return mgmtenv.Refuse(svc.Code, "genesis do %s exited %d for %s; the job's log holds its output", name, code, svc.Deployment)
		}

		return nil
	}
}

// verify checks svc from the director side: the director lists the
// deployment, each of its instances is running, and the service's static,
// when the topology reserves one, is among their addresses. It returns how
// the step's summary ends.
func (x *servicesRun) verify(ctx context.Context, svc blocenv.RenderedService) (string, error) {
	listed, err := x.deployments(ctx, svc.Service, svc.Code)
	if err != nil {
		return "", err
	}

	if !slices.Contains(listed, svc.Deployment) {
		return "", mgmtenv.Refuse(svc.Code, "genesis deploy finished, but the %s director lists no deployment %s", x.tier.director, svc.Deployment)
	}

	x.listed = listed

	vms, code, err := x.boshList(ctx, svc.Service, "vms")
	if err != nil {
		return "", err
	}

	if code != 0 {
		return "", mgmtenv.Refuse(svc.Code, "genesis bosh vms exited %d for %s; the job's log holds its output%s", code, svc.Deployment, x.fatalNote())
	}

	if len(vms) == 0 {
		return "", mgmtenv.Refuse(svc.Code, "the %s director lists no instance of %s", x.tier.director, svc.Deployment)
	}

	var ips []string

	for _, r := range vms {
		if state := rowString(r, "process_state"); state != "running" {
			return "", mgmtenv.Refuse(svc.Code, "the instance %s of %s is %s, not running", rowString(r, "instance"), svc.Deployment, quote(state))
		}

		ips = append(ips, splitIPs(rowString(r, "ips"))...)
	}

	if svc.StaticIP != "" && !slices.Contains(ips, svc.StaticIP) {
		return "", mgmtenv.Refuse(svc.Code, "no instance of %s holds the static that the topology reserves for it", svc.Deployment)
	}

	msg := fmt.Sprintf("the %s director runs its %d instances", x.tier.director, len(vms))
	if svc.StaticIP != "" {
		msg += " on " + svc.StaticIP
	}

	return msg, nil
}

// gate checks that every service of the tier passed its check and that the
// director lists each one, and writes the tier's gate marker.
func (x *servicesRun) gate(ctx context.Context) (string, int, error) {
	listed, err := x.deployments(ctx, blocStepGate, blocenv.CodeServicesGateFailed)
	if err != nil {
		return "", 0, err
	}

	x.listed = listed

	for _, svc := range x.rs.Services {
		ok, err := x.passed(svc)
		if err != nil {
			return "", 0, err
		}

		if !ok {
			return "", 0, mgmtenv.Refuse(blocenv.CodeServicesGateFailed, "%s has no passed check, or the %s director no longer lists it", svc.Deployment, x.tier.director)
		}
	}

	err = os.WriteFile(x.gatePassed(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("write the gate marker of %s: %w", x.rs.Env, err))
	}

	// Every service took the env file as it stands, which finishes any
	// update.
	err = x.removeUpdatePending()
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("every service of %s passed its check, and the %s director lists each one", x.rs.Env, x.tier.director), 0, nil
}

// hostServicesDeploy is the services verbs against the host they run on.
func hostServicesDeploy() servicesDeploy {
	dialer := &net.Dialer{Timeout: cfDialTimeout}

	return servicesDeploy{
		blocDeploy:     hostBlocDeploy(servicesBudget, nil),
		inputs:         hostServicesInputs,
		migrated:       vault.ReadBlocVaultMigrated,
		vaultAddr:      vault.BlocVaultAddress,
		missingBuckets: hostMissingBuckets,
		capabilities:   hostCapabilities,
		writeSecret:    hostWriteSecret,
		password:       randomPassword,
		dial:           dialer.DialContext,
		shieldDial:     dialer.DialContext,
		jumpboxUsers:   os.Getenv(envJumpboxUsers),

		agentExcludedRequest: os.Getenv(envShieldAgentExcluded),
		adopt:                os.Getenv(envAdoptExisting) == "true",
	}
}

// hostServicesInputs gathers what the services' env files are rendered
// from, and which service repositories the bloc config deploys from a kit
// checkout.
func hostServicesInputs(bloc string) (blocenv.ServicesInputs, error) {
	in, err := hostBlocInputs(bloc, "", "", "", blocenv.CodeServicesConfigMissing)
	if err != nil {
		return blocenv.ServicesInputs{}, err
	}

	cfg, err := config.LoadWithParams("", bloc)
	if err != nil {
		return blocenv.ServicesInputs{}, mgmtenv.Refuse(blocenv.CodeServicesConfigMissing, "the bloc config of %s cannot be loaded", bloc)
	}

	dev := map[string]bool{}

	for _, repo := range blocenv.ServiceRepos() {
		if cfg.GetDeploymentMode(repo) == config.DeploymentModeDev {
			dev[repo] = true
		}
	}

	return blocenv.ServicesInputs{Inputs: in, DevKits: dev, AgentExcludedDeployments: cfg.Shield.AgentExcluded()}, nil
}

// hostCapabilities asks the bloc's vault what the host's token may do at
// each of paths.
func hostCapabilities(ctx context.Context, bloc string, paths []string) (map[string][]string, error) {
	c, err := vault.NewClientForBloc(bloc)
	if err != nil {
		return nil, fmt.Errorf("reach the vault of bloc %s: %w", bloc, err)
	}

	defer func() { _ = c.Close() }()

	out := make(map[string][]string, len(paths))

	for _, p := range paths {
		caps, err := c.GetClient().Sys().CapabilitiesSelfWithContext(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("ask the vault what its token may do at %s: %w", p, err)
		}

		out[p] = caps
	}

	return out, nil
}

// hostWriteSecret writes data at path in the bloc's vault.
func hostWriteSecret(bloc, path string, data map[string]any) error {
	c, err := vault.NewClientForBloc(bloc)
	if err != nil {
		return fmt.Errorf("reach the vault of bloc %s: %w", bloc, err)
	}

	defer func() { _ = c.Close() }()

	err = vault.NewSafe(c).SetMultiple(path, data)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}
