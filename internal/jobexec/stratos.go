package jobexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/marker"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// verbStratosDeploy deploys the Stratos console onto the bloc's CF, with a
// database from Blacksmith's marketplace.
const verbStratosDeploy = "stratos.deploy"

// stratosState is the directory under ocfp's state home that holds the
// console's gate marker and the release it pushes. The CF env's lock stays
// under cfState, so the console and CF never deploy at once.
const stratosState = "stratos"

// The steps the Stratos verb runs after render and preflight.
const (
	stratosStepDeploy = "deploy"
	stratosStepVerify = "verify"
	stratosStepGate   = "gate"
)

// The console's names in CF. The org, the space, the app, and the route's
// host are the ones the cf kit's addon pushes to.
const (
	stratosOrg       = "system"
	stratosSpace     = "stratos"
	stratosApp       = "apps"
	stratosHostLabel = "console"
	stratosDB        = "stratos-db"
	stratosDBKey     = "stratos-db-key"
	stratosDBService = "postgresql"
	stratosDBPlan    = "standalone"
	stratosDBPort    = "5432"
	stratosDBGroup   = "stratos-db"
	stratosCFGroup   = "stratos-cf"
	stratosCFPorts   = "443,2222"
	stratosDBSubnet  = "ocfp-1"
)

// How often, and how far apart, the deploy reads the console's database
// while an operation on it is in progress, which is how long Blacksmith
// may take to deploy or delete one.
const (
	stratosDBTries = 60
	stratosDBPause = 15 * time.Second
)

// The Stratos release the console runs, which the job fetches itself and
// checks against the digest GitHub publishes for it, in place of the
// addon's own download. It is a 5.x release, which reads CF's v3 API,
// since CF has no v2 API and a 4.x console shows no orgs, spaces, or
// apps. Stratos names its CF bundle stratos-cf- from 5.0.
const (
	stratosVersion   = "5.5.3"
	stratosZipName   = "stratos-cf-v" + stratosVersion + ".zip"
	stratosZipURL    = "https://github.com/cloudfoundry/stratos/releases/download/v" + stratosVersion + "/" + stratosZipName
	stratosZipSHA256 = "ffae915e9f6e9fc627631d2aa12bdc50fd078e42a8d0434043d308e6f3bc85b3"
	stratosZipMax    = 256 << 20
)

// errStratosNoState reports a host with no state home, or a bloc name that
// cannot name a directory of its own, so no marker can be looked for.
var errStratosNoState = errors.New("the host has no state home, or the bloc name cannot name a state directory")

// StratosPresent reports whether the Stratos console runs on bloc's CF,
// read from the gate marker this verb writes under stateHome once CF runs
// every instance of the console and the console answers through HAProxy,
// and which teardown.stratos removes with the console. The console is a
// CF app and no deployment of its own, so no director lists it. It says
// false only when the marker is absent, and returns an error when the
// marker cannot be read.
func StratosPresent(stateHome, bloc string) (bool, error) {
	if stateHome == "" || bloc == "" || bloc == "." || bloc == ".." || strings.ContainsAny(bloc, `/\`) {
		return false, errStratosNoState
	}

	held, err := marker.Held(filepath.Join(stateHome, stratosState, bloc+blocenv.OCFSuffix, "gate-passed"))
	if err != nil {
		return false, fmt.Errorf("the console's gate-passed marker cannot be read: %w", err)
	}

	return held, nil
}

// stratosDBKeys are the keys the console's database connection holds in
// the bloc's vault, which the addon reads. Each is named and never shown.
var stratosDBKeys = []string{"scheme", "hostname", "port", "username", "password", "database"}

// stratosInfoStarts are the lines after which the addon prints the
// console's info, which holds its admin password and its UAA client
// secret: the line that reports the push, and the info's own header. The
// job logs nothing of the addon's output from either onward.
var stratosInfoStarts = []string{"Stratos deployment completed successfully", "Stratos UI Deployment:"}

// stratosWithheld is the one line the job logs in place of the addon's
// info, which names where the console's database connection is in the
// bloc's vault, at p, by its keys alone.
func stratosWithheld(p string) string {
	keys := strings.Join(stratosDBKeys[:len(stratosDBKeys)-1], ", ") + ", and " + stratosDBKeys[len(stratosDBKeys)-1]

	return "(the job withholds the rest of the addon's output, the console's info, since it holds connection details and credentials. " +
		"The console's database connection is in the bloc's vault at " + p + ", under the keys " + keys + ", and users sign in to the console through UAA.)"
}

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbStratosDeploy, cancelBudget: cfBudget, run: runStratosDeploy})

// stratosDeploy is the Stratos verb, with what it reads from its host made
// explicit.
type stratosDeploy struct {
	cfDeploy

	// download writes the body at url to w.
	download func(ctx context.Context, url string, w io.Writer) error

	// writeVault merges data into the record at p of the bloc's vault.
	writeVault func(bloc, p string, data map[string]any) error

	// zipURL and zipSHA256 are the Stratos release and its digest.
	zipURL, zipSHA256 string

	// lookup resolves a name to its addresses.
	lookup func(ctx context.Context, host string) ([]string, error)

	// dbTries and dbPause bound how long the deploy waits for an
	// operation in progress on the console's database to finish.
	dbTries int
	dbPause time.Duration
}

// stratosRun is one run of the verb.
type stratosRun struct {
	*cfRun

	s stratosDeploy

	// host is the console's name, the route the addon pushes it to, and
	// system its name on CF's system domain, the second route the addon
	// maps, which HAProxy's certificate covers. dir is its state
	// directory.
	host, system, dir string

	// space is the GUID of the console's space.
	space string
}

// runStratosDeploy deploys the console onto the bloc of the host it runs
// on. It takes no arguments: the bloc comes from the host's enrollment.
func runStratosDeploy(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostStratosDeploy().run(ctx, j)
}

// newRun starts a run. It shares the CF verbs' run, with the console's
// codes in place of CF's.
func (s stratosDeploy) newRun(j Job) *stratosRun {
	c := &cfRun{c: s.cfDeploy, environ: s.genesis.environ}

	k := blocKind{
		verb: verbStratosDeploy, state: cfState,
		configMissing: blocenv.CodeStratosConfigMissing, handEdited: blocenv.CodeStratosConfigMissing,
		busy: blocenv.CodeStratosEnvBusy, mgmtDown: blocenv.CodeStratosPreflightFailed,
		deployFailed: blocenv.CodeStratosDeployFailed,
	}
	k.render = func(in blocenv.Inputs) (blocenv.Rendered, error) {
		r, err := blocenv.RenderCF(in)
		c.cf = r

		return r.Rendered, err
	}

	c.blocRun = newBlocRun(s.blocDeploy, k, j)

	return &stratosRun{cfRun: c, s: s}
}

// run runs the verb's steps: render, preflight, deploy, verify, and gate.
func (s stratosDeploy) run(ctx context.Context, j Job) (int, error) {
	x := s.newRun(j)
	defer x.close()

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, stratosCoded(blocenv.CodeStratosConfigMissing, x.renderStratos)},
		{blocStepPreflight, stratosCoded(blocenv.CodeStratosPreflightFailed, x.preflightStratos)},
		{stratosStepDeploy, stratosCoded(blocenv.CodeStratosDeployFailed, x.deployStratos)},
		{stratosStepVerify, stratosCoded(blocenv.CodeStratosVerifyFailed, x.verifyStratos)},
		{stratosStepGate, stratosCoded(blocenv.CodeStratosGateFailed, x.gateStratos)},
	})
}

// stratosCoded is codedStep for the console's steps, which also share CF's
// login and cf commands: a refusal those raise with one of CF's codes
// leaves with code, and keeps its reason. The refusal of a marker that
// cannot be read passes as it is.
func stratosCoded(code string, fn func(context.Context) (string, int, error)) func(context.Context) (string, int, error) {
	return codedStep(code, func(ctx context.Context) (string, int, error) {
		msg, exit, err := fn(ctx)

		var refusal *mgmtenv.Refusal
		if errors.As(err, &refusal) && !strings.HasPrefix(refusal.Code, "STRATOS_") && refusal.Code != blocenv.CodeVaultMarkerUnreadable {
			return "", 0, mgmtenv.Refuse(code, "%s", refusal.Reason)
		}

		return msg, exit, err
	})
}

// gateMarker is the console's gate marker.
func (x *stratosRun) gateMarker() string { return filepath.Join(x.dir, "gate-passed") }

// url is the console's address for its users, on the system domain,
// which HAProxy's certificate covers and UAA sends a signed-in user back
// to.
func (x *stratosRun) url() string { return "https://" + x.system + "/" }

// names are the names the console answers on: its name on the system
// domain, and the route the addon pushes it to, once each.
func (x *stratosRun) names() []string {
	if x.host == x.system {
		return []string{x.system}
	}

	return []string{x.system, x.host}
}

// renderStratos reads the CF env and checks that the console's name in the
// bloc's vault is the route the addon pushes it to, since UAA sends a
// signed-in user back to that name.
func (x *stratosRun) renderStratos(ctx context.Context) (string, int, error) {
	_, _, err := x.render(ctx)
	if err != nil {
		return "", 0, err
	}

	x.host = stratosHostLabel + "." + x.cf.AppsDomain
	x.system = stratosHostLabel + "." + x.cf.SystemDomain
	x.dir = filepath.Join(x.d.stateHome, stratosState, x.rendered.Env)

	fqdns := path.Join(vault.SecretPrefix, vault.ConfigPrefix, x.in.Bloc, vault.OCFEnvType, "fqdns")

	m, err := x.in.Vault.GetAll(fqdns)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeStratosConfigMissing, "the bloc's vault has no fqdns at %s; ocfp vault populate writes them", fqdns)
	}

	named, _ := m["stratos"].(string)

	switch strings.TrimSpace(named) {
	case "":
		return "", 0, mgmtenv.Refuse(blocenv.CodeStratosConfigMissing, "the bloc's vault has no stratos at %s; ocfp vault populate writes it", fqdns)
	case x.host:
	default:
		return "", 0, mgmtenv.Refuse(blocenv.CodeStratosConfigMissing, "the stratos name at %s is %s, but the addon pushes the console to %s, so UAA would send a signed-in user to a name with no route", fqdns, strings.TrimSpace(named), x.host)
	}

	return fmt.Sprintf("the console deploys to %s and %s in %s/%s of %s", x.system, x.host, stratosOrg, stratosSpace, x.rendered.Deployment), 0, nil
}

// preflightStratos claims the CF env, refuses a console this verb already
// deployed and checked that still answers, and checks what the deploy
// needs: CF and Blacksmith past their gates, the console's UAA client in
// CF's exodus, a migrated vault, the host's tools, and the console's and
// the CF API's names on the system domain resolving to where the CF API
// answers.
func (x *stratosRun) preflightStratos(ctx context.Context) (string, int, error) {
	err := x.claimEnv(ctx)
	if err != nil {
		return "", 0, err
	}

	passed, err := fileExists(x.gateMarker())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if passed && x.answers(ctx) == nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeStratosExists, "%s already deployed and checked the console, and it still answers at %s", verbStratosDeploy, x.host)
	}

	err = os.Remove(x.gateMarker())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", 0, stepFailed(fmt.Errorf("remove the console's gate marker: %w", err))
	}

	for _, check := range []func() error{x.checkCF, x.checkBroker, x.checkVault, x.checkTools} {
		err = check()
		if err != nil {
			return "", 0, err
		}
	}

	api, err := x.checkNames(ctx)
	if err != nil {
		return "", 0, err
	}

	return "CF and Blacksmith passed their gates, CF's exodus holds the console's UAA client, the bloc's vault has migrated, the host has the cf CLI and the addon's tools, " +
		"the CF API answers through HAProxy at " + api + ", and its name and " + x.system + " resolve from this host", 0, nil
}

// claimEnv takes the CF env's lock, which the CF verbs share, refuses
// while genesis acts on the env, and refuses an OCF director that does not
// answer.
func (x *stratosRun) claimEnv(ctx context.Context) error {
	err := os.MkdirAll(x.state, 0o700)
	if err == nil {
		err = os.MkdirAll(x.dir, 0o700)
	}

	if err != nil {
		return stepFailed(fmt.Errorf("make the state directories of %s: %w", x.rendered.Env, err))
	}

	unlock, err := lockEnvState(ctx, x.state)
	if errors.Is(err, errEnvLockHeld) {
		// The lock says nothing of its holder.
		return mgmtenv.Refuse(blocenv.CodeStratosEnvBusy, "another job on this host holds the lock of %s, and this run can't tell which job", x.rendered.Env)
	}

	if err != nil {
		return err
	}

	x.unlock = unlock

	procs, err := x.d.procs()
	if err != nil {
		return stepFailed(fmt.Errorf("list the host's processes: %w", err))
	}

	for _, p := range procs {
		if p.pid != x.d.self && actsOnEnv(p, x.rendered.Env, x.repo) && (x.d.aside == nil || !x.d.aside(p.pid)) {
			return mgmtenv.Refuse(blocenv.CodeStratosEnvBusy, "genesis is running for %s as process %d, so this run leaves the env alone", x.rendered.Env, p.pid)
		}
	}

	if !x.d.probe(ctx, net.JoinHostPort(x.rendered.DirectorIP, mgmtDirectorPort)) {
		return mgmtenv.Refuse(blocenv.CodeStratosPreflightFailed, "the OCF director of the bloc does not answer on port %s, and the console's database deploys through it", mgmtDirectorPort)
	}

	return nil
}

// checkCF refuses a CF that has not passed cf.create's gate, or whose
// exodus lacks the console's UAA client, which the stratos-integration
// feature adds.
func (x *stratosRun) checkCF() error {
	gated, err := fileExists(filepath.Join(x.state, "gate-passed"))
	if err != nil {
		return stepFailed(err)
	}

	if !gated {
		return mgmtenv.Refuse(blocenv.CodeStratosCFNotReady, "CF has not passed %s's gate on this bloc", verbCFCreate)
	}

	exodus := path.Join(vault.SecretPrefix, "exodus", x.rendered.Env, "cf")

	m, err := x.in.Vault.GetAll(exodus)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeStratosCFNotReady, "CF's exodus at %s cannot be read from the bloc's vault", exodus)
	}

	for _, k := range []string{"stratos_client", "stratos_secret"} {
		if s, _ := m[k].(string); s == "" {
			return mgmtenv.Refuse(blocenv.CodeStratosCFNotReady, "CF's exodus has no %s, so CF was deployed without the stratos-integration feature; %s deploys it with the feature", k, verbCFUpdate)
		}
	}

	return nil
}

// checkBroker refuses a Blacksmith that has not passed its service step.
func (x *stratosRun) checkBroker() error {
	marker := filepath.Join(x.d.stateHome, servicesState, x.rendered.Env, "blacksmith.passed")

	ok, err := fileExists(marker)
	if err != nil {
		return stepFailed(err)
	}

	if !ok {
		return mgmtenv.Refuse(blocenv.CodeStratosBrokerNotReady, "Blacksmith has not passed its step of %s, and the console's database comes from its marketplace", verbServicesOCFCreate)
	}

	return nil
}

// checkNames refuses unless the CF API's name and the console's name on
// the system domain resolve from this host, where operators reach the
// console, and the CF API answers under its name at HAProxy's static. The
// console's container reaches CF there through the bloc's bosh-dns
// aliases, wherever this host resolves the name: after Ingress it is the
// bastion's tailnet address, which forwards to HAProxy only what arrives
// over the tailnet. It returns HAProxy's static.
func (x *stratosRun) checkNames(ctx context.Context) (string, error) {
	api := "api." + x.cf.SystemDomain

	for _, name := range []string{api, x.system} {
		got, err := x.s.lookup(ctx, name)
		if err != nil || len(got) == 0 {
			return "", mgmtenv.Refuse(blocenv.CodeStratosIngressNotReady, "%s does not resolve from this host, where operators reach the console; the bloc's DNS must name the system domain", name)
		}
	}

	at := x.cf.HAProxyIP

	status, body, err := fetch(ctx, pinnedClient(x.c.dial, at), "https://"+api+"/", cfOutputMax)
	if err != nil || status != http.StatusOK || !strings.Contains(body, `"links"`) {
		why := fmt.Sprintf("it answered %d with no CF API info", status)
		if err != nil {
			why = quote(err.Error())
		}

		return "", mgmtenv.Refuse(blocenv.CodeStratosIngressNotReady, "the CF API does not answer as %s through HAProxy's static, where the console reaches it: %s",
			api, why)
	}

	return at, nil
}

// checkVault refuses a bloc whose vault has not migrated, since the deploy
// writes the console's database connection to it.
func (x *stratosRun) checkVault() error {
	migrated, err := x.c.migrated(x.in.Bloc)
	if err != nil {
		return vaultRefusal(err, stepFailed(err))
	}

	if !migrated {
		return mgmtenv.Refuse(blocenv.CodeStratosPreflightFailed, "the bloc %s has no vault-migrated marker, and the deploy writes the console's database connection to its vault", x.in.Bloc)
	}

	return nil
}

// checkTools refuses a host without the cf CLI or the tools the addon runs.
func (x *stratosRun) checkTools() error {
	var missing []string

	for _, tool := range []string{"cf", "jq", "spruce", "unzip"} {
		_, err := x.d.genesis.lookPath(tool)
		if err != nil {
			missing = append(missing, tool)
		}
	}

	if len(missing) > 0 {
		return mgmtenv.Refuse(blocenv.CodeStratosPreflightFailed, "this host's PATH lacks %s, which the deploy runs", strings.Join(missing, ", "))
	}

	return nil
}

// deployStratos signs in to CF, makes the console's space, its database
// and the security group that reaches it, writes the database connection
// to the bloc's vault, fetches the release, and runs the addon.
func (x *stratosRun) deployStratos(ctx context.Context) (string, int, error) {
	_, _, err := x.login(ctx)
	if err != nil {
		return "", 0, err
	}

	for _, args := range [][]string{
		{"create-space", stratosSpace, "-o", stratosOrg},
		{"target", "-o", stratosOrg, "-s", stratosSpace},
	} {
		err = x.cfStep(ctx, args...)
		if err != nil {
			return "", 0, err
		}
	}

	x.space, err = x.guidOf(ctx, "space", stratosSpace)
	if err != nil {
		return "", 0, err
	}

	err = x.bindDBGroup(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.bindCFGroup(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.makeDB(ctx)
	if err != nil {
		return "", 0, err
	}

	zip, err := x.fetchRelease(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.runAddon(ctx, zip)
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("the addon pushed Stratos %s to %s/%s with its database %s from Blacksmith", stratosVersion, stratosOrg, stratosSpace, stratosDB), 0, nil
}

// cfStep runs one cf command of the deploy, and refuses when it fails.
func (x *stratosRun) cfStep(ctx context.Context, args ...string) error {
	code, err := x.cfCmd(ctx, stratosStepDeploy, nil, args...)
	if err != nil {
		return err
	}

	if code != 0 {
		return mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "cf %s exited %d; the job's log holds its output", args[0], code)
	}

	return nil
}

// stratosStepCode is the code a step's failed cf command refuses with.
func stratosStepCode(step string) string {
	if step == stratosStepGate {
		return blocenv.CodeStratosGateFailed
	}

	return blocenv.CodeStratosDeployFailed
}

// cfRead runs one cf command for step whose output the job reads itself
// and never logs.
func (x *stratosRun) cfRead(ctx context.Context, step string, args ...string) ([]byte, error) {
	var buf boundedBuffer

	code, err := x.cfCmd(ctx, step, &buf, args...)
	if err != nil {
		return nil, err
	}

	if code != 0 {
		return nil, mgmtenv.Refuse(stratosStepCode(step), "cf %s exited %d; the job's log holds its output", args[0], code)
	}

	if buf.over {
		return nil, mgmtenv.Refuse(stratosStepCode(step), "the output of cf %s is larger than the job reads", args[0])
	}

	return buf.Bytes(), nil
}

// guidOf is the GUID of the named object of kind, from `cf <kind> <name>
// --guid`.
func (x *stratosRun) guidOf(ctx context.Context, kind, name string) (string, error) {
	out, err := x.cfRead(ctx, stratosStepDeploy, kind, name, "--guid")
	if err != nil {
		return "", err
	}

	guid := strings.TrimSpace(string(out))
	if guid == "" || strings.ContainsAny(guid, " \n") {
		return "", mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "cf %s %s --guid printed no GUID", kind, name)
	}

	return guid, nil
}

// bindDBGroup lets the console's space reach the database port of the
// subnet Blacksmith's forges deploy to, through a running security group.
func (x *stratosRun) bindDBGroup(ctx context.Context) error {
	p := path.Join(vault.SecretPrefix, vault.ConfigPrefix, x.in.Bloc, vault.OCFEnvType, "net", "subnets", stratosDBSubnet)

	m, err := x.in.Vault.GetAll(p)

	cidr, _ := m["cidr"].(string)
	if err != nil || cidr == "" {
		return mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the bloc's vault has no cidr at %s, which the console's security group opens", p)
	}

	_, _, err = net.ParseCIDR(cidr)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the cidr at %s is not a network", p)
	}

	return x.applyGroup(ctx, stratosDBGroup, map[string]string{
		"protocol": "tcp", "destination": cidr, "ports": stratosDBPort,
		"description": "the Stratos console's database from Blacksmith",
	}, "running")
}

// bindCFGroup lets the console's space reach CF's API, its UAA, and app
// SSH at HAProxy's static, through a running and a staging security group.
// The container resolves the system domain to HAProxy through the bloc's
// bosh-dns aliases, while the addon opens egress to where the bastion
// resolves it, which after Ingress is the bastion's tailnet address, and it
// may find no app SSH endpoint at all. This group does not depend on
// either.
func (x *stratosRun) bindCFGroup(ctx context.Context) error {
	return x.applyGroup(ctx, stratosCFGroup, map[string]string{
		"protocol": "tcp", "destination": x.cf.HAProxyIP, "ports": stratosCFPorts,
		"description": "the Stratos console's CF API, UAA, and app SSH through HAProxy",
	}, "running", "staging")
}

// applyGroup creates the security group name with the one rule, or updates
// it when CF has it, and binds it to the console's space for each of the
// lifecycles.
func (x *stratosRun) applyGroup(ctx context.Context, name string, rule map[string]string, lifecycles ...string) error {
	rules, err := json.Marshal([]map[string]string{rule})
	if err != nil {
		return stepFailed(fmt.Errorf("write the console's security group rules: %w", err))
	}

	file := filepath.Join(x.dir, name+".json")

	err = os.WriteFile(file, rules, 0o600)
	if err != nil {
		return stepFailed(fmt.Errorf("write the console's security group rules: %w", err))
	}

	verb := "update-security-group"

	code, err := x.cfCmd(ctx, stratosStepDeploy, io.Discard, "security-group", name)
	if err != nil {
		return err
	}

	if code != 0 {
		verb = "create-security-group"
	}

	steps := [][]string{{verb, name, file}}
	for _, l := range lifecycles {
		steps = append(steps, []string{"bind-security-group", name, stratosOrg, "--space", stratosSpace, "--lifecycle", l})
	}

	for _, args := range steps {
		err = x.cfStep(ctx, args...)
		if err != nil {
			return err
		}
	}

	return nil
}

// makeDB makes the console's database, or reuses one an earlier run made,
// and a key to it, and writes the key's connection to where the addon
// reads it. It never logs a value of the key.
func (x *stratosRun) makeDB(ctx context.Context) error {
	err := x.ensureDB(ctx)
	if err != nil {
		return err
	}

	instance, err := x.guidOf(ctx, "service", stratosDB)
	if err != nil {
		return err
	}

	err = x.cfStep(ctx, "create-service-key", stratosDB, stratosDBKey, "--wait")
	if err != nil {
		return err
	}

	creds, err := x.keyCredentials(ctx, instance)
	if err != nil {
		return err
	}

	conn := map[string]any{"scheme": "postgres"}

	for to, from := range map[string]string{"hostname": "hostname", "port": "port", "username": "username", "password": "password", "database": "db_name"} {
		v := credString(creds[from])
		if v == "" {
			return mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the key %s of %s has no %s", stratosDBKey, stratosDB, from)
		}

		conn[to] = v
	}

	migrated, err := x.c.migrated(x.in.Bloc)
	if err != nil {
		return vaultRefusal(err, stepFailed(err))
	}

	if !migrated {
		return mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the bloc %s has no vault-migrated marker, so the database connection would not land in the bloc's vault", x.in.Bloc)
	}

	p := blocenv.StratosDBPath(x.rendered.Env)

	err = x.s.writeVault(x.in.Bloc, p, conn)
	if err != nil {
		return vaultRefusal(err, mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the console's database connection could not be written to %s of the bloc's vault", p))
	}

	return x.j.Log("stdout", fmt.Sprintf("wrote %s of the key %s to %s", strings.Join(stratosDBKeys, ", "), stratosDBKey, p))
}

// stratosDBOp is the last operation CF reports on the console's database.
type stratosDBOp struct {
	Type  string `json:"type"`
	State string `json:"state"`
}

// ensureDB leaves the console's space with a database whose create
// succeeded, so a rerun after a create that failed is safe. With none, it
// creates one. One whose create failed it deletes, waits for the delete,
// and creates again. One with an operation in progress it waits for, and
// then acts on what that operation left. One whose last operation
// succeeded it reuses. It says in the job's output which it found, and
// refuses one whose last update or delete failed, which it cannot tell is
// safe to reuse or to delete.
func (x *stratosRun) ensureDB(ctx context.Context) error {
	waited := ""
	deleted := false

	for try := 1; ; try++ {
		op, exists, err := x.dbOp(ctx)
		if err != nil {
			return err
		}

		switch {
		case !exists:
			err = x.j.Log("stdout", "the console's database "+stratosDB+" does not exist yet, so the job creates it")
			if err != nil {
				return err
			}

			return x.cfStep(ctx, "create-service", stratosDBService, stratosDBPlan, stratosDB, "--wait")

		case op.State == "initial" || op.State == "in progress":
			err = x.waitDB(ctx, op, try, &waited)
			if err != nil {
				return err
			}

		case op.Type == "create" && op.State == "failed" && !deleted:
			deleted = true

			err = x.deleteDB(ctx)
			if err != nil {
				return err
			}

		case op.State == "succeeded" || op.State == "":
			return x.reuseDB(op)

		default:
			return mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the console's database %s exists, and its last %s %s, which the job does not repair; clear it with cf, then rerun the job", stratosDB, op.Type, op.State)
		}
	}
}

// waitDB waits one pause for op, which is in progress on the console's
// database, the try'th time the deploy has read it. It says in the job's
// output that it waits the first time it finds an operation of op's type,
// which waited holds, and refuses once the deploy has read it as often as
// it may.
func (x *stratosRun) waitDB(ctx context.Context, op stratosDBOp, try int, waited *string) error {
	if try >= x.s.dbTries {
		return mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the console's database %s still has a %s in progress after %d reads, %s apart; rerun the job once it finishes", stratosDB, op.Type, try, x.s.dbPause)
	}

	if *waited != op.Type {
		*waited = op.Type

		err := x.j.Log("stdout", fmt.Sprintf("the console's database %s has a %s in progress, so the job waits for it to finish", stratosDB, op.Type))
		if err != nil {
			return err
		}
	}

	select {
	case <-ctx.Done():
		return fmt.Errorf("wait for the %s of %s: %w", op.Type, stratosDB, ctx.Err())
	case <-time.After(x.s.dbPause):
		return nil
	}
}

// deleteDB deletes the console's database, whose create failed, and waits
// for the delete, so the deploy can create it again.
func (x *stratosRun) deleteDB(ctx context.Context) error {
	err := x.j.Log("stdout", "the console's database "+stratosDB+" exists, but its create failed, so the job deletes it, waits for the delete, and creates it again")
	if err != nil {
		return err
	}

	return x.cfStep(ctx, "delete-service", stratosDB, "-f", "--wait")
}

// reuseDB says in the job's output that the deploy reuses the console's
// database, whose last operation op succeeded.
func (x *stratosRun) reuseDB(op stratosDBOp) error {
	what := "its last " + op.Type + " succeeded"
	if op.Type == "" {
		what = "CF reports no operation on it"
	}

	return x.j.Log("stdout", "the console's database "+stratosDB+" exists, and "+what+", so the job reuses it")
}

// dbOp reads the console's database from the CF API, and says whether it
// exists and, when it does, its last operation.
func (x *stratosRun) dbOp(ctx context.Context) (stratosDBOp, bool, error) {
	out, err := x.cfRead(ctx, stratosStepDeploy, "curl", "/v3/service_instances?names="+stratosDB+"&space_guids="+x.space)
	if err != nil {
		return stratosDBOp{}, false, err
	}

	var list struct {
		Resources []struct {
			LastOperation *stratosDBOp `json:"last_operation"`
		} `json:"resources"`
	}

	if json.Unmarshal(out, &list) != nil || len(list.Resources) > 1 {
		return stratosDBOp{}, false, mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the CF API's list of service instances named %s in the console's space cannot be read", stratosDB)
	}

	if len(list.Resources) == 0 {
		return stratosDBOp{}, false, nil
	}

	if list.Resources[0].LastOperation == nil {
		return stratosDBOp{}, true, nil
	}

	return *list.Resources[0].LastOperation, true, nil
}

// keyCredentials reads the credentials of the console's database key
// through the CF API.
func (x *stratosRun) keyCredentials(ctx context.Context, instance string) (map[string]any, error) {
	out, err := x.cfRead(ctx, stratosStepDeploy, "curl", "/v3/service_credential_bindings?type=key&names="+stratosDBKey+"&service_instance_guids="+instance)
	if err != nil {
		return nil, err
	}

	var list struct {
		Resources []struct {
			GUID string `json:"guid"`
		} `json:"resources"`
	}

	if json.Unmarshal(out, &list) != nil || len(list.Resources) != 1 || list.Resources[0].GUID == "" {
		return nil, mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the CF API lists no single key %s of %s", stratosDBKey, stratosDB)
	}

	out, err = x.cfRead(ctx, stratosStepDeploy, "curl", "/v3/service_credential_bindings/"+list.Resources[0].GUID+"/details")
	if err != nil {
		return nil, err
	}

	var details struct {
		Credentials map[string]any `json:"credentials"`
	}

	if json.Unmarshal(out, &details) != nil || len(details.Credentials) == 0 {
		return nil, mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the CF API gave no credentials for the key %s of %s", stratosDBKey, stratosDB)
	}

	return details.Credentials, nil
}

// credString is a credential that JSON holds as a string or a number.
func credString(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return fmt.Sprintf("%.0f", t)
	}

	return ""
}

// fetchRelease returns the Stratos release in the console's state
// directory, which it downloads when it is missing or does not match its
// digest.
func (x *stratosRun) fetchRelease(ctx context.Context) (string, error) {
	zip := filepath.Join(x.dir, stratosZipName)

	if sum, err := fileSHA256(zip); err == nil && sum == x.s.zipSHA256 {
		return zip, x.j.Log("stdout", "Stratos "+stratosVersion+" is already on this host and matches its digest")
	}

	err := x.j.Log("stdout", "downloading Stratos "+stratosVersion+" from "+x.s.zipURL)
	if err != nil {
		return "", err
	}

	tmp, err := os.CreateTemp(x.dir, stratosZipName+".*")
	if err != nil {
		return "", stepFailed(fmt.Errorf("make a file for the Stratos release: %w", err))
	}

	defer func() { _ = os.Remove(tmp.Name()) }()

	h := sha256.New()
	w := &cappedWriter{w: io.MultiWriter(tmp, h), room: stratosZipMax}

	err = x.s.download(ctx, x.s.zipURL, w)
	closeErr := tmp.Close()

	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("download the Stratos release: %w", ctx.Err())
	case err != nil:
		return "", mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the Stratos release could not be downloaded from %s: %s", x.s.zipURL, quote(err.Error()))
	case closeErr != nil:
		return "", stepFailed(fmt.Errorf("write the Stratos release: %w", closeErr))
	}

	if sum := hex.EncodeToString(h.Sum(nil)); sum != x.s.zipSHA256 {
		return "", mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "the Stratos release from %s has the SHA-256 %s, not the published %s", x.s.zipURL, sum, x.s.zipSHA256)
	}

	err = os.Rename(tmp.Name(), zip)
	if err != nil {
		return "", stepFailed(fmt.Errorf("keep the Stratos release: %w", err))
	}

	return zip, nil
}

// fileSHA256 is the hex SHA-256 of the file at p.
func fileSHA256(p string) (string, error) {
	f, err := os.Open(p) //nolint:gosec // the release under the console's own state directory
	if err != nil {
		return "", fmt.Errorf("open %s: %w", p, err)
	}

	defer func() { _ = f.Close() }()

	h := sha256.New()

	_, err = io.Copy(h, f)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", p, err)
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// cappedWriter fails a write past room bytes.
type cappedWriter struct {
	w    io.Writer
	room int64
}

var errTooLarge = errors.New("the download is larger than the job takes")

func (c *cappedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > c.room {
		return 0, errTooLarge
	}

	c.room -= int64(len(p))

	n, err := c.w.Write(p)
	if err != nil {
		return n, fmt.Errorf("write: %w", err)
	}

	return n, nil
}

// runAddon runs the cf kit's Stratos addon with the release, through the
// run's edge and in its CF_HOME. It pushes again over a console that is
// already there, since this verb only deploys one it has not checked.
// None of its output from the console's info onward reaches the job's
// log.
func (x *stratosRun) runAddon(ctx context.Context, zip string) error {
	out := &withholdingLog{j: x.j, note: stratosWithheld(blocenv.StratosDBPath(x.rendered.Env))}

	x.d.genesis.environ = x.addonEnv()
	code, err := x.runGenesisTo(ctx, stratosStepDeploy, out.stream("stdout"), out.stream("stderr"),
		"do", "stratos", "deploy", "--force", "--version", stratosVersion, "--file", zip)
	x.d.genesis.environ = x.environ

	logErr := out.close()

	switch {
	case err != nil:
		return err
	case logErr != nil:
		return logErr
	case code != 0:
		return mgmtenv.Refuse(blocenv.CodeStratosDeployFailed, "genesis do stratos deploy exited %d for %s; the job's log holds its output up to the console's info", code, x.rendered.Env)
	}

	return nil
}

// verifyStratos checks that the console answers through HAProxy on each
// of its names, and that its backend runs this verb's release on a
// migrated database.
func (x *stratosRun) verifyStratos(ctx context.Context) (string, int, error) {
	err := x.retry(ctx, func() error { return x.answers(ctx) })
	if errors.Is(err, ErrCanceled) || ctx.Err() != nil {
		return "", 0, err
	}

	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeStratosVerifyFailed, "the console at %s did not answer through HAProxy: %s", x.url(), quote(err.Error()))
	}

	return fmt.Sprintf("the console answers at %s and %s through HAProxy at %s, and its backend runs Stratos %s on a migrated database",
		x.url(), "https://"+x.host+"/", x.cf.HAProxyIP, stratosVersion), 0, nil
}

// answers checks that the console's page answers 200 through HAProxy on
// each of its names, and that its backend reports this verb's release and
// a database schema. A console whose backend cannot reach CF or its
// database exits, while the router may still serve a page for it.
func (x *stratosRun) answers(ctx context.Context) error {
	c := pinnedClient(x.c.dial, x.cf.HAProxyIP)

	for _, name := range x.names() {
		status, _, err := fetch(ctx, c, "https://"+name+"/", cfOutputMax)
		if err != nil {
			return err
		}

		if status != http.StatusOK {
			return fmt.Errorf("https://%s/ answered %d", name, status)
		}
	}

	status, body, err := fetch(ctx, c, "https://"+x.system+"/pp/v1/version", cfOutputMax)
	if err != nil {
		return err
	}

	if status != http.StatusOK {
		return fmt.Errorf("its backend's version answered %d", status)
	}

	var v struct {
		Proxy    string `json:"proxy_version"`
		Database int64  `json:"database_version"`
	}

	_ = json.Unmarshal([]byte(body), &v)

	switch {
	case v.Proxy == "":
		return errors.New("its backend reports no release")
	case !strings.Contains(v.Proxy, stratosVersion):
		return fmt.Errorf("its backend reports the release %s, not %s", v.Proxy, stratosVersion)
	case v.Database <= 0:
		return errors.New("its backend reports no database schema")
	}

	return nil
}

// gateStratos checks that CF reports the console's app started with every
// instance running, and writes the gate marker.
func (x *stratosRun) gateStratos(ctx context.Context) (string, int, error) {
	out, err := x.cfRead(ctx, stratosStepGate, "curl", "/v3/apps?names="+stratosApp+"&space_guids="+x.space)
	if err != nil {
		return "", 0, err
	}

	var apps struct {
		Resources []struct {
			GUID  string `json:"guid"`
			State string `json:"state"`
		} `json:"resources"`
	}

	if json.Unmarshal(out, &apps) != nil || len(apps.Resources) != 1 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeStratosGateFailed, "CF lists no single app %s in %s/%s", stratosApp, stratosOrg, stratosSpace)
	}

	if apps.Resources[0].State != "STARTED" {
		return "", 0, mgmtenv.Refuse(blocenv.CodeStratosGateFailed, "CF reports the app %s as %s", stratosApp, apps.Resources[0].State)
	}

	out, err = x.cfRead(ctx, stratosStepGate, "curl", "/v3/apps/"+apps.Resources[0].GUID+"/processes/web/stats")
	if err != nil {
		return "", 0, err
	}

	var stats struct {
		Resources []struct {
			State string `json:"state"`
		} `json:"resources"`
	}

	if json.Unmarshal(out, &stats) != nil || len(stats.Resources) == 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeStratosGateFailed, "CF reports no instances of the app %s", stratosApp)
	}

	for i, r := range stats.Resources {
		if r.State != "RUNNING" {
			return "", 0, mgmtenv.Refuse(blocenv.CodeStratosGateFailed, "instance %d of the app %s is %s", i, stratosApp, r.State)
		}
	}

	err = os.WriteFile(x.gateMarker(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("write the console's gate marker: %w", err))
	}

	err = x.j.Emit(progress.Event{Kind: progress.EventStepProgress, Step: stratosStepGate, Message: "stratos_url=" + x.url()})
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("CF runs %d of %d instances of the console's app, and the console passed its gate", len(stats.Resources), len(stats.Resources)), 0, nil
}

// withholdingLog sends each line of the addon's output to the job's log
// until the console's info starts, and then one fixed line in place of
// all the rest, on every stream.
type withholdingLog struct {
	j Job

	mu  sync.Mutex
	err error

	// note is the line logged in place of the console's info, and cut is
	// set once that info has started.
	note string
	cut  bool

	streams []*withholdingStream
}

// withholdingStream is one stream of a withholdingLog.
type withholdingStream struct {
	log  *withholdingLog
	name string
	buf  bytes.Buffer
	mask secretMask
}

func (l *withholdingLog) stream(name string) *withholdingStream {
	s := &withholdingStream{log: l, name: name}

	l.mu.Lock()
	l.streams = append(l.streams, s)
	l.mu.Unlock()

	return s
}

func (s *withholdingStream) Write(p []byte) (int, error) {
	s.log.mu.Lock()
	defer s.log.mu.Unlock()

	s.buf.Write(p)

	for {
		line, err := s.buf.ReadString('\n')
		if err != nil {
			// A partial line waits for the rest of it.
			s.buf.Reset()
			s.buf.WriteString(line)

			break
		}

		s.log.line(s, strings.TrimRight(line, "\r\n"))
	}

	return len(p), nil
}

// line logs one line, unless the console's info has started. The line
// that starts it is logged when it reports the push, and is followed by
// the one fixed line. A line keeps no value of a failed secret check, and
// no credential of a cf command that it writes out. The log mutex is held.
func (l *withholdingLog) line(s *withholdingStream, line string) {
	if l.err != nil || l.cut {
		return
	}

	line, kept := s.mask.line(line)
	if !kept {
		return
	}

	stream := s.name
	line = withholdCommandCredentials(line)

	for i, start := range stratosInfoStarts {
		if !strings.Contains(line, start) {
			continue
		}

		l.cut = true

		if i == 0 {
			l.err = l.j.Log(stream, line)
		}

		if l.err == nil {
			l.err = l.j.Log(stream, l.note)
		}

		return
	}

	l.err = l.j.Log(stream, line)
}

// close logs what is left of each stream and returns the first error of
// the log.
func (l *withholdingLog) close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, s := range l.streams {
		if s.buf.Len() > 0 {
			l.line(s, s.buf.String())
			s.buf.Reset()
		}
	}

	return l.err
}

// hostStratosDeploy is the verb as it runs on the bastion.
func hostStratosDeploy() stratosDeploy {
	return stratosDeploy{
		cfDeploy:   hostCFDeploy(),
		download:   hostDownload,
		writeVault: hostWriteVault,
		zipURL:     stratosZipURL,
		zipSHA256:  stratosZipSHA256,
		lookup:     net.DefaultResolver.LookupHost,
		dbTries:    stratosDBTries,
		dbPause:    stratosDBPause,
	}
}

// hostDownload writes the body at url to w, through the host's proxy if
// its environment names one.
func hostDownload(ctx context.Context, url string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("build a request for %s: %w", url, err)
	}

	client := &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: cfDialTimeout}).DialContext,
		TLSHandshakeTimeout:   cfDialTimeout,
		ResponseHeaderTimeout: cfCheckTimeout,
	}}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("get %s: %w", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("get %s: it answered %d", url, resp.StatusCode)
	}

	_, err = io.Copy(w, resp.Body)
	if err != nil {
		return fmt.Errorf("read %s: %w", url, err)
	}

	return nil
}

// hostWriteVault merges data into the record at p of the bloc's vault.
func hostWriteVault(bloc, p string, data map[string]any) error {
	c, err := vault.NewClientForBloc(bloc)
	if err != nil {
		return fmt.Errorf("reach the vault of %s: %w", bloc, err)
	}

	err = vault.NewSafe(c).SetMultiple(p, data)
	if err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}

	return nil
}
