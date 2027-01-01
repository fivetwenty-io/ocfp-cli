package jobexec

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// The Cloud Foundry verbs. cf.create deploys CF onto the bloc's OCF
// director and proves it works, cf.update deploys a CF that create already
// built and checked, so that a changed env or kit reaches it, and cf.smoke
// proves again that a deployed CF works, without touching the deployment.
const (
	verbCFCreate = "cf.create"
	verbCFUpdate = "cf.update"
	verbCFSmoke  = "cf.smoke"
)

// envAdoptExisting is the request variable that says, with the value true,
// that what the director lists was built elsewhere and is to be taken over.
// cf.create and the creates of the services tiers then take it without a
// record of building it. Any other value counts as none.
const envAdoptExisting = "OCFP_ADOPT_EXISTING"

// cfBudget is how long a CF verb has to stop once a cancel arrives. Genesis
// or the cf CLI gets an interrupt and most of it to stop, and the smoke
// test's org is deleted in what is left. It is longer than the other bloc
// verbs' budgets, because deleting an org that holds a running app makes
// CF stop the app and remove its route and droplet first.
const cfBudget = 120 * time.Second

// The steps of the CF verbs, after render and preflight, which every bloc
// verb shares. Each one fails with its own code, so a failed job's code
// names the step that stopped it.
const (
	cfStepSecrets = "add-secrets"
	cfStepDeploy  = "deploy"
	cfStepLogin   = "login"
	cfStepSmoke   = "smoke-test"
	cfStepGate    = "gate-ready"
)

// cfState is the directory under ocfp's state home that holds the CF env's
// lock, its gate marker, and the CF_HOME of the run that holds the lock.
const cfState = "cf"

// cfRetryPause is how long the smoke test and the gate wait between tries
// of a check that a fresh app or a restarted one may not pass at once.
const cfRetryPause = 3 * time.Second

// cfBlobstoreKeys are the keys the CF blobstore config must hold, and
// cfBlobstoreCredKeys the keys of its credentials. Both are checked by name
// only.
var (
	cfBlobstoreKeys     = []string{"endpoint", "host", "region", "bucket"}
	cfBlobstoreCredKeys = []string{"access_key", "secret_key"}
	cfBucketSuffixes    = []string{"-droplets", "-packages", "-buildpacks", "-resource-pool"}
)

//nolint:gochecknoglobals // the verbs' registrations, which the table needs
var (
	_ = registerVerb(verbs, &verbErrs, verb{name: verbCFCreate, cancelBudget: cfBudget, run: runCFCreate})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbCFUpdate, cancelBudget: cfBudget, run: runCFUpdate})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbCFSmoke, cancelBudget: cfBudget, run: runCFSmoke})
)

// cfDeploy is the CF verbs, with what they read from their host made
// explicit.
type cfDeploy struct {
	blocDeploy

	// vaultAddr is the address of the vault that holds the bloc's secrets.
	vaultAddr func(bloc string) (string, error)

	// migrated reports whether the bloc's vault-migrated marker exists,
	// which every step that writes a secret needs.
	migrated func(bloc string) (bool, error)

	// safeCurrent is the address of safe's current target, which Genesis
	// uses for a repository that names no secrets provider.
	safeCurrent func() (string, error)

	// missingBuckets returns which of names the artifacts store lacks.
	missingBuckets func(ctx context.Context, ep artifacts.Endpoint, creds artifacts.Credentials, names []string) ([]string, error)

	// dial opens a connection, for the edge and the job's own checks.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)

	// suffix names the smoke test's org apart from every other run's.
	suffix func() (string, error)

	// adopt is whether the request says that the CF the director lists is
	// there to be taken over, so create needs no record of building it.
	adopt bool

	// pause is how long a retried check waits between tries.
	pause time.Duration

	// tries is how many times a retried check runs before it fails.
	tries int
}

// cfRun is one run of a CF verb.
type cfRun struct {
	*blocRun

	c  cfDeploy
	cf blocenv.RenderedCF

	// edge and home are the CONNECT proxy and the CF_HOME of the run, which
	// the login opens and the run's end closes.
	edge *cfEdge
	home string

	// environ is the host's environment, before the edge is added to it.
	environ []string

	// update is set for cf.update, which refuses a CF that is missing in
	// place of one that exists.
	update bool

	// unrecorded is set for a cf.update that goes by the director's word, since
	// the host holds no record of the CF.
	unrecorded bool

	// orgPending is set while the smoke test's org may exist and its undo
	// is registered, so the run's end leaves the CF_HOME for the undo.
	orgPending bool
}

// newRun starts a run of verb.
func (c cfDeploy) newRun(verb string, j Job) *cfRun {
	x := &cfRun{c: c, environ: c.genesis.environ}

	k := blocKind{
		verb: verb, state: cfState,
		configMissing: blocenv.CodeCFConfigMissing, handEdited: blocenv.CodeCFEnvHandEdited,
		busy: blocenv.CodeCFEnvBusy, mgmtDown: blocenv.CodeCFDirectorDown,
		deployFailed: blocenv.CodeCFDeployFailed,
	}
	k.render = func(in blocenv.Inputs) (blocenv.Rendered, error) {
		r, err := blocenv.RenderCF(in)
		x.cf = r

		return r.Rendered, err
	}

	x.blocRun = newBlocRun(c.blocDeploy, k, j)

	return x
}

// create deploys CF and proves it works.
func (c cfDeploy) create(ctx context.Context, j Job) (int, error) {
	return c.deploy(ctx, j, verbCFCreate, false)
}

// update deploys a CF that create built and checked, with the env file
// rendered again, and proves that it still works.
func (c cfDeploy) update(ctx context.Context, j Job) (int, error) {
	return c.deploy(ctx, j, verbCFUpdate, true)
}

// deploy runs the steps that create and update share. Only the preflight's
// view of whether CF exists differs between them.
func (c cfDeploy) deploy(ctx context.Context, j Job, verb string, update bool) (int, error) {
	x := c.newRun(verb, j)
	x.update = update

	defer x.close()

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, x.coded(blocenv.CodeCFConfigMissing, x.render)},
		{blocStepPreflight, x.coded(blocenv.CodeCFPreflightFailed, x.preflight)},
		{blocStepDNSAliases, x.coded(blocenv.CodeCFDNSAliasesFailed, x.dnsAliases)},
		{cfStepSecrets, x.coded(blocenv.CodeCFSecretsFailed, x.addSecrets)},
		{cfStepDeploy, x.coded(blocenv.CodeCFDeployFailed, x.deployCF)},
		{cfStepLogin, x.coded(blocenv.CodeCFLoginFailed, x.login)},
		{cfStepSmoke, x.coded(blocenv.CodeCFSmokeFailed, x.smoke)},
		{cfStepGate, x.coded(blocenv.CodeCFGateFailed, x.gate)},
	})
}

// dnsAliases gives the OCF director the bloc's runtime config of bosh-dns
// aliases, which the deploy's own aliases match, so the services that the
// director deploys after CF resolve CF's names as CF's VMs do.
func (x *cfRun) dnsAliases(ctx context.Context) (string, int, error) {
	msg, err := x.ensureDNSAliases(ctx, x.cf.DNSAliases, "the OCF director", blocenv.CodeCFDNSAliasesFailed)

	return msg, 0, err
}

// smokeOnly proves again that a deployed CF works.
func (c cfDeploy) smokeOnly(ctx context.Context, j Job) (int, error) {
	x := c.newRun(verbCFSmoke, j)
	defer x.close()

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, x.coded(blocenv.CodeCFConfigMissing, x.render)},
		{blocStepPreflight, x.coded(blocenv.CodeCFPreflightFailed, x.smokePreflight)},
		{cfStepLogin, x.coded(blocenv.CodeCFLoginFailed, x.login)},
		{cfStepSmoke, x.coded(blocenv.CodeCFSmokeFailed, x.smoke)},
		{cfStepGate, x.coded(blocenv.CodeCFGateFailed, x.gate)},
	})
}

// coded makes every failure of fn leave as a refusal. A refusal passes as
// it is, a failed step and a nonzero exit become a refusal with code, and
// any other error, such as a cancel or a record that could not be written,
// passes unchanged.
func (x *cfRun) coded(code string, fn func(context.Context) (string, int, error)) func(context.Context) (string, int, error) {
	return func(ctx context.Context) (string, int, error) {
		msg, exit, err := fn(ctx)

		var (
			refusal *mgmtenv.Refusal
			failure *mgmtStepError
		)

		switch {
		case errors.As(err, &refusal):
			return "", 0, err
		case errors.As(err, &failure):
			return "", 0, mgmtenv.Refuse(code, "%s", failure.Error())
		case err != nil:
			return "", 0, err
		case exit != 0:
			return "", 0, mgmtenv.Refuse(code, "the step exited %d; the job's log holds its output", exit)
		}

		return msg, 0, nil
	}
}

// close stops the run's edge and removes its CF_HOME, unless the smoke
// test's undo still needs it.
func (x *cfRun) close() {
	if x.edge != nil {
		x.edge.Close()
		x.edge = nil
	}

	if x.home != "" && !x.orgPending {
		_ = os.RemoveAll(x.home)
	}
}

// preflight claims the env, checks the vault has migrated, writes the env
// file, refuses a kit that cannot render it, refuses a CF that create
// already built and checked, or for cf.update
// a CF that it did not, and checks what the deploy needs. The env file comes before the first genesis
// command, since genesis cannot resolve an env that has no file in the
// repository and prints its usage in place of the listing.
func (x *cfRun) preflight(ctx context.Context) (string, int, error) {
	err := x.claimOCF(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.checkMigrated(ctx)
	if err != nil {
		return "", 0, err
	}

	written, err := x.writeEnvFile(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.checkKit()
	if err != nil {
		return "", 0, err
	}

	err = x.checkExists(ctx)
	if err != nil {
		return "", 0, err
	}

	// For create, the marker belongs to a deployment that is gone, so a
	// run that stops short of the gate must not leave it behind. An update
	// keeps the marker of the healthy CF until every check has passed,
	// since a refusal before then has changed nothing.
	if !x.update {
		err = x.removeGate()
		if err != nil {
			return "", 0, err
		}
	}

	for _, check := range []func(context.Context) error{x.checkCFCLI, x.checkDirector, x.checkBlobstore, x.checkSecretsProvider} {
		err = check(ctx)
		if err != nil {
			return "", 0, err
		}
	}

	if x.update {
		err = x.startUpdate()
		if err != nil {
			return "", 0, err
		}
	}

	blobs := "the CF buckets exist in the artifacts store"
	if x.cf.BlobstoreMode == blocenv.CFBlobstoreLocal {
		blobs = "the bloc's blobstore is in local mode, so CF keeps its blobs on its internal blobstore"
	}

	known := ""
	if x.unrecorded {
		known = "this host holds no record of building CF, but the OCF director holds the manifest of a deploy that finished, "
	}

	return known + "the bloc's vault has migrated, the cf kit builds on Proxmox VE and knows the env's features, the cf CLI is on this host, the OCF director answers and holds its configs and stemcell, " + blobs + ", the cf repository writes to the bloc's vault, and " + written, 0, nil
}

// checkExists refuses a CF that create already built and checked, or that the
// host holds no record of and the request does not adopt, or that the director
// does not list without saying that it has none. For cf.update it refuses a
// CF that the director does not list or that checkFinished refuses. A CF
// partway through an update lost its gate when the update began, so the
// update that runs again takes its record in place of the gate, and create
// does not take it for a CF it built and checked.
func (x *cfRun) checkExists(ctx context.Context) error {
	listed, err := x.deployed(ctx)
	if err != nil {
		return err
	}

	passed, err := fileExists(x.gatePassed())
	if err != nil {
		return stepFailed(err)
	}

	pending, err := fileExists(x.updatePending())
	if err != nil {
		return stepFailed(err)
	}

	switch {
	case x.update && !listed:
		return mgmtenv.Refuse(blocenv.CodeCFMissing, "the OCF director lists no deployment %s, so there is nothing to update; %s builds it", x.rendered.Deployment, verbCFCreate)
	case x.update && !passed && !pending:
		return x.checkFinished(ctx)
	case !listed:
		return x.checkAbsent(ctx, "OCF", blocenv.CodeCFStateMissing, blocenv.CodeCFPreflightFailed)
	case x.update || pending:
		return nil
	case passed:
		return mgmtenv.Refuse(blocenv.CodeCFExists, "%s already built and checked %s, and the OCF director still lists it; %s deploys a change to it and cf.smoke checks it again", verbCFCreate, x.rendered.Deployment, verbCFUpdate)
	case x.c.adopt:
		return nil
	}

	started, err := x.started()
	if started {
		return nil
	}

	return mgmtenv.Refuse(blocenv.CodeCFStateMissing, "the OCF director lists %s, but this host holds no record of building it, so a deploy could go over a CF that works; %s takes over one that was built before, and %s", x.rendered.Deployment, verbCFUpdate, checkFirst(err))
}

// checkFinished refuses the update of a CF whose first deploy did not finish.
// A host that lost its state has no record of the CF, so the director says
// instead, by the manifest it holds only of a deployment that finished one
// deploy. The gate at the end of the update then checks the CF itself.
func (x *cfRun) checkFinished(ctx context.Context) error {
	// A record that cannot be read does not count, so the director decides.
	if started, _ := x.started(); started {
		return mgmtenv.Refuse(blocenv.CodeCFMissing, "%s has not finished building %s, so there is nothing to update; %s goes on with it", verbCFCreate, x.rendered.Deployment, verbCFCreate)
	}

	groups, err := x.manifestGroups(ctx, blocStepPreflight, blocenv.CodeCFPreflightFailed)
	if err != nil {
		return err
	}

	if len(groups) == 0 {
		return mgmtenv.Refuse(blocenv.CodeCFMissing, "this host holds no record of building %s, and the OCF director holds no manifest of it, so no deploy of it ever finished and there is nothing to update; %s", x.rendered.Deployment, checkFirst(nil))
	}

	x.unrecorded = true

	return nil
}

// startUpdate is the last thing the update's preflight does, once every
// check has passed, since the next step changes CF, which is then no
// longer the CF that passed the gate. It writes the update record and
// only then removes the gate, so that a run stopped between the two still
// leaves the update something to finish.
func (x *cfRun) startUpdate() error {
	err := x.writeUpdatePending()
	if err != nil {
		return err
	}

	return x.removeGate()
}

// removeGate removes CF's gate marker, which a missing one leaves as it is.
func (x *cfRun) removeGate() error {
	err := os.Remove(x.gatePassed())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return stepFailed(fmt.Errorf("remove the gate marker of %s: %w", x.rendered.Env, err))
	}

	return nil
}

// smokePreflight claims the env and refuses a bloc whose cf repository
// holds no env file, which genesis needs to reach the OCF director, or
// whose OCF director lists no CF deployment.
func (x *cfRun) smokePreflight(ctx context.Context) (string, int, error) {
	err := x.claimOCF(ctx)
	if err != nil {
		return "", 0, err
	}

	written, err := fileExists(x.envFile())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if !written {
		return "", 0, mgmtenv.Refuse(blocenv.CodeCFNotDeployed, "the %s repository holds no env file %s.yml, so CF was never deployed from this host and there is nothing to smoke test; cf.create writes it and deploys CF", x.rendered.Repo, x.rendered.Env)
	}

	listed, err := x.deployed(ctx)
	if err != nil {
		return "", 0, err
	}

	if !listed {
		return "", 0, mgmtenv.Refuse(blocenv.CodeCFNotDeployed, "the OCF director lists no deployment %s, so there is nothing to smoke test; cf.create deploys it", x.rendered.Deployment)
	}

	err = x.checkCFCLI(ctx)
	if err != nil {
		return "", 0, err
	}

	return "the OCF director answers and lists " + x.rendered.Deployment + ", and the cf CLI is on this host", 0, nil
}

// checkCFCLI refuses a host without the cf CLI, which the login and the
// smoke test run, before anything is deployed.
func (x *cfRun) checkCFCLI(context.Context) error {
	_, err := x.d.genesis.lookPath("cf")
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the cf CLI is not on this host's PATH, and the login and the smoke test run it")
	}

	return nil
}

// claimOCF takes the env's lock, refuses while genesis acts on the env,
// and refuses an OCF director that does not answer. It is the shared
// claim, with the OCF director in place of the mgmt director, since the
// CF env deploys through the OCF director.
func (x *cfRun) claimOCF(ctx context.Context) error {
	err := os.MkdirAll(x.state, 0o700)
	if err != nil {
		return stepFailed(fmt.Errorf("make the state directory of %s: %w", x.rendered.Env, err))
	}

	f, err := os.OpenFile(filepath.Join(x.state, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the env's own lock under ocfp's state home
	if err != nil {
		return stepFailed(fmt.Errorf("open the lock of %s: %w", x.rendered.Env, err))
	}

	err = lockOut(f)
	if err != nil {
		_ = f.Close()

		// The lock says nothing of its holder.
		return mgmtenv.Refuse(blocenv.CodeCFEnvBusy, "another job on this host holds the lock of %s, and this run can't tell which job", x.rendered.Env)
	}

	x.unlock = func() { unlockClose(f) }

	procs, err := x.d.procs()
	if err != nil {
		return stepFailed(fmt.Errorf("list the host's processes: %w", err))
	}

	for _, p := range procs {
		if p.pid != x.d.self && actsOnEnv(p, x.rendered.Env, x.repo) && (x.d.aside == nil || !x.d.aside(p.pid)) {
			return mgmtenv.Refuse(blocenv.CodeCFEnvBusy, "genesis is running for %s as process %d, so this run leaves the env alone", x.rendered.Env, p.pid)
		}
	}

	if !x.d.probe(ctx, net.JoinHostPort(x.rendered.DirectorIP, mgmtDirectorPort)) {
		return mgmtenv.Refuse(blocenv.CodeCFDirectorDown, "the OCF director of the bloc does not answer on port %s, and %s deploys through it", mgmtDirectorPort, x.rendered.Deployment)
	}

	return nil
}

// deployed reports whether the OCF director lists the CF deployment.
func (x *cfRun) deployed(ctx context.Context) (bool, error) {
	rows, code, err := x.boshList(ctx, blocStepPreflight, "deployments")
	if err != nil {
		return false, err
	}

	if code != 0 {
		return false, mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "genesis bosh deployments exited %d for %s; the job's log holds its output%s", code, x.rendered.Env, x.fatalNote())
	}

	return slices.ContainsFunc(rows, func(r map[string]any) bool { return rowString(r, "name") == x.rendered.Deployment }), nil
}

// checkDirector checks that the OCF director holds a cloud config and a CPI
// config, which its own deploy uploaded, and the pinned stemcell.
func (x *cfRun) checkDirector(ctx context.Context) error {
	rows, code, err := x.boshList(ctx, blocStepPreflight, "configs")
	if err != nil {
		return err
	}

	if code != 0 {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "genesis bosh configs exited %d for %s; the job's log holds its output%s", code, x.rendered.Env, x.fatalNote())
	}

	for _, kind := range []string{"cloud", "cpi"} {
		if !slices.ContainsFunc(rows, func(r map[string]any) bool { return rowString(r, "type") == kind }) {
			return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the OCF director holds no %s config, which its own deploy uploads; bosh.ocf.create builds the director", kind)
		}
	}

	rows, code, err = x.boshList(ctx, blocStepPreflight, "stemcells")
	if err != nil {
		return err
	}

	if code != 0 {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "genesis bosh stemcells exited %d for %s; the job's log holds its output%s", code, x.rendered.Env, x.fatalNote())
	}

	if !slices.ContainsFunc(rows, func(r map[string]any) bool {
		return rowString(r, "os") == x.rendered.StemcellOS && strings.TrimRight(rowString(r, "version"), "*") == x.rendered.StemcellVersion
	}) {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the OCF director does not hold stemcell %s/%s, which the CF env pins", x.rendered.StemcellOS, x.rendered.StemcellVersion)
	}

	return nil
}

// checkBlobstore checks the CF blobstore config and its credentials in the
// bloc's vault by key name, and asks the artifacts store for the four CF
// buckets. It never reports a value but the bucket names. A bloc in local
// mode has no artifacts store, and CF keeps its blobs on its internal
// blobstore, so there is nothing to check; the render refused any other
// mode.
func (x *cfRun) checkBlobstore(ctx context.Context) error {
	if x.cf.BlobstoreMode == blocenv.CFBlobstoreLocal {
		return nil
	}

	base := path.Join(vault.SecretPrefix, vault.ConfigPrefix, x.in.Bloc, vault.OCFEnvType, "cf", "blobstores", "main")

	cfg, err := x.in.Vault.GetAll(base)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the CF blobstore config at %s cannot be read from the bloc's vault; ocfp vault populate writes it", base)
	}

	if mode, _ := cfg["mode"].(string); mode != blocenv.CFBlobstoreExternal {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the CF blobstore config at %s left external mode after the render; render the CF env again", base)
	}

	for _, k := range cfBlobstoreKeys {
		if s, _ := cfg[k].(string); s == "" {
			return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the CF blobstore config at %s has no %s", base, k)
		}
	}

	creds, err := x.in.Vault.GetAll(base + "/creds")
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the CF blobstore credentials at %s/creds cannot be read from the bloc's vault", base)
	}

	for _, k := range cfBlobstoreCredKeys {
		if s, _ := creds[k].(string); s == "" {
			return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the CF blobstore credentials at %s/creds have no %s", base, k)
		}
	}

	prefix, _ := cfg["bucket"].(string)

	names := make([]string, 0, len(cfBucketSuffixes))
	for _, s := range cfBucketSuffixes {
		names = append(names, prefix+s)
	}

	ca, _ := cfg["ca_cert"].(string)
	ep := artifacts.Endpoint{URL: cfg["endpoint"].(string), Host: cfg["host"].(string), Region: cfg["region"].(string), PathStyle: truthy(cfg["path_style"]), CACert: ca} //nolint:forcetypeassert // each was checked above
	keys := artifacts.Credentials{AccessKey: creds["access_key"].(string), SecretKey: creds["secret_key"].(string)}                                                       //nolint:forcetypeassert // each was checked above

	missing, err := x.c.missingBuckets(ctx, ep, keys, names)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the artifacts store could not be asked for the CF buckets: %s", quote(err.Error()))
	}

	if len(missing) > 0 {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the artifacts store lacks the CF buckets %s; ocfp artifacts provision creates them", strings.Join(missing, ", "))
	}

	return nil
}

// truthy reads a flag that vault may hold as a bool or as a string.
func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return strings.EqualFold(t, "true")
	}

	return false
}

// checkSecretsProvider checks that Genesis writes the CF env's secrets into
// the vault that holds the bloc's, which the vault migration may have
// moved. A repository that names no secrets provider uses safe's current
// target.
func (x *cfRun) checkSecretsProvider(context.Context) error {
	used, source, err := x.repoVault()
	if err != nil {
		return err
	}

	want, err := x.c.vaultAddr(x.in.Bloc)
	if err != nil {
		return vaultRefusal(err, mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the vault of bloc %s has no address on this host: %s", x.in.Bloc, quote(err.Error())))
	}

	if !sameVault(used, want) {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the cf repository writes secrets through %s to a vault other than the one that holds the bloc's, so the deploy would write them to the wrong vault", source)
	}

	return nil
}

// repoVault returns the address of the vault that Genesis uses for the cf
// repository, and where that address came from.
func (x *cfRun) repoVault() (string, string, error) {
	data, err := os.ReadFile(filepath.Join(x.repo, ".genesis", "config"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", stepFailed(fmt.Errorf("read the cf repository's .genesis/config: %w", err))
	}

	var cfg struct {
		SecretsProvider struct {
			URL string `yaml:"url"`
		} `yaml:"secrets_provider"`
	}

	if len(data) > 0 {
		err = yaml.Unmarshal(data, &cfg)
		if err != nil {
			return "", "", mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the cf repository's .genesis/config is not YAML that can be read")
		}
	}

	if cfg.SecretsProvider.URL != "" {
		return cfg.SecretsProvider.URL, "its secrets provider", nil
	}

	addr, err := x.c.safeCurrent()
	if err != nil || addr == "" {
		return "", "", mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the cf repository names no secrets provider, and safe has no current target for Genesis to use")
	}

	return addr, "safe's current target, since it names no secrets provider", nil
}

// sameVault reports whether two vault addresses name the same vault.
func sameVault(a, b string) bool {
	return a != "" && strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(b, "/"))
}

// checkMigrated refuses a bloc whose vault-migrated marker is missing, so
// that no CF secret lands in the inception vault. Each step that writes a
// secret calls it, and so does the preflight, before anything runs.
func (x *cfRun) checkMigrated(context.Context) error {
	migrated, err := x.c.migrated(x.in.Bloc)
	if err != nil {
		return vaultRefusal(err, stepFailed(err))
	}

	if !migrated {
		return mgmtenv.Refuse(blocenv.CodeCFVaultNotMigrated, "the bloc %s has no vault-migrated marker; vault.mgmt.migrate moves its secrets out of the inception vault and records the marker, and %s", x.in.Bloc, recordMigration(x.in.Bloc))
	}

	return nil
}

// addSecrets adds the secrets the CF env lacks.
func (x *cfRun) addSecrets(ctx context.Context) (string, int, error) {
	err := x.checkMigrated(ctx)
	if err != nil {
		return "", 0, err
	}

	code, err := x.runGenesis(ctx, cfStepSecrets, nil, "add-secrets")
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeCFSecretsFailed, "genesis add-secrets exited %d for %s; the job's log holds its output%s", code, x.rendered.Env, x.fatalNote())
	}

	return "genesis added the secrets the env lacked", 0, nil
}

// deployCF deploys CF through the OCF director.
func (x *cfRun) deployCF(ctx context.Context) (string, int, error) {
	err := x.checkMigrated(ctx)
	if err != nil {
		return "", 0, err
	}

	if !x.update {
		err = x.writeStarted()
		if err != nil {
			return "", 0, err
		}
	}

	code, err := x.runGenesis(ctx, cfStepDeploy, nil, genesisDeployArgs()...)
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeCFDeployFailed, "genesis deploy exited %d for %s; the job's log holds its output", code, x.rendered.Deployment)
	}

	return "genesis deployed " + x.rendered.Deployment, 0, nil
}

// randomSuffix is eight hex digits from the system's random source.
func randomSuffix() (string, error) {
	b := make([]byte, 4)

	_, err := rand.Read(b)
	if err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}

	return hex.EncodeToString(b), nil
}

// runCFCreate deploys CF onto the bloc of the host it runs on. It takes no
// arguments: the bloc comes from the host's enrollment, and the env file
// from the bloc config and the bloc's vault.
func runCFCreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostCFDeploy().create(ctx, j)
}

// runCFUpdate deploys the CF of the host's bloc again, with the env file
// rendered from the current bloc config, vault, and kit. It takes no
// arguments.
func runCFUpdate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostCFDeploy().update(ctx, j)
}

// runCFSmoke proves again that the CF of the host's bloc works.
func runCFSmoke(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostCFDeploy().smokeOnly(ctx, j)
}

// hostCFDeploy is the CF verbs against the host they run on.
func hostCFDeploy() cfDeploy {
	dialer := &net.Dialer{Timeout: cfDialTimeout}

	return cfDeploy{
		blocDeploy: hostBlocDeploy(cfBudget, func(bloc string) (blocenv.Inputs, error) {
			return hostBlocInputs(bloc, cfState, cfState, vault.OCFEnvType, blocenv.CodeCFConfigMissing)
		}),
		vaultAddr:      vault.BlocVaultAddress,
		migrated:       vault.ReadBlocVaultMigrated,
		safeCurrent:    vault.CurrentSafeTargetAddress,
		missingBuckets: hostMissingBuckets,
		dial:           dialer.DialContext,
		suffix:         randomSuffix,
		adopt:          os.Getenv(envAdoptExisting) == "true",
		pause:          cfRetryPause,
		tries:          cfTries,
	}
}
