package jobexec

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// cfSmokeApp is the static app the smoke test pushes, and cfSmokeMarker
// what its page must say.
//
//go:embed cfsmokeapp
var cfSmokeApp embed.FS

const cfSmokeMarker = "ocfp-cf-smoke-ok"

// The smoke test's names. The org takes a random suffix, so two runs never
// share it.
const (
	cfSmokeOrgPrefix = "ocfp-smoke-"
	cfSmokeSpace     = "smoke"
	cfSmokeAppName   = "ocfp-smoke"
)

// cfOutputMax bounds what the job reads from one cf command or one HTTP
// check.
const cfOutputMax = 1 << 20

// cfEnvDrop are the variables a CF child must not inherit. The edge and the
// run's CF_HOME replace all but CF_TRACE, which would write cf's requests
// and answers into the output that the run reads and logs.
var cfEnvDrop = []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "CF_HOME", "CF_TRACE"}

// openEdge gives the run its CF_HOME and its edge.
func (x *cfRun) openEdge() error {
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

	e, err := startCFEdge(x.c.dial, x.cf.HAProxyIP, x.cf.SystemDomain)
	if err != nil {
		return stepFailed(err)
	}

	x.edge = e

	return nil
}

// cfChildEnv is environ with the edge as the HTTPS proxy and home as the
// CF_HOME.
func cfChildEnv(environ []string, proxy, home string) []string {
	out := make([]string, 0, len(environ)+3)

	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(cfEnvDrop, name) {
			out = append(out, kv)
		}
	}

	return append(out, "HTTPS_PROXY="+proxy, "https_proxy="+proxy, "CF_HOME="+home)
}

// edgePrivateNets are the private ranges that a genesis addon run through
// the edge reaches directly, with the edge kept for CF's names alone. The
// directors, the vault, and the broker all sit in them.
var edgePrivateNets = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8", "localhost"} //nolint:gochecknoglobals // fixed ranges

// cfAddonEnv is environ with the edge as the HTTPS proxy and home as the
// CF_HOME, for a genesis addon that runs cf, with the hosts in direct and
// the private ranges kept off the proxy. Genesis checks the bloc's vault
// before any addon runs, and an addon may reach a director or a broker,
// while the edge forwards CF's names alone and refuses anything else.
func cfAddonEnv(environ []string, proxy, home string, direct []string) []string {
	kept := make([]string, 0, len(direct)+len(edgePrivateNets))

	for _, d := range slices.Concat(direct, edgePrivateNets) {
		if d != "" && !slices.Contains(kept, d) {
			kept = append(kept, d)
		}
	}

	none := strings.Join(kept, ",")

	return append(cfChildEnv(environ, proxy, home), "NO_PROXY="+none, "no_proxy="+none)
}

// addrHost is the host of the address addr, or "" when addr names none.
func addrHost(addr string) string {
	u, err := url.Parse(addr)
	if err != nil {
		return ""
	}

	return u.Hostname()
}

// addonEnv is the environment of a genesis addon that the run sends
// through its edge. It keeps off the proxy the vault that Genesis uses for
// the cf repository, and the one that holds the bloc's secrets, which the
// preflight requires to be the same.
func (x *cfRun) addonEnv() []string {
	var direct []string

	used, _, err := x.repoVault()
	if err == nil {
		direct = append(direct, addrHost(used))
	}

	addr, err := x.c.vaultAddr(x.in.Bloc)
	if err == nil {
		direct = append(direct, addrHost(addr))
	}

	return cfAddonEnv(x.environ, x.edge.URL(), x.home, direct)
}

// cfAPI is the URL of the CF API, and cfUAA of UAA.
func (x *cfRun) cfAPI() string { return "https://api." + x.cf.SystemDomain }
func (x *cfRun) cfUAA() string { return "https://uaa." + x.cf.SystemDomain }

// login logs the run's CF_HOME in to CF as its admin through the kit's
// login addon, which reads the admin password from the env's exodus data,
// and checks with cf target that the login took.
func (x *cfRun) login(ctx context.Context) (string, int, error) {
	err := x.openEdge()
	if err != nil {
		return "", 0, err
	}

	// Only the login addon runs cf through Genesis, so only it gets the
	// edge; the bosh commands of later steps reach the director as before.
	x.d.genesis.environ = x.addonEnv()
	code, err := x.runGenesis(ctx, cfStepLogin, nil, "do", "login", "-y")
	x.d.genesis.environ = x.environ

	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeCFLoginFailed, "genesis do login exited %d for %s; the job's log holds its output", code, x.rendered.Env)
	}

	// The addon goes on when cf auth fails, so its exit says nothing about
	// the login.
	code, err = x.cfCmd(ctx, cfStepLogin, nil, "target")
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeCFLoginFailed, "the login addon finished, but cf target finds no login to %s", x.cfAPI())
	}

	return "logged in to " + x.cfAPI() + " as the CF admin through HAProxy at " + x.cf.HAProxyIP, 0, nil
}

// cfCmd runs one cf command for step in the run's CF_HOME, through its
// edge. Its output goes to the job's log, or its standard output to stdout
// when stdout is not nil. A cancel interrupts it.
func (x *cfRun) cfCmd(ctx context.Context, step string, stdout io.Writer, args ...string) (int, error) {
	err := x.j.Checkpoint()
	if err != nil {
		return 0, err
	}

	return x.cfRunUntil(ctx, step, stdout, x.j.Done(), args...)
}

// cfRunUntil runs one cf command, which an interrupt stops once stop is
// closed or ctx ends.
func (x *cfRun) cfRunUntil(ctx context.Context, step string, stdout io.Writer, stop <-chan struct{}, args ...string) (int, error) {
	path, err := x.d.genesis.lookPath("cf")
	if err != nil {
		return 1, x.j.Log("stderr", "the cf CLI is not on this host's PATH: "+quote(err.Error()))
	}

	if x.edge == nil {
		return 0, stepFailed(errors.New("the run has no edge to reach CF through"))
	}

	err = x.j.Log("stdout", "$ cf "+strings.Join(args, " "))
	if err != nil {
		return 0, err
	}

	out := &genesisOutput{j: x.j, step: step}

	var so io.Writer = out.stream("stdout")
	if stdout != nil {
		so = stdout
	}

	cmd := exec.Command(path, args...) //nolint:gosec,noctx // the host's cf and the job's own arguments; a cancel stops it below
	cmd.Dir = x.home
	cmd.Env = cfChildEnv(x.environ, x.edge.URL(), x.home)

	pipes, err := pipeOutput(cmd, so, out.stream("stderr"))
	if err != nil {
		return 1, x.j.Log("stderr", "start cf: "+quote(err.Error()))
	}

	interrupt, release := x.d.genesis.interrupter()
	defer release()

	err = cmd.Start()

	pipes.started()

	if err != nil {
		pipes.close()

		return 1, x.j.Log("stderr", "start cf: "+quote(err.Error()))
	}

	exited := make(chan struct{})
	stopped := make(chan bool, 1)

	go func() { stopped <- x.watchCF(ctx, cmd.Process, interrupt, stop, exited) }()

	var interrupted bool

	ends, waitErr := x.d.genesis.waitRelayed(ctx, x.j, cmd, pipes, exited, func() bool {
		interrupted = <-stopped

		return interrupted
	})

	out.flush()

	if logErr := out.failed(); logErr != nil {
		return 0, logErr
	}

	err = reportOutput(x.j, "cf", ends, interrupted)
	if err != nil {
		return 0, err
	}

	if interrupted {
		err = x.j.Log("stderr", "the "+stopCause(x.j)+" interrupted cf "+args[0])
		if err != nil {
			return 0, err
		}

		// A signal closes stop before it ends ctx, so an ended ctx beside
		// an open stop is a deadline.
		if !isClosed(stop) && ctx.Err() != nil {
			return 0, fmt.Errorf("stop cf: %w", ctx.Err())
		}

		return 0, ErrCanceled
	}

	switch {
	case cmd.ProcessState == nil:
		return 1, x.j.Log("stderr", "wait for cf: "+quote(fmt.Sprint(waitErr)))
	case cmd.ProcessState.ExitCode() >= 0:
		return cmd.ProcessState.ExitCode(), nil
	default:
		return 1, x.j.Log("stderr", "cf ended without an exit code: "+quote(cmd.ProcessState.String()))
	}
}

// watchCF interrupts p once stop closes or ctx ends before it exits, and
// kills it if it has not exited within the run's grace. It reports whether
// it interrupted p.
func (x *cfRun) watchCF(ctx context.Context, p *os.Process, interrupt func(*os.Process) error, stop, exited <-chan struct{}) bool {
	select {
	case <-exited:
		return false
	case <-stop:
	case <-ctx.Done():
	}

	select {
	case <-exited:
		return false
	default:
	}

	grace := x.d.genesis.grace(x.j)
	if interrupt(p) != nil {
		grace = 0
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-exited:
	case <-timer.C:
		_ = p.Kill()
	}

	return true
}

// cfCapture runs one cf command of the smoke test whose standard output
// the job reads itself and never logs, and refuses with the smoke test's
// code when it fails.
func (x *cfRun) cfCapture(ctx context.Context, args ...string) ([]byte, error) {
	var buf boundedBuffer

	code, err := x.cfCmd(ctx, cfStepSmoke, &buf, args...)
	if err != nil {
		return nil, err
	}

	if code != 0 {
		return nil, mgmtenv.Refuse(blocenv.CodeCFSmokeFailed, "cf %s exited %d; the job's log holds its output", args[0], code)
	}

	if buf.over {
		return nil, mgmtenv.Refuse(blocenv.CodeCFSmokeFailed, "the output of cf %s is larger than the job reads", args[0])
	}

	return buf.Bytes(), nil
}

// cfMust runs one cf command whose output goes to the job's log, and
// refuses with the smoke test's code when it fails.
func (x *cfRun) cfMust(ctx context.Context, args ...string) error {
	code, err := x.cfCmd(ctx, cfStepSmoke, nil, args...)
	if err != nil {
		return err
	}

	if code != 0 {
		return mgmtenv.Refuse(blocenv.CodeCFSmokeFailed, "cf %s exited %d; the job's log holds its output", args[0], code)
	}

	return nil
}

// smoke pushes a static app into an org of its own, checks its route
// through HAProxy, runs a command in it over ssh, and deletes the org. A
// failed cleanup fails the step.
func (x *cfRun) smoke(ctx context.Context) (string, int, error) {
	err := x.openEdge()
	if err != nil {
		return "", 0, err
	}

	suffix, err := x.c.suffix()
	if err != nil {
		return "", 0, stepFailed(err)
	}

	org := cfSmokeOrgPrefix + suffix

	err = x.j.Log("stdout", "the smoke test uses org "+org+", which it deletes when it ends")
	if err != nil {
		return "", 0, err
	}

	settle := x.j.OnCancel(progress.WorkRef{Kind: "cf-org", ID: org}, x.undoOrg(org))
	x.orgPending = true

	msg, err := x.smokeIn(ctx, org)
	if errors.Is(err, ErrCanceled) {
		return "", 0, err
	}

	var (
		code    int
		cleanup error
	)

	x.j.Cleanup(func() {
		code, cleanup = x.cfCmd(ctx, cfStepSmoke, nil, "delete-org", org, "-f")
	})

	if errors.Is(cleanup, ErrCanceled) {
		// The undo deletes the org once the verb returns.
		return "", 0, cleanup
	}

	if cleanup == nil && code != 0 {
		cleanup = mgmtenv.Refuse(blocenv.CodeCFSmokeFailed, "cf delete-org exited %d, so org %s is left on CF; the job's log holds its output", code, org)
	}

	settle(cleanup)

	x.orgPending = false

	switch {
	case err != nil && cleanup != nil:
		logErr := x.j.Log("stderr", "the smoke test could not delete org "+org+": "+cleanup.Error())
		if logErr != nil {
			return "", 0, logErr
		}

		return "", 0, err
	case err != nil:
		return "", 0, err
	case cleanup != nil:
		return "", 0, cleanup
	}

	return msg, 0, nil
}

// undoOrg is the undo of a canceled smoke test, which deletes its org with
// a fresh edge and then removes the run's CF_HOME.
func (x *cfRun) undoOrg(org string) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		defer func() {
			x.orgPending = false
			_ = os.RemoveAll(x.home)
		}()

		e, err := startCFEdge(x.c.dial, x.cf.HAProxyIP, x.cf.SystemDomain)
		if err != nil {
			return err
		}

		x.edge = e

		defer func() {
			e.Close()

			x.edge = nil
		}()

		code, err := x.cfRunUntil(ctx, stepUndo, nil, nil, "delete-org", org, "-f")
		if err != nil {
			return err
		}

		if code != 0 {
			return fmt.Errorf("cf delete-org exited %d for org %s", code, org)
		}

		return nil
	}
}

// smokeIn runs the smoke test in org.
func (x *cfRun) smokeIn(ctx context.Context, org string) (string, error) {
	app, err := x.writeSmokeApp()
	if err != nil {
		return "", err
	}

	for _, args := range [][]string{
		{"create-org", org},
		{"create-space", cfSmokeSpace, "-o", org},
		{"target", "-o", org, "-s", cfSmokeSpace},
		{"push", cfSmokeAppName, "-p", app, "--random-route", "-m", "64M"},
	} {
		err = x.cfMust(ctx, args...)
		if err != nil {
			return "", err
		}
	}

	out, err := x.cfCapture(ctx, "app", cfSmokeAppName, "--guid")
	if err != nil {
		return "", err
	}

	guid := strings.TrimSpace(string(out))

	route, err := x.appRoute(ctx, guid)
	if err != nil {
		return "", err
	}

	err = x.retry(ctx, func() error { return x.checkRoute(ctx, route) })
	if err != nil {
		return "", mgmtenv.Refuse(blocenv.CodeCFSmokeFailed, "the app's route %s did not answer with its page through HAProxy: %s", route, quote(err.Error()))
	}

	for _, args := range [][]string{{"enable-ssh", cfSmokeAppName}, {"restart", cfSmokeAppName}} {
		err = x.cfMust(ctx, args...)
		if err != nil {
			return "", err
		}
	}

	host, err := x.sshCheck(ctx, guid)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("pushed an app to %s, reached it through HAProxy, and ran a command in it over ssh on %s", route, host), nil
}

// writeSmokeApp writes the embedded app into the run's CF_HOME.
func (x *cfRun) writeSmokeApp() (string, error) {
	dir := filepath.Join(x.home, "app")

	err := fs.WalkDir(cfSmokeApp, "cfsmokeapp", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		data, err := cfSmokeApp.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read %s: %w", p, err)
		}

		target := filepath.Join(dir, strings.TrimPrefix(p, "cfsmokeapp/"))

		err = os.MkdirAll(filepath.Dir(target), 0o700)
		if err != nil {
			return fmt.Errorf("make %s: %w", filepath.Dir(target), err)
		}

		return os.WriteFile(target, data, 0o600) //nolint:wrapcheck // stepFailed below names the step
	})
	if err != nil {
		return "", stepFailed(fmt.Errorf("write the smoke test's app: %w", err))
	}

	return dir, nil
}

// appRoute returns the URL of the app's first route.
func (x *cfRun) appRoute(ctx context.Context, guid string) (string, error) {
	out, err := x.cfCapture(ctx, "curl", "/v3/apps/"+guid+"/routes")
	if err != nil {
		return "", err
	}

	var routes struct {
		Resources []struct {
			URL string `json:"url"`
		} `json:"resources"`
	}

	err = json.Unmarshal(out, &routes)
	if err != nil || len(routes.Resources) == 0 || routes.Resources[0].URL == "" {
		return "", mgmtenv.Refuse(blocenv.CodeCFSmokeFailed, "the CF API lists no route for the app %s", cfSmokeAppName)
	}

	return "https://" + routes.Resources[0].URL, nil
}

// checkRoute checks that route answers with the app's page.
func (x *cfRun) checkRoute(ctx context.Context, route string) error {
	status, body, err := fetch(ctx, pinnedClient(x.c.dial, x.cf.HAProxyIP), route+"/", cfOutputMax)
	if err != nil {
		return err
	}

	if status != 200 || !strings.Contains(body, cfSmokeMarker) {
		return fmt.Errorf("it answered %d without the app's page", status)
	}

	return nil
}

// sshCheck runs a command in the app over ssh through HAProxy, with a
// one-time code from the CF API, and checks the ssh proxy's host key
// against the fingerprint the API publishes. It returns the app
// container's hostname.
func (x *cfRun) sshCheck(ctx context.Context, guid string) (string, error) {
	out, err := x.cfCapture(ctx, "curl", "/")
	if err != nil {
		return "", err
	}

	var root struct {
		Links struct {
			AppSSH struct {
				Meta struct {
					Fingerprint string `json:"host_key_fingerprint"`
				} `json:"meta"`
			} `json:"app_ssh"`
		} `json:"links"`
	}

	err = json.Unmarshal(out, &root)
	if err != nil || root.Links.AppSSH.Meta.Fingerprint == "" {
		return "", mgmtenv.Refuse(blocenv.CodeCFSmokeFailed, "the CF API root publishes no host key fingerprint for app ssh")
	}

	var said string

	err = x.retry(ctx, func() error {
		// Each code works once, so every try asks for its own.
		code, err := x.cfCapture(ctx, "ssh-code")
		if err != nil {
			return err
		}

		said, err = cfSSHCheck(ctx, x.c.dial, net.JoinHostPort(x.cf.HAProxyIP, "2222"), "cf:"+guid+"/0", strings.TrimSpace(string(code)), root.Links.AppSSH.Meta.Fingerprint)
		if err != nil {
			return err
		}

		if !strings.HasPrefix(said, "ok\n") {
			return fmt.Errorf("the command printed %q", firstLine(said))
		}

		return nil
	})

	var refusal *mgmtenv.Refusal

	switch {
	case errors.As(err, &refusal), errors.Is(err, ErrCanceled):
		return "", err
	case err != nil:
		return "", mgmtenv.Refuse(blocenv.CodeCFSmokeFailed, "ssh into the app through HAProxy failed: %s", quote(err.Error()))
	}

	return firstLine(strings.TrimPrefix(said, "ok\n")), nil
}

// firstLine is the first line of s.
func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")

	return line
}

// retry runs check until it passes, the run's tries are spent, or a cancel
// comes. A refusal or a cancel ends it at once.
func (x *cfRun) retry(ctx context.Context, check func() error) error {
	var err error

	for try := range max(x.c.tries, 1) {
		if try > 0 {
			select {
			case <-time.After(x.c.pause):
			case <-x.j.Done():
			case <-ctx.Done():
				return fmt.Errorf("wait to try again: %w", ctx.Err())
			}
		}

		cp := x.j.Checkpoint()
		if cp != nil {
			return cp
		}

		err = check()

		var refusal *mgmtenv.Refusal

		if err == nil || errors.As(err, &refusal) || errors.Is(err, ErrCanceled) {
			return err
		}
	}

	return err
}

// gate checks that every instance and process of the CF deployment is
// running, that the CF API and UAA answer through HAProxy, and then writes
// the marker that keeps a later cf.create from building CF again. It never
// runs genesis info, which prints the admin password.
func (x *cfRun) gate(ctx context.Context) (string, int, error) {
	rows, code, err := x.boshList(ctx, cfStepGate, "instances", "--ps")
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeCFGateFailed, "genesis bosh instances exited %d for %s; the job's log holds its output%s", code, x.rendered.Deployment, x.fatalNote())
	}

	if len(rows) == 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeCFGateFailed, "the OCF director lists no instances of %s", x.rendered.Deployment)
	}

	rows, down, err := x.unrunning(ctx, cfStepGate, blocenv.CodeCFGateFailed, rows)
	if err != nil {
		return "", 0, err
	}

	if len(down) > 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeCFGateFailed, "%d of %d instances and processes of %s are not running: %s", len(down), len(rows), x.rendered.Deployment, strings.Join(down[:min(len(down), 5)], "; "))
	}

	client := pinnedClient(x.c.dial, x.cf.HAProxyIP)

	err = x.retry(ctx, func() error {
		status, _, err := fetch(ctx, client, x.cfAPI()+"/", cfOutputMax)
		if err == nil && status != 200 {
			err = fmt.Errorf("it answered %d", status)
		}

		return err
	})
	if err != nil {
		return "", 0, gateRefusal(err, "the CF API at %s did not answer through HAProxy: %s", x.cfAPI())
	}

	err = x.retry(ctx, func() error {
		status, body, err := fetch(ctx, client, x.cfUAA()+"/healthz", cfOutputMax)
		if err == nil && (status != 200 || strings.TrimSpace(body) != "ok") {
			err = fmt.Errorf("it answered %d", status)
		}

		return err
	})
	if err != nil {
		return "", 0, gateRefusal(err, "UAA at %s did not report itself healthy through HAProxy: %s", x.cfUAA())
	}

	err = os.WriteFile(x.gatePassed(), nil, 0o600)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("write the gate marker of %s: %w", x.rendered.Env, err))
	}

	// A create or an update that reaches the gate deployed CF from the env
	// file as it stands, which finishes any update. cf.smoke deploys
	// nothing, so an update that stopped partway is still unfinished.
	if x.k.verb != verbCFSmoke {
		err = x.removeUpdatePending()
		if err != nil {
			return "", 0, err
		}

		err = x.removeStarted()
		if err != nil {
			return "", 0, err
		}
	}

	err = x.j.Emit(progress.Event{Kind: progress.EventStepProgress, Step: cfStepGate, Message: "api_url=" + x.cfAPI()})
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("all %d instances and processes run, and the CF API and UAA answer through HAProxy", len(rows)), 0, nil
}

// gateRefusal is the gate's refusal for a check that failed with err, or
// err itself when it is a cancel.
func gateRefusal(err error, format, url string) error {
	if errors.Is(err, ErrCanceled) {
		return err
	}

	return mgmtenv.Refuse(blocenv.CodeCFGateFailed, format, url, quote(err.Error()))
}
