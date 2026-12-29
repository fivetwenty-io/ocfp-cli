package jobexec

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

// verbVaultMgmtCreate deploys the bloc's mgmt vault through its mgmt
// director.
const verbVaultMgmtCreate = "vault.mgmt.create"

// vaultMgmtBudget is how long vault.mgmt.create has to stop once a cancel
// arrives. Genesis gets an interrupt and most of it to stop the deploy.
const vaultMgmtBudget = 90 * time.Second

// vaultSealTimeout bounds one node's seal status read.
const vaultSealTimeout = 5 * time.Second

// vaultSealMax bounds the seal status body that the read takes.
const vaultSealMax = 64 << 10

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbVaultMgmtCreate, cancelBudget: vaultMgmtBudget, run: runVaultMgmtCreate})

// sealState is what a vault node's sys/seal-status says of it.
type sealState struct {
	Initialized bool `json:"initialized"`
	Sealed      bool `json:"sealed"`

	// Threshold is how many shares unseal the node, and Shares how many
	// the vault's key was split into.
	Threshold int `json:"t"`
	Shares    int `json:"n"`
}

// vaultNode is one node of the mgmt vault deployment.
type vaultNode struct {
	instance, ip string
}

// vaultCreate is the vault.mgmt.create verb, with what it reads from its
// host made explicit.
type vaultCreate struct {
	blocDeploy

	// seal reads the seal status of the vault node at addr, which needs no
	// token, and checks the node's certificate against the vault's CA in
	// caPEM.
	seal sealReader

	// migrated reports whether the bloc's vault-migrated marker exists,
	// after which the bloc's vault is the mgmt vault itself.
	migrated func(bloc string) (bool, error)

	// held starts the ticker of a withheld run's notices. Nil ticks once
	// a minute.
	held heldTicker
}

// sealReader reads the seal status of the vault node at addr, checking its
// certificate against the CA in caPEM.
type sealReader func(ctx context.Context, caPEM []byte, addr string) (sealState, error)

// vaultKind is the vault verb's part in the shared steps.
func vaultKind() blocKind {
	return blocKind{
		verb: verbVaultMgmtCreate, state: "vault", render: blocenv.RenderVault,
		configMissing: blocenv.CodeVaultConfigMissing, handEdited: blocenv.CodeVaultEnvHandEdited,
		busy: blocenv.CodeVaultEnvBusy, mgmtDown: blocenv.CodeVaultMgmtDown,
		deployFailed: blocenv.CodeVaultDeployFailed,
	}
}

// vaultRun is one run of the vault verb.
type vaultRun struct {
	*blocRun

	seal sealReader
	held heldTicker

	migrated func(bloc string) (bool, error)

	// ca is the vault's CA certificate, once a step has read it.
	ca []byte

	// initialized is set when the preflight finds a node of the vault
	// initialized. The run then deploys nothing and only unseals.
	initialized bool

	// listed is whether the last listing named the vault's deployment, and
	// unaddressed the VMs it gave with no IP address.
	listed      bool
	unaddressed []string

	// unkept is set once the job has warned that it can't keep the list of the
	// nodes on this host.
	unkept bool
}

// The vault verb's own steps, by name.
const (
	vaultStepStemcell = "stemcell"
	vaultStepInit     = "init"
	vaultStepUnseal   = "unseal"
)

// create deploys the mgmt vault, has the vault's kit initialize and unseal
// it, and checks that every node is initialized and unsealed. The kit's
// output is never relayed, since it carries the vault's unseal shares and
// root token. The shares stay where the kit backs them up in the bloc's
// vault, and the root token in the host's safe target for the env.
func (v vaultCreate) create(ctx context.Context, j Job) (int, error) {
	x := &vaultRun{blocRun: newBlocRun(v.blocDeploy, vaultKind(), j), seal: v.seal, held: v.held, migrated: v.migrated}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, x.render},
		{blocStepPreflight, x.preflight},
		{blocStepSecrets, x.secrets},
		{vaultStepStemcell, x.stemcell},
		{blocStepDeploy, x.deploy},
		{vaultStepInit, x.init},
		{vaultStepUnseal, x.unseal},
		{blocStepGate, x.gate},
	})
}

// stemcell gives the mgmt director the stemcell that the vault's env pins,
// since a deploy refuses to go on when the director lacks it. A vault that is
// initialized already deploys nothing, so it needs none.
func (x *vaultRun) stemcell(ctx context.Context) (string, int, error) {
	if x.initialized {
		return "skipped, since the vault is initialized", 0, nil
	}

	msg, err := x.ensureStemcell(ctx, vaultStepStemcell, "the mgmt director", blocenv.CodeVaultStemcellUploadFailed)

	return msg, 0, err
}

// preflight claims the env and writes the env file. A vault with a node
// that is initialized already is not deployed again, since a deploy rolls
// each node and every one comes back sealed, so the run goes on to unseal
// it. A vault that the director does not list is deployed only once the
// director says that it has none.
func (x *vaultRun) preflight(ctx context.Context) (string, int, error) {
	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	written, err := x.writeEnvFile(ctx)
	if err != nil {
		return "", 0, err
	}

	nodes, code, err := x.nodes(ctx, blocStepPreflight)
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, x.loadFailed(code)
	}

	if !x.listed {
		err = x.checkAbsent(ctx, "mgmt", blocenv.CodeVaultStateUnknown, mgmtenv.CodeEnvLoadFailed)
		if err != nil {
			return "", 0, err
		}
	}

	unread := slices.Clone(x.unaddressed)

	for _, n := range nodes {
		s, err := x.sealOf(ctx, n.ip)
		if err != nil {
			unread = append(unread, n.instance)

			werr := x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: blocStepPreflight, Message: fmt.Sprintf(
				"vault node %s does not report its seal status, so this run can't tell whether it serves a vault", n.instance)})
			if werr != nil {
				return "", 0, werr
			}

			continue
		}

		x.initialized = x.initialized || s.Initialized
	}

	err = x.checkUnread(len(nodes), unread)
	if err != nil {
		return "", 0, err
	}

	switch {
	case !x.listed:
		return fmt.Sprintf("the mgmt director answers and %s is not deployed yet, and %s", x.rendered.Deployment, written), 0, nil
	case x.initialized:
		return fmt.Sprintf("%s is initialized, so this run deploys nothing and unseals its nodes, and %s", x.rendered.Deployment, written), 0, nil
	}

	return fmt.Sprintf("the mgmt director answers and no node of %s is initialized, and %s", x.rendered.Deployment, written), 0, nil
}

// checkUnread refuses a vault that the director lists and that no node reports
// initialized, when the director lists none of its nodes or some of them can't
// be read, unless the record says that create is still building it. Such a
// vault may hold the bloc's secrets, and a deploy could go over it. Once a
// node is initialized, the vault is built, so the record goes, and nodes that
// are down later never pass for ones that serve no vault.
func (x *vaultRun) checkUnread(read int, unread []string) error {
	if x.initialized {
		return x.removeStarted()
	}

	if !x.listed || (read > 0 && len(unread) == 0) {
		return nil
	}

	started, err := x.started()
	if started {
		return nil
	}

	found := "it lists no node of it"

	if len(unread) > 0 {
		slices.Sort(unread)

		found = "no node reports an initialized vault, and " + strings.Join(unread, ", ") + " can't be asked"
	}

	return mgmtenv.Refuse(blocenv.CodeVaultStateUnknown, "the mgmt director lists %s, but %s, so a deploy could go over a vault that holds the bloc's secrets; run %s again once its nodes answer, and if they never do, %s",
		x.rendered.Deployment, found, verbVaultMgmtCreate, noWayForward(err))
}

// secrets adds the secrets the env lacks, unless the vault is initialized.
func (x *vaultRun) secrets(ctx context.Context) (string, int, error) {
	if x.initialized {
		return "skipped, since the vault is initialized", 0, nil
	}

	return x.blocRun.secrets(ctx)
}

// deploy deploys the vault, unless it is initialized. The kit's post-deploy
// hook initializes and unseals a new vault and prints its shares and root
// token, so genesis's output is withheld. When Genesis halts its preflight
// before the deploy begins, which is before the hook could run, the job
// relays Genesis's error lines, and the refusal names the halt.
func (x *vaultRun) deploy(ctx context.Context) (string, int, error) {
	if x.initialized {
		return "skipped, since the vault is initialized", 0, nil
	}

	err := x.writeStarted()
	if err != nil {
		return "", 0, err
	}

	code, run, err := x.withheldGenesis(ctx, blocStepDeploy, "deploy", true, genesisDeployArgs()...)
	if err != nil {
		return "", 0, err
	}

	if code == 0 {
		return "", 0, nil
	}

	switch {
	case len(run.tasks) > 0:
		err = x.nodesAfterFailure(ctx)
		if err != nil {
			return "", 0, err
		}

		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultDeployFailed,
			"genesis deploy exited %d for %s; the job's log leaves its output out and names the BOSH tasks it ran", code, x.rendered.Deployment)
	case run.relay.halt != "":
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultDeployFailed,
			"genesis deploy exited %d for %s at Genesis's preflight, before any BOSH task ran: %s", code, x.rendered.Deployment, run.relay.halt)
	case len(run.relay.lines) > 0:
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultDeployFailed,
			"genesis deploy exited %d for %s at Genesis's preflight, before any BOSH task ran; the job's log shows Genesis's error lines", code, x.rendered.Deployment)
	default:
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultDeployFailed,
			"genesis deploy exited %d for %s before any BOSH task ran; the job's log leaves its output out", code, x.rendered.Deployment)
	}
}

// init has the kit initialize the vault when no node of it is, and checks
// that the kit backed the shares up in the bloc's vault. It reports the
// share threshold and count, and the path, and never a value.
func (x *vaultRun) init(ctx context.Context) (string, int, error) {
	states, err := x.states(ctx, vaultStepInit, blocenv.CodeVaultInitFailed)
	if err != nil {
		return "", 0, err
	}

	did := "found the vault initialized"

	if !anyState(states, func(s sealState) bool { return s.Initialized }) {
		code, _, err := x.withheldGenesis(ctx, vaultStepInit, "do init", false, "do", "init")
		if err != nil {
			return "", 0, err
		}

		if code != 0 {
			return "", 0, mgmtenv.Refuse(blocenv.CodeVaultInitFailed, "genesis do init exited %d for %s", code, x.rendered.Deployment)
		}

		states, err = x.states(ctx, vaultStepInit, blocenv.CodeVaultInitFailed)
		if err != nil {
			return "", 0, err
		}

		did = "initialized the vault"
	}

	first, ok := firstState(states, func(s sealState) bool { return s.Initialized })
	if !ok {
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultInitFailed, "no node of %s reports itself initialized after genesis do init", x.rendered.Deployment)
	}

	// The vault is built from here on, whatever the later steps find.
	err = x.removeStarted()
	if err != nil {
		return "", 0, err
	}

	migrated, err := x.migrated(x.in.Bloc)
	if err != nil {
		return "", 0, vaultRefusal(err, stepFailed(err))
	}

	at, err := x.sharesHeld(migrated)
	if err != nil {
		return "", 0, err
	}

	switch {
	case at == "" && !migrated:
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultSharesMissing,
			"%s is initialized, but the bloc's vault holds no unseal shares at %s; the shares may be only inside the new vault, so keep its nodes running until they are copied out", x.rendered.Deployment, x.sharesPath())
	case at == "":
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultSharesMissing,
			"%s is initialized, and this is not a fault in the vault: the bloc was migrated without sealing its unseal shares to their holders, so the bloc's vault holds them neither at %s nor at %s; "+
				"if the inception vault is still there, run %s, whose %s step seals them, and then run this job again; "+
				"if it was removed, the copies that the holders keep are the only ones, so make sure enough of them are safe, and open a sealed node with `ocfp vault unseal`, since this job goes on refusing here",
			x.rendered.Deployment, x.sharesPath(), x.handoffPath(), verbVaultMgmtMigrate, migrateStepHandoff)
	}

	err = x.progress(vaultStepInit, [][2]string{
		{"threshold", strconv.Itoa(first.Threshold)},
		{"shares", strconv.Itoa(first.Shares)},
		{"shares_path", at},
	})
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("%s, whose key is split into %d shares with %d needed to unseal it; the bloc's vault holds them at %s",
		did, first.Shares, first.Threshold, at), 0, nil
}

// unseal has the kit unseal the vault's nodes when any is sealed, and
// checks that none still is.
func (x *vaultRun) unseal(ctx context.Context) (string, int, error) {
	states, err := x.states(ctx, vaultStepUnseal, blocenv.CodeVaultUnsealFailed)
	if err != nil {
		return "", 0, err
	}

	if !anyState(states, func(s sealState) bool { return s.Sealed }) {
		return fmt.Sprintf("skipped, since no node of %s is sealed", x.rendered.Deployment), 0, nil
	}

	exit, _, err := x.withheldGenesis(ctx, vaultStepUnseal, "do unseal", false, "do", "unseal")
	if err != nil {
		return "", 0, err
	}

	states, err = x.states(ctx, vaultStepUnseal, blocenv.CodeVaultUnsealFailed)
	if err != nil {
		return "", 0, err
	}

	sealed := countStates(states, func(s sealState) bool { return s.Sealed })
	if sealed > 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultUnsealFailed,
			"%d of the %d nodes of %s are still sealed after genesis do unseal, which exited %d", sealed, len(states), x.rendered.Deployment, exit)
	}

	return fmt.Sprintf("unsealed all %d nodes of %s", len(states), x.rendered.Deployment), 0, nil
}

// gate checks that every node of the deployment is initialized and
// unsealed. It records the counts as step_progress events, whose messages
// read nodes=<n>, initialized=<n>, and sealed=<n>.
func (x *vaultRun) gate(ctx context.Context) (string, int, error) {
	states, err := x.states(ctx, blocStepGate, blocenv.CodeVaultGateFailed)
	if err != nil {
		return "", 0, err
	}

	initialized := countStates(states, func(s sealState) bool { return s.Initialized })
	sealed := countStates(states, func(s sealState) bool { return s.Sealed })

	err = x.progress(blocStepGate, [][2]string{
		{"nodes", strconv.Itoa(len(states))},
		{"initialized", strconv.Itoa(initialized)},
		{"sealed", strconv.Itoa(sealed)},
	})
	if err != nil {
		return "", 0, err
	}

	if initialized < len(states) || sealed > 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultGateFailed,
			"of the %d nodes of %s, %d are initialized and %d are sealed", len(states), x.rendered.Deployment, initialized, sealed)
	}

	err = x.keepCA(blocStepGate)
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("all %d nodes of %s answer, initialized and unsealed", len(states), x.rendered.Deployment), 0, nil
}

// keepCA keeps the CA certificate that the run checked the nodes against on
// this host. Once the bloc's secrets have moved into this vault, a sealed one
// can't give the certificate, and ocfp vault unseal needs it to know the
// nodes. The vault works without the copy, so a failure is only a warning,
// and so is a host that keeps another CA, which only a person replaces.
//
// The first copy is made only when the certificate was read from the inception
// vault, where Genesis made it. Any other vault may be this one itself, read
// over a link that may check no certificate, so a person compares the
// fingerprint first, which ocfp vault unseal asks for. The migration marker
// can't decide this, because a host with no inception target reads this vault
// without one.
func (x *vaultRun) keepCA(step string) error {
	_, err := vaultunseal.KeptCA(x.d.stateHome, x.rendered.Env)
	if errors.Is(err, os.ErrNotExist) && !x.in.FromInception {
		return x.j.Emit(progress.Event{
			Kind: progress.EventWarning, Step: step,
			Message: "this host has no copy of the vault's CA certificate, and the job keeps none because it didn't read the certificate from the inception vault, so run ocfp vault unseal in a terminal while the vault is open, which shows the certificate and asks a person to compare its fingerprint",
		})
	}

	err = vaultunseal.KeepCA(x.d.stateHome, x.rendered.Env, x.ca)
	if err == nil {
		return nil
	}

	return x.j.Emit(progress.Event{
		Kind: progress.EventWarning, Step: step,
		Message: "the vault's CA certificate could not be kept on this host, so run ocfp vault unseal --ca with the vault's CA certificate while the vault is open: " + err.Error(),
	})
}

// keepNodes adds the nodes that the director lists to the list that this host
// keeps for ocfp vault unseal. A sealed vault can't say which nodes it has, and
// the director can be down with it. The record of a deploy names only the nodes
// of one that succeeded, so a job adds each node as soon as the director lists
// it, and it never takes one out, which is for ocfp vault unseal to do once
// every node is open. The vault works without the list, so a failure is only a
// warning, given once.
func (x *vaultRun) keepNodes(step string, nodes []vaultNode) error {
	if len(nodes) == 0 {
		return nil
	}

	addrs := make([]string, 0, len(nodes))
	for _, n := range nodes {
		addrs = append(addrs, net.JoinHostPort(n.ip, vaultAPIPort))
	}

	_, err := vaultunseal.GrowNodes(x.d.stateHome, x.rendered.Env, x.rendered.Repo, addrs)
	if err == nil {
		return nil
	}

	return x.warnUnkept(step, err.Error())
}

func (x *vaultRun) warnUnkept(step, why string) error {
	if x.unkept {
		return nil
	}

	x.unkept = true

	return x.j.Emit(progress.Event{
		Kind: progress.EventWarning, Step: step,
		Message: "this host may lack a node in its list of the vault's nodes, so while the vault is open run ocfp vault unseal with --node for each node that the mgmt director lists: " + why,
	})
}

// nodesAfterFailure keeps the nodes that the director lists after a deploy that
// failed, since it can have added some first. The deploy stays the reason that
// the job failed, so a list that can't be read is only a warning.
func (x *vaultRun) nodesAfterFailure(ctx context.Context) error {
	_, code, err := x.nodes(ctx, blocStepDeploy)
	if ctx.Err() != nil {
		return err
	}

	switch {
	case err != nil:
		return x.warnUnkept(blocStepDeploy, "the director's list could not be read after the failed deploy")
	case code != 0:
		return x.warnUnkept(blocStepDeploy, fmt.Sprintf("genesis bosh exited %d while listing the nodes after the failed deploy", code))
	}

	return nil
}

// states lists the vault's nodes and reads each one's seal status. A
// deployment with no node, or a node that does not report its status, is
// a refusal with code. A genesis run that exits other than 0 is one too.
func (x *vaultRun) states(ctx context.Context, step, code string) ([]sealState, error) {
	nodes, exit, err := x.nodes(ctx, step)
	if err != nil {
		return nil, err
	}

	if exit != 0 {
		return nil, mgmtenv.Refuse(code, "genesis bosh for the env exited %d while listing the vault's nodes%s", exit, x.fatalNote())
	}

	if len(nodes) == 0 {
		return nil, mgmtenv.Refuse(code, "the mgmt director lists no node of %s", x.rendered.Deployment)
	}

	states := make([]sealState, 0, len(nodes))

	for _, n := range nodes {
		s, err := x.sealOf(ctx, n.ip)
		if err != nil {
			return nil, mgmtenv.Refuse(code, "vault node %s does not report its seal status", n.instance)
		}

		states = append(states, s)
	}

	return states, nil
}

// withheldRun is what a withheld run of genesis may report: the BOSH
// tasks it named, and, for a relaying run, the error lines relayedErrors
// lets through.
type withheldRun struct {
	tasks []int
	relay relayReport
}

// withheldGenesis runs `genesis <env> <args...>` for the step with all of
// its output withheld, and logs in its place a line of counts and BOSH
// task numbers. While genesis runs, it logs heldNotice once a minute, so
// the operator sees the run go on; the notice carries none of genesis's
// output, not even BOSH's stage lines. With relay set, it also logs the error lines that
// relayedErrors lets through, and has genesis wrap its messages wide
// enough that no value is broken across lines. Its standard input is
// empty, so a kit that asks for a key reads none.
func (x *vaultRun) withheldGenesis(ctx context.Context, step, what string, relay bool, args ...string) (int, withheldRun, error) {
	stdout, stderr := withheld{relay: relay}, withheld{relay: relay}

	// A copy of the run, so only this run of genesis has its logs quieted.
	quiet := *x.blocRun
	quiet.d.genesis.environ = append(slices.Clone(quiet.d.genesis.environ), genesisQuietLogs()...)

	if relay {
		quiet.d.genesis.environ = append(quiet.d.genesis.environ, "GENESIS_OUTPUT_COLUMNS="+strconv.Itoa(relayColumns))
	}

	stopNotices := x.heldNotices(what)
	code, err := quiet.runGenesisTo(ctx, step, &stdout, &stderr, args...)
	herr := stopNotices()

	run := withheldRun{relay: relayedErrors(&stdout, &stderr), tasks: namedTasks(&stdout, &stderr)}
	lerr := errors.Join(herr, x.j.Log("stderr", withheldSummary(what, &stdout, &stderr)))

	if lerr == nil && len(run.relay.lines) > 0 {
		lerr = x.logRelayed(run.relay)
	}

	if err != nil {
		return code, run, err
	}

	return code, run, lerr
}

// heldEvery is how often a withheld run of genesis says it still runs.
const heldEvery = time.Minute

// codeVaultOutputHeld begins the line a withheld run of genesis logs each
// minute it runs. It is part of the verb's contract with whoever reads its
// output, so it never changes once it ships.
const codeVaultOutputHeld = "VAULT_OUTPUT_HELD"

// heldTicker starts the ticks of a withheld run's notices, and gives a
// func that stops them.
type heldTicker func() (<-chan time.Time, func())

// minuteTicker ticks every heldEvery.
func minuteTicker() (<-chan time.Time, func()) {
	t := time.NewTicker(heldEvery)

	return t.C, t.Stop
}

// heldNotice is the line a withheld run of genesis logs once it has run
// for minutes minutes. what is the run's arguments, such as "deploy" or
// "do unseal".
func heldNotice(what string, minutes int) string {
	unit := " minutes"
	if minutes == 1 {
		unit = " minute"
	}

	return codeVaultOutputHeld + ": The vault " + strings.TrimPrefix(what, "do ") + " is still running (" +
		strconv.Itoa(minutes) + unit + " so far); its output is held back because it prints secrets."
}

// heldNotices logs heldNotice at each tick of the run's ticker, the n-th
// tick for n minutes, until the func it returns is called. That func stops
// the ticker, waits for any notice being logged, and returns the first
// error a notice met. After an error, no more notices are logged.
func (x *vaultRun) heldNotices(what string) func() error {
	start := x.held
	if start == nil {
		start = minuteTicker
	}

	ticks, stopTicks := start()
	done := make(chan struct{})
	result := make(chan error, 1)

	go func() {
		var first error

		for n := 1; ; n++ {
			select {
			case <-done:
				result <- first

				return
			case <-ticks:
				if first == nil {
					first = x.j.Log("stderr", heldNotice(what, n))
				}
			}
		}
	}()

	return func() error {
		stopTicks()
		close(done)

		return <-result
	}
}

// logRelayed logs the error lines of a preflight halt, and how many it
// left out.
func (x *vaultRun) logRelayed(r relayReport) error {
	if err := x.j.Log("stderr", "Genesis halted its preflight before the deploy began, and so before the kit's post-deploy hook could print a share or token. Its error lines follow."); err != nil {
		return err
	}

	for _, l := range r.lines {
		if err := x.j.Log("stderr", l); err != nil {
			return err
		}
	}

	if r.left == 0 {
		return nil
	}

	unit := " error lines"
	if r.left == 1 {
		unit = " error line"
	}

	return x.j.Log("stderr", "and "+strconv.Itoa(r.left)+unit+" left out, because they looked like they carry a credential or ran past the limit")
}

// genesisLogSlots is how many of the log files that ~/.genesis/config
// lists a withheld run of genesis covers. A config lists one or two.
const genesisLogSlots = 64

// genesisQuietLogs points each log file genesis keeps at /dev/null. Genesis
// writes the kit's info() lines to its log files, and the vault's kit
// passes shares and tokens through info() when a key is malformed or a
// step fails. Genesis takes GENESIS_ACTIVE_LOG_<n> as the path of its n-th
// log, which a parent genesis sets for its children. It then refuses
// /dev/null as no regular file and writes nothing there, or, before it
// checked, writes to /dev/null.
func genesisQuietLogs() []string {
	env := make([]string, genesisLogSlots)
	for i := range env {
		env[i] = "GENESIS_ACTIVE_LOG_" + strconv.Itoa(i) + "=" + os.DevNull
	}

	return env
}

// progress records each pair as a step_progress event of step, whose
// message reads key=value.
func (x *vaultRun) progress(step string, pairs [][2]string) error {
	for _, kv := range pairs {
		err := x.j.Emit(progress.Event{Kind: progress.EventStepProgress, Step: step, Message: kv[0] + "=" + kv[1]})
		if err != nil {
			return err
		}
	}

	return nil
}

// sharesPath is where the vault's kit backs the vault's unseal shares up
// in the bloc's vault.
func (x *vaultRun) sharesPath() string { return vault.PlainSharesPath(x.rendered.SecretsBase) }

// handoffPath is where the migration's seal-handoff step writes each share
// sealed to its holder's key, beside the plain shares' path, so no reader
// that wants plain shares finds them.
func (x *vaultRun) handoffPath() string { return x.rendered.SecretsBase + "/vault/seal/handoff" }

// pathLister lists the names under a path of a vault without reading what
// they hold.
type pathLister interface {
	List(path string) ([]string, error)
}

// sharesHeld returns the path at which the bloc's vault holds the vault's
// shares, or empty when it holds none. It goes by the names under their
// parent path, so no share is ever read. The kit writes the plain shares
// when it initializes the vault, and a migration does not copy them, so
// once the bloc's vault has migrated, the shares sealed to their holders
// stand in for them.
func (x *vaultRun) sharesHeld(migrated bool) (string, error) {
	l, ok := x.in.Vault.(pathLister)
	if !ok {
		return "", stepFailed(errors.New("the bloc's vault cannot list paths"))
	}

	names, err := l.List(path.Dir(x.sharesPath()))
	if err != nil {
		return "", mgmtenv.Refuse(blocenv.CodeVaultSharesMissing, "the bloc's vault cannot list %s", path.Dir(x.sharesPath()))
	}

	switch {
	case slices.Contains(names, path.Base(x.sharesPath())):
		return x.sharesPath(), nil
	case migrated && slices.Contains(names, path.Base(x.handoffPath())):
		return x.handoffPath(), nil
	}

	return "", nil
}

// anyState reports whether any of states meets f.
func anyState(states []sealState, f func(sealState) bool) bool { return slices.ContainsFunc(states, f) }

// countStates counts the states that meet f.
func countStates(states []sealState, f func(sealState) bool) int {
	n := 0

	for _, s := range states {
		if f(s) {
			n++
		}
	}

	return n
}

// firstState returns the first of states that meets f.
func firstState(states []sealState, f func(sealState) bool) (sealState, bool) {
	i := slices.IndexFunc(states, f)
	if i < 0 {
		return sealState{}, false
	}

	return states[i], true
}

// nodes lists the vault deployment's nodes through genesis, or none when
// the mgmt director has no such deployment yet. A genesis run that exits
// other than 0 returns its exit code. Each listing also goes into the list
// that this host keeps.
func (x *vaultRun) nodes(ctx context.Context, step string) ([]vaultNode, int, error) {
	x.listed, x.unaddressed = false, nil

	deployments, code, err := x.boshList(ctx, step, "deployments")
	if err != nil || code != 0 {
		return nil, code, err
	}

	if !slices.ContainsFunc(deployments, func(r map[string]any) bool { return rowString(r, "name") == x.rendered.Deployment }) {
		return nil, 0, nil
	}

	x.listed = true

	vms, code, err := x.boshList(ctx, step, "vms")
	if err != nil || code != 0 {
		return nil, code, err
	}

	var nodes []vaultNode

	for _, r := range vms {
		ips := splitIPs(rowString(r, "ips"))

		i := slices.IndexFunc(ips, func(ip string) bool { return net.ParseIP(ip) != nil })
		if i < 0 {
			x.unaddressed = append(x.unaddressed, rowString(r, "instance"))

			continue
		}

		nodes = append(nodes, vaultNode{instance: rowString(r, "instance"), ip: ips[i]})
	}

	err = x.keepNodes(step, nodes)
	if err != nil {
		return nil, 0, err
	}

	return nodes, 0, nil
}

// runVaultMgmtCreate deploys the bloc's mgmt vault from the host it runs
// on. It takes no arguments: the bloc comes from the host's enrollment,
// and the env file from the bloc config and the bloc's vault.
func runVaultMgmtCreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostVaultCreate().create(ctx, j)
}

// hostVaultCreate is the verb against the host it runs on.
func hostVaultCreate() vaultCreate {
	return vaultCreate{
		blocDeploy: hostBlocDeploy(vaultMgmtBudget, func(bloc string) (blocenv.Inputs, error) {
			return hostBlocInputs(bloc, "", "", "", blocenv.CodeVaultConfigMissing)
		}),
		seal:     hostSealStatus,
		migrated: vault.ReadBlocVaultMigrated,
	}
}

// sealOf reads the seal status of the vault node at ip, on the port the
// vault serves its API on, checking the node's certificate against the
// vault's CA.
func (x *vaultRun) sealOf(ctx context.Context, ip string) (sealState, error) {
	if x.ca == nil {
		ca, err := vaultCA(x.in.Vault, x.rendered.SecretsBase)
		if err != nil {
			return sealState{}, err
		}

		x.ca = ca
	}

	return x.seal(ctx, x.ca, net.JoinHostPort(ip, vaultAPIPort))
}

// vaultAPIPort is the port each vault node serves its API on.
const vaultAPIPort = "443"

// vaultCA reads the vault's CA certificate from the bloc's vault, where
// Genesis keeps it under the env's secrets. A certificate is public, so
// reading it reads no secret.
func vaultCA(v blocenv.VaultReader, base string) ([]byte, error) {
	data, err := v.GetAll(base + "/certs/ca")
	if err != nil {
		return nil, errors.New("the vault's CA certificate cannot be read from the bloc's vault")
	}

	pem, ok := data["certificate"].(string)
	if !ok || pem == "" {
		return nil, errors.New("the bloc's vault holds no CA certificate for the vault")
	}

	return []byte(pem), nil
}

// hostSealStatus reads sys/seal-status from the vault node at addr. The
// endpoint needs no token and says only whether the node is initialized
// and sealed, and how many shares its seal has, so the read sends no
// credential. The node's certificate must chain to the vault's own CA in
// caPEM, which Genesis made for this vault alone. Its names are the
// vault's domain and the loopback address, never the node's own address,
// so the chain is what the read checks.
func hostSealStatus(ctx context.Context, caPEM []byte, addr string) (sealState, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return sealState{}, errors.New("seal status: the vault's CA certificate is not PEM")
	}

	ctx, cancel := context.WithTimeout(ctx, vaultSealTimeout)
	defer cancel()

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, //nolint:gosec // VerifyConnection checks the chain against the vault's own CA
			VerifyConnection:   func(cs tls.ConnectionState) error { return verifyChain(roots, cs) },
		},
	}}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr+"/v1/sys/seal-status", nil)
	if err != nil {
		return sealState{}, fmt.Errorf("seal status: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return sealState{}, fmt.Errorf("seal status: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return sealState{}, fmt.Errorf("seal status: %w", errors.New(resp.Status))
	}

	var s sealState

	err = json.NewDecoder(io.LimitReader(resp.Body, vaultSealMax)).Decode(&s)
	if err != nil {
		return sealState{}, fmt.Errorf("seal status: %w", err)
	}

	return s, nil
}

// verifyChain checks that the peer's certificate chains to roots.
func verifyChain(roots *x509.CertPool, cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("the vault node sent no certificate")
	}

	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}

	_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return fmt.Errorf("the vault node's certificate does not chain to the vault's CA: %w", err)
	}

	return nil
}
