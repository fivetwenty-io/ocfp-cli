package jobexec

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// verbOCFCreate deploys the bloc's OCF BOSH director through its mgmt
// director.
const verbOCFCreate = "bosh.ocf.create"

// ocfCreateBudget is how long bosh.ocf.create has to stop once a cancel
// arrives. Genesis gets an interrupt and most of it to stop the deploy.
const ocfCreateBudget = 90 * time.Second

// ocfStepStemcell gives the new director its stemcell.
const ocfStepStemcell = "stemcell"

// ocfStepMgmtStemcell gives the mgmt director the stemcell for the CPI
// that creates the new director's VM.
const ocfStepMgmtStemcell = "mgmt-stemcell"

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbOCFCreate, cancelBudget: ocfCreateBudget, run: runOCFCreate})

// ocfCreate is the bosh.ocf.create verb, with what it reads from its host
// made explicit.
type ocfCreate struct {
	blocDeploy
}

// ocfKind is the OCF verb's part in the shared steps.
func ocfKind() blocKind {
	return blocKind{
		verb: verbOCFCreate, state: "ocf", render: blocenv.RenderOCF,
		configMissing: blocenv.CodeOCFConfigMissing, handEdited: blocenv.CodeOCFEnvHandEdited,
		busy: blocenv.CodeOCFEnvBusy, mgmtDown: blocenv.CodeOCFMgmtDown,
		deployFailed: blocenv.CodeOCFDeployFailed,
	}
}

// ocfRun is one run of the OCF verb.
type ocfRun struct {
	*blocRun
}

// create gives the mgmt director the stemcell for the OCF director's VM,
// deploys the OCF director, gives it its stemcell, and checks it.
func (o ocfCreate) create(ctx context.Context, j Job) (int, error) {
	x := &ocfRun{blocRun: newBlocRun(o.blocDeploy, ocfKind(), j)}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, x.render},
		{blocStepPreflight, x.preflight},
		{blocStepSecrets, x.secrets},
		{ocfStepMgmtStemcell, x.mgmtStemcell},
		{blocStepDeploy, x.deploy},
		{ocfStepStemcell, x.stemcell},
		{blocStepGate, x.gate},
	})
}

// preflight claims the env, refuses a director that this verb already
// built and checked and that answers, and writes the env file.
func (x *ocfRun) preflight(ctx context.Context) (string, int, error) {
	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	passed, err := fileExists(x.gatePassed())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if passed && x.d.probe(ctx, net.JoinHostPort(x.rendered.DirectorIP, mgmtDirectorPort)) {
		return "", 0, mgmtenv.Refuse(blocenv.CodeOCFDirectorExists, "%s already built and checked the director of %s, and it answers on port %s", verbOCFCreate, x.rendered.Env, mgmtDirectorPort)
	}

	written, err := x.writeEnvFile(ctx, blocStepPreflight)
	if err != nil {
		return "", 0, err
	}

	return "the mgmt director answers, and " + written, 0, nil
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
		"bosh", "--parent", "upload-stemcell", "--sha1", x.rendered.StemcellSHA1, x.rendered.StemcellURL)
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
		"bosh", "--self", "upload-stemcell", "--sha1", x.rendered.StemcellSHA1, x.rendered.StemcellURL)
	if err != nil || code != 0 {
		return "", code, err
	}

	return "the director fetched stemcell " + x.stemcellName() + " and checked its SHA-1", 0, nil
}

// stemcellName names the pinned stemcell by its OS and version.
func (x *ocfRun) stemcellName() string {
	return x.rendered.StemcellOS + "/" + x.rendered.StemcellVersion
}

// hasStemcell reports whether the new director lists the pinned stemcell.
func (x *ocfRun) hasStemcell(ctx context.Context, step string) (bool, int, error) {
	rows, code, err := x.boshList(ctx, step, "--self", "stemcells")
	if err != nil || code != 0 {
		return false, code, err
	}

	return slices.ContainsFunc(rows, x.isPinnedStemcell), 0, nil
}

// isPinnedStemcell reports whether a row of bosh stemcells is the pinned
// stemcell, matched on its OS and version. The version of a stemcell that
// a deployment uses carries a trailing star, which is dropped.
func (x *ocfRun) isPinnedStemcell(r map[string]any) bool {
	return rowString(r, "os") == x.rendered.StemcellOS &&
		strings.TrimRight(rowString(r, "version"), "*") == x.rendered.StemcellVersion
}

// gate checks that the new director answers with a UUID, lists the pinned
// stemcell, and that `genesis <env> info` succeeds. It records the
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

	code, err = x.runGenesis(ctx, blocStepGate, nil, "info")
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeOCFGateFailed, "genesis info for the env exited %d", code)
	}

	err = os.WriteFile(x.gatePassed(), nil, 0o600)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("write the gate marker of %s: %w", x.rendered.Env, err))
	}

	return "the director answers, lists its stemcell, and genesis info succeeds", 0, nil
}

// runOCFCreate builds the bloc's OCF director from the host it runs on. It
// takes no arguments: the bloc comes from the host's enrollment, and the
// env file from the bloc config and the bloc's vault.
func runOCFCreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostOCFCreate().create(ctx, j)
}

// hostOCFCreate is the verb against the host it runs on.
func hostOCFCreate() ocfCreate {
	return ocfCreate{blocDeploy: hostBlocDeploy(ocfCreateBudget, func(bloc string) (blocenv.Inputs, error) {
		return hostBlocInputs(bloc, "bosh", "bosh", "ocf", blocenv.CodeOCFConfigMissing)
	})}
}
