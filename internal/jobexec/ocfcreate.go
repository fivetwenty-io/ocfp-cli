package jobexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

const (
	// verbOCFCreate deploys the bloc's OCF BOSH director through its mgmt
	// director.
	verbOCFCreate = "bosh.ocf.create"

	// verbOCFUpdate deploys the OCF director again, with its env file
	// rendered again, once the mgmt director lists it.
	verbOCFUpdate = "bosh.ocf.update"
)

// ocfCreateBudget is how long bosh.ocf.create and bosh.ocf.update have to
// stop once a cancel arrives. Genesis gets an interrupt and most of it to
// stop the deploy.
const ocfCreateBudget = 90 * time.Second

// ocfStepStemcell gives the new director its stemcell.
const ocfStepStemcell = "stemcell"

// ocfStepMgmtStemcell gives the mgmt director the stemcell for the CPI
// that creates the new director's VM.
const ocfStepMgmtStemcell = "mgmt-stemcell"

//nolint:gochecknoglobals // the verbs' registrations, which the table needs
var (
	_ = registerVerb(verbs, &verbErrs, verb{name: verbOCFCreate, cancelBudget: ocfCreateBudget, run: runOCFCreate})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbOCFUpdate, cancelBudget: ocfCreateBudget, run: runOCFUpdate})
)

// ocfCreate is the bosh.ocf.create and bosh.ocf.update verbs, with what
// they read from their host made explicit.
type ocfCreate struct {
	blocDeploy

	// migrated reports whether the bloc's vault-migrated marker is on this
	// host, or an error when that cannot be told.
	migrated func(bloc string) (bool, error)
}

// ocfKind is the OCF verb's part in the shared steps. Both verbs share
// the env's state directory, and so its lock.
func ocfKind(verb string) blocKind {
	return blocKind{
		verb: verb, state: "ocf", render: blocenv.RenderOCF, envFile: blocenv.OCFEnvFile,
		configMissing: blocenv.CodeOCFConfigMissing, handEdited: blocenv.CodeOCFEnvHandEdited,
		busy: blocenv.CodeOCFEnvBusy, mgmtDown: blocenv.CodeOCFMgmtDown,
		deployFailed: blocenv.CodeOCFDeployFailed,
	}
}

// ocfRun is one run of an OCF verb.
type ocfRun struct {
	*blocRun

	migrated func(bloc string) (bool, error)
}

// create gives the mgmt director the stemcell for the OCF director's VM,
// deploys the OCF director, gives it its stemcell, and checks it.
func (o ocfCreate) create(ctx context.Context, j Job) (int, error) {
	x := &ocfRun{blocRun: newBlocRun(o.blocDeploy, ocfKind(verbOCFCreate), j), migrated: o.migrated}

	return x.steps(ctx, x.preflight)
}

// update deploys the OCF director that the mgmt director lists again,
// with the env file rendered again, through the steps create runs. Its
// deploy is a plain genesis deploy, so BOSH changes the director's VM and
// disk only as far as the change to the manifest asks.
func (o ocfCreate) update(ctx context.Context, j Job) (int, error) {
	x := &ocfRun{blocRun: newBlocRun(o.blocDeploy, ocfKind(verbOCFUpdate), j), migrated: o.migrated}

	return x.steps(ctx, x.updatePreflight)
}

// steps runs the OCF verbs' steps, with the verb's own preflight.
func (x *ocfRun) steps(ctx context.Context, preflight func(context.Context) (string, int, error)) (int, error) {
	return x.runSteps(ctx, []blocStep{
		{blocStepRender, x.render},
		{blocStepPreflight, preflight},
		{blocStepSecrets, x.secrets},
		{ocfStepMgmtStemcell, x.mgmtStemcell},
		{blocStepDeploy, x.deploy},
		{ocfStepStemcell, x.stemcell},
		{blocStepGate, x.gate},
	})
}

// preflight claims the env, refuses a director that this verb already
// built and checked, or that an update is partway through, and that
// answers, writes the env file, and refuses a director that the mgmt director
// lists while the host holds no record of it, or that the mgmt director does
// not list without saying that it has none.
func (x *ocfRun) preflight(ctx context.Context) (string, int, error) {
	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	passed, err := fileExists(x.gatePassed())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	pending, err := fileExists(x.updatePending())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if (passed || pending) && x.d.probe(ctx, net.JoinHostPort(x.rendered.DirectorIP, mgmtDirectorPort)) {
		return "", 0, mgmtenv.Refuse(blocenv.CodeOCFDirectorExists, "the director of %s was built and answers on port %s; %s deploys a change to it", x.rendered.Env, mgmtDirectorPort, verbOCFUpdate)
	}

	written, err := x.writeEnvFile(ctx)
	if err != nil {
		return "", 0, err
	}

	listed, err := x.deployed(ctx)
	if err != nil {
		return "", 0, err
	}

	switch {
	case !listed:
		err = x.checkAbsent(ctx, "mgmt", blocenv.CodeOCFStateMissing, mgmtenv.CodeEnvLoadFailed, "--parent")
	case !passed && !pending:
		err = x.checkStarted("so a deploy could go over a director that works")
	}

	if err != nil {
		return "", 0, err
	}

	return "the mgmt director answers, and " + written, 0, nil
}

// deployed reports whether the mgmt director lists the OCF director's
// deployment. It needs the env file, which genesis reads to reach the mgmt
// director.
func (x *ocfRun) deployed(ctx context.Context) (bool, error) {
	rows, code, err := x.boshList(ctx, blocStepPreflight, "--parent", "deployments")
	if err != nil {
		return false, err
	}

	if code != 0 {
		return false, x.loadFailed(code)
	}

	return slices.ContainsFunc(rows, func(r map[string]any) bool { return rowString(r, "name") == x.rendered.Deployment }), nil
}

// checkKnown refuses an update of a director that this host holds no record
// of, while the vault-migrated marker is absent as well. A host that lost its
// state reads the bloc's secrets from the inception vault again, whose copies
// may be old, and the update would give them to a director that works.
func (x *ocfRun) checkKnown() error {
	for _, path := range []string{x.gatePassed(), x.updatePending()} {
		held, err := fileExists(path)
		if err != nil {
			return stepFailed(err)
		}

		if held {
			return nil
		}
	}

	migrated, err := x.migrated(x.in.Bloc)
	if err != nil {
		return vaultRefusal(err, stepFailed(err))
	}

	if migrated {
		return nil
	}

	return x.checkStarted("nor the bloc's " + vault.MigratedMarkerName + " marker, so the update could read the bloc's secrets from the wrong vault")
}

// checkStarted refuses a director that the mgmt director lists, unless the
// record says that create is still building it. why is what could go wrong.
func (x *ocfRun) checkStarted(why string) error {
	started, err := x.started()
	if started {
		return nil
	}

	return mgmtenv.Refuse(blocenv.CodeOCFStateMissing, "the mgmt director lists %s, but this host holds no record of building it, %s; for a director that was built before, %s, and then %s takes it over; %s", x.rendered.Deployment, why, recordMigration(x.in.Bloc), verbOCFUpdate, checkFirst(err))
}

// deploy deploys the director. A create first records that the deployment is
// its own, while an update has its own record from its preflight.
func (x *ocfRun) deploy(ctx context.Context) (string, int, error) {
	if x.k.verb == verbOCFCreate {
		err := x.writeStarted()
		if err != nil {
			return "", 0, err
		}
	}

	return x.blocRun.deploy(ctx)
}

// updatePreflight claims the env, writes the env file, which genesis needs
// to reach the mgmt director, and refuses a director that the mgmt
// director does not list, or that checkKnown doesn't know. Once every check
// has passed, it writes the update record and only then removes the gate
// marker, since the deploy changes the director that passed the gate, and a
// run stopped between the two still leaves the next update something to
// finish.
func (x *ocfRun) updatePreflight(ctx context.Context) (string, int, error) {
	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	written, err := x.writeEnvFile(ctx)
	if err != nil {
		return "", 0, err
	}

	listed, err := x.deployed(ctx)
	if err != nil {
		return "", 0, err
	}

	if !listed {
		return "", 0, mgmtenv.Refuse(blocenv.CodeOCFDirectorMissing, "the mgmt director lists no deployment %s, so there is no OCF director to update; %s builds it", x.rendered.Deployment, verbOCFCreate)
	}

	err = x.checkKnown()
	if err != nil {
		return "", 0, err
	}

	err = x.writeUpdatePending()
	if err != nil {
		return "", 0, err
	}

	err = os.Remove(x.gatePassed())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", 0, stepFailed(fmt.Errorf("remove the gate marker of %s: %w", x.rendered.Env, err))
	}

	return "the mgmt director answers and lists " + x.rendered.Deployment + ", and " + written, 0, nil
}

// mgmtStemcell makes sure the mgmt director has the pinned stemcell for
// the OCF env's own CPI, which Genesis names <env>.pve.bosh from the cpi
// config that the kit builds. A deploy uploads that cpi config first and
// then refuses to go on unless the director holds the exact stemcell for
// each CPI the deployment uses, so a stemcell that the mgmt director took
// before the CPI existed does not count. The step skips the work when the
// stemcell is there for the CPI. Otherwise it uploads the cpi config
// itself and then asks the mgmt director to fetch the stemcell by its URL,
// which the director adds for each CPI that lacks it. A genesis command
// that exits nonzero is a refusal with CodeOCFStemcellUploadFailed.
func (x *ocfRun) mgmtStemcell(ctx context.Context) (string, int, error) {
	cpi := x.rendered.Env + ".pve.bosh"

	rows, code, err := x.boshList(ctx, ocfStepMgmtStemcell, "--parent", "stemcells")
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, x.stemcellRefusal("bosh stemcells", code)
	}

	if slices.ContainsFunc(rows, func(r map[string]any) bool {
		return x.isPinnedStemcell(r) && rowString(r, "cpi") == cpi
	}) {
		return "the mgmt director already has stemcell " + x.stemcellName() + " for CPI " + cpi, 0, nil
	}

	code, err = x.runGenesis(ctx, ocfStepMgmtStemcell, nil, "bosh-configs", "upload", "--type", "cpi", "-y")
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, x.stemcellRefusal("bosh-configs upload", code)
	}

	code, err = x.runGenesis(ctx, ocfStepMgmtStemcell, nil,
		"bosh", "--parent", "upload-stemcell", "--sha1="+x.rendered.StemcellSHA1, x.rendered.StemcellURL)
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, x.stemcellRefusal("bosh upload-stemcell", code)
	}

	return "the mgmt director fetched stemcell " + x.stemcellName() + " for CPI " + cpi + " and checked its SHA-1", 0, nil
}

// stemcellRefusal is the mgmt stemcell step's refusal for a genesis
// command that exited code.
func (x *ocfRun) stemcellRefusal(command string, code int) error {
	return mgmtenv.Refuse(blocenv.CodeOCFStemcellUploadFailed, "genesis %s exited %d while giving the mgmt director stemcell %s for %s; the job's log holds its output%s", command, code, x.stemcellName(), x.rendered.Env, x.fatalNote())
}

// stemcell asks the new director to fetch the pinned stemcell by its URL,
// with its SHA-1 for the director to check, unless the director already
// lists it.
func (x *ocfRun) stemcell(ctx context.Context) (string, int, error) {
	listed, code, err := x.hasStemcell(ctx, ocfStepStemcell)
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, x.loadFailed(code)
	}

	if listed {
		return "the director already has stemcell " + x.stemcellName(), 0, nil
	}

	code, err = x.runGenesis(ctx, ocfStepStemcell, nil,
		"bosh", "--self", "upload-stemcell", "--sha1="+x.rendered.StemcellSHA1, x.rendered.StemcellURL)
	if err != nil || code != 0 {
		return "", code, err
	}

	return "the director fetched stemcell " + x.stemcellName() + " and checked its SHA-1", 0, nil
}

// hasStemcell reports whether the new director lists the pinned stemcell.
func (x *ocfRun) hasStemcell(ctx context.Context, step string) (bool, int, error) {
	return x.listsPinnedStemcell(ctx, step, "--self")
}

// gate checks that the new director answers with a UUID, lists the pinned
// stemcell, and that `genesis <env> info` succeeds, without any of its
// output, which holds the director's credentials. It records the
// director's name, UUID, and version as step_progress events, whose
// messages read director_name=<name>, director_uuid=<uuid>, and
// director_version=<version>. Once the gate passes, it writes the marker
// that keeps a later run from building the director again.
func (x *ocfRun) gate(ctx context.Context) (string, int, error) {
	rows, code, err := x.boshList(ctx, blocStepGate, "--self", "env")
	if err != nil {
		return "", 0, err
	}

	if code != 0 || len(rows) == 0 || rowString(rows[0], "uuid") == "" {
		return "", 0, mgmtenv.Refuse(blocenv.CodeOCFGateFailed, "the director of %s gave no uuid through genesis bosh --self env", x.rendered.Env)
	}

	for _, k := range []string{"name", "uuid", "version"} {
		err = x.j.Emit(progress.Event{Kind: progress.EventStepProgress, Step: blocStepGate, Message: "director_" + k + "=" + rowString(rows[0], k)})
		if err != nil {
			return "", 0, err
		}
	}

	listed, code, err := x.hasStemcell(ctx, blocStepGate)
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, x.loadFailed(code)
	}

	if !listed {
		return "", 0, mgmtenv.Refuse(blocenv.CodeOCFGateFailed, "the director does not list stemcell %s", x.stemcellName())
	}

	// The kit's info hook prints the director's credentials, so none of
	// its output reaches the job, and a failure gives its FATAL lines.
	fatal := &fatalLines{}

	code, err = x.runGenesisTo(ctx, blocStepGate, io.Discard, fatal, "info")
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeOCFGateFailed, "genesis info for the env exited %d%s", code, infoFailure(fatal))
	}

	err = os.WriteFile(x.gatePassed(), nil, 0o600)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("write the gate marker of %s: %w", x.rendered.Env, err))
	}

	err = x.removeUpdatePending()
	if err != nil {
		return "", 0, err
	}

	err = x.removeStarted()
	if err != nil {
		return "", 0, err
	}

	return "the director answers, lists its stemcell, and genesis info succeeds", 0, nil
}

// runOCFCreate builds the bloc's OCF director from the host it runs on. It
// takes no arguments: the bloc comes from the host's enrollment, and the
// env file from the bloc config and the bloc's vault.
func runOCFCreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostOCFCreate().create(ctx, j)
}

// runOCFUpdate deploys the bloc's OCF director again from the host it
// runs on. Like create, it takes no arguments.
func runOCFUpdate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostOCFCreate().update(ctx, j)
}

// hostOCFCreate is the verbs against the host they run on.
func hostOCFCreate() ocfCreate {
	return ocfCreate{
		blocDeploy: hostBlocDeploy(ocfCreateBudget, func(bloc string) (blocenv.Inputs, error) {
			return hostBlocInputs(bloc, "bosh", "bosh", "ocf", blocenv.CodeOCFConfigMissing)
		}),
		migrated: vault.ReadBlocVaultMigrated,
	}
}
