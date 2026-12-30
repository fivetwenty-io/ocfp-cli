//go:build unix

package jobexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cryptossh "golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// cfFakeGenesis is a stand-in for genesis in the tests of the CF verbs. It
// records each call's arguments after the env's name in calls, and in
// proxied those of each call that ran with HTTPS_PROXY set. Like genesis,
// it fails with its usage when the repository it runs in holds no env file
// of that name. The bosh list
// commands answer from <sub>.json under GENESIS_FAKE_OUT, a deploy copies
// deploy-lists to deployments.json, and a file fail-<command> makes that
// command fail. The login addon logs in the run's CF_HOME, which the fake
// cf reads, unless the file login-skips-auth exists: then it finishes as
// the kit's addon does when cf auth fails, without a login.
const cfFakeGenesis = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
env="$1"
shift
if [ "$env" = fetch-kit ]; then
	printf '%s\n' "$*" >> "$out/fetches"
	mkdir -p .genesis/kits && cp "$out/kit.tar.gz" ".genesis/kits/${1%%/*}-${1#*/}.tar.gz"
	exit 0
fi
line="$*"
case "$1 ${2:-}" in
"bosh update-config"|"bosh upload-release")
	for a in "$@"; do last="$a"; done
	if [ "$2" = update-config ]; then cp "$last" "$out/update-config.yml"; else cp "$last" "$out/upload-release.tgz"; fi
	line="${line% *} FILE"
	;;
esac
printf '%s\n' "$line" >> "$out/calls"
` + fakeAsked + `
[ -n "${HTTPS_PROXY:-}" ] && printf '%s\n' "$*" >> "$out/proxied"
` + fakeGenesisVaultCheck + `
if [ ! -f "$env.yml" ]; then
	echo "[FATAL] Unrecognized command, path or file '$env'" >&2
	echo "Usage: genesis [<global options...>] <command> [<command options and args...>]" >&2
	exit 2
fi
cmd="$1"
if [ -f "$out/fail-$cmd" ] || { [ "$cmd" = bosh ] && [ -f "$out/fail-${2:-}" ]; }; then
	echo "genesis $cmd failed" >&2
	exit 4
fi
case "$cmd" in
do)
	[ -n "${CF_HOME:-}" ] || { echo "no CF_HOME" >&2; exit 4; }
	[ -f "$out/login-skips-auth" ] || : > "$CF_HOME/logged-in"
	echo "logged in to the CF of $env"
	;;
deploy)
	[ -f "$out/deploy-lists" ] && cp "$out/deploy-lists" "$out/deployments.json"
	echo "deployed $env"
	;;
bosh)
	shift
	asked "$1"
	if [ -f "$out/$1.json" ]; then cat "$out/$1.json"; else echo '{"Tables":[{"Rows":[]}]}'; fi
	;;
*)
	echo "$cmd for $env"
	;;
esac
`

// fakeGenesisVaultCheck is the vault check that genesis makes before any
// command, for the fakes of genesis. Genesis reaches the vault through
// HTTPS_PROXY when one is set, unless NO_PROXY and no_proxy name the
// vault's host, and the run's edge refuses every name but CF's, so a
// proxied genesis that does not keep the vault off the proxy finds it
// unreachable and fails as the real one does.
const fakeGenesisVaultCheck = `if [ -n "${HTTPS_PROXY:-}" ]; then
	case ",${NO_PROXY:-},${no_proxy:-}," in
	*,` + testCFVaultHost + `,*,` + testCFVaultHost + `,*) ;;
	*)
		echo "Verifying availability of vault (` + testCFVault + `)...sealed" >&2
		echo "[FATAL] Could not connect to vault" >&2
		exit 1
		;;
	esac
fi`

// cfFakeCF is a stand-in for the cf CLI. It records each call in cf-calls,
// fails unless the edge and the run's CF_HOME are set, and fails a command
// when the file fail-cf-<command> exists. A target fails until the login
// addon has logged the CF_HOME in. A push of a directory holding the
// smoke test's page leaves the file pushed, and when push-waits exists it
// waits up to 30 seconds for push-go first.
const cfFakeCF = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
printf '%s\n' "$*" >> "$out/cf-calls"
[ -n "${HTTPS_PROXY:-}" ] || { echo "no HTTPS_PROXY" >&2; exit 9; }
[ -n "${CF_HOME:-}" ] || { echo "no CF_HOME" >&2; exit 9; }
cmd="$1"
if [ -f "$out/fail-cf-$cmd" ]; then
	echo "cf $cmd failed" >&2
	exit 1
fi
case "$cmd" in
target)
	[ -f "$CF_HOME/logged-in" ] || { echo "Not logged in." >&2; exit 1; }
	echo "api endpoint: https://api.example"
	;;
push)
	if [ -f "$out/push-waits" ]; then
		: > "$out/push-started"
		n=0
		while [ ! -f "$out/push-go" ] && [ "$n" -lt 1500 ]; do sleep 0.02; n=$((n + 1)); done
	fi
	grep -q ` + cfSmokeMarker + ` "$4/index.html" && [ -f "$4/Staticfile" ] && : > "$out/pushed"
	[ -f "$out/push-burst" ] && seq -f 'zz%g' 1 5500
	echo "pushed $2"
	;;
app)
	echo ` + testCFAppGUID + `
	;;
curl)
	case "$2" in
	/) cat "$out/root.json" ;;
	*) cat "$out/routes.json" ;;
	esac
	;;
ssh-code)
	echo ` + testCFSSHCode + `
	;;
*)
	echo "cf $cmd ok"
	;;
esac
`

// The CF names and addresses of the tests. The secret key and the ssh code
// must never reach the job's records.
const (
	testCFHAProxy   = "192.0.2.97"
	testCFSystem    = "system.ocf.test.example"
	testCFApps      = "apps.ocf.test.example"
	testCFAppGUID   = "app-guid-1"
	testCFSSHCode   = "sshcode-7Qx2Lm9"
	testCFSecret    = "cfsecret-Zp4Kw8Rt1"
	testCFRoute     = "ocfp-smoke-t1." + testCFApps
	testCFVaultHost = "192.0.2.10"
	testCFVault     = "https://" + testCFVaultHost + ":8200"
	testCFOrg       = cfSmokeOrgPrefix + "t1"
	testCFDeploy    = testBlocBloc + "-ocf-cf"
	testCFOCFIP     = "192.0.2.64"
	testCFBucket    = "ocfp-lab-y-cf"
	testCFHostName  = "smoke-host-1"
)

// cfTestVault is the bloc vault with what ocfp vault populate writes for
// CF: the HAProxy static, the fqdns, and the blobstore and its credentials.
type cfTestVault struct {
	testBlocVault

	blob, creds map[string]any
	noHAProxy   bool
}

func (v cfTestVault) GetAll(p string) (map[string]any, error) {
	switch strings.TrimPrefix(p, "secret/config/"+testBlocBloc+"/ocf/") {
	case "net/subnets/ocfp-0/reserved-ips":
		ips := map[string]any{"bosh_ip": testCFOCFIP, "haproxy_ip": testCFHAProxy}
		if v.noHAProxy {
			delete(ips, "haproxy_ip")
		}

		return ips, nil
	case "fqdns":
		return cfTestFQDNs(), nil
	case "net/subnets/ocfp-1/reserved-ips":
		return map[string]any{"blacksmith_ip": "192.0.2.167"}, nil
	case "secret/config/" + testBlocBloc + "/mgmt/net/subnets/ocfp-0/reserved-ips":
		return map[string]any{"concourse_ip": "192.0.2.7", "prometheus_ip": "192.0.2.8", "shield_ip": "192.0.2.9"}, nil
	case "secret/config/" + testBlocBloc + "/mgmt/net/subnets/ocfp-1/reserved-ips":
		return map[string]any{"doomsday_ip": "192.0.2.118"}, nil
	case "cf/blobstores/main":
		if v.blob != nil {
			return v.blob, nil
		}
	case "cf/blobstores/main/creds":
		if v.creds != nil {
			return v.creds, nil
		}
	}

	return v.testBlocVault.GetAll(p)
}

// cfTestFQDNs are the ocf scope's fqdns: CF's domains, and the hosts of
// the service UIs that CF's HAProxy routes.
func cfTestFQDNs() map[string]any {
	return map[string]any{
		"base": "ocf.test.example", "system": testCFSystem, "apps": testCFApps,
		"shield": "shield." + testCFSystem, "grafana": "grafana." + testCFSystem,
		"blacksmith": "blacksmith." + testCFSystem, "concourse": "concourse." + testCFSystem,
	}
}

// cfServers are the CF endpoints the job reaches through HAProxy: the API,
// UAA, and the smoke test's route over HTTPS, and the ssh proxy.
type cfServers struct {
	mu      sync.Mutex
	apiCode int
	uaaBody string
	appBody string

	tls     *httptest.Server
	sshAddr string
	hostKey cryptossh.PublicKey
}

func (s *cfServers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case r.Host == "api."+testCFSystem && r.URL.Path == "/":
		w.WriteHeader(s.apiCode)
		_, _ = io.WriteString(w, `{"links":{}}`)
	case r.Host == "uaa."+testCFSystem && r.URL.Path == "/healthz":
		_, _ = io.WriteString(w, s.uaaBody)
	case r.Host == testCFRoute && r.URL.Path == "/":
		_, _ = io.WriteString(w, s.appBody)
	default:
		http.NotFound(w, r)
	}
}

func startCFServers(t *testing.T) *cfServers {
	t.Helper()

	s := &cfServers{apiCode: http.StatusOK, uaaBody: "ok", appBody: "<p>" + cfSmokeMarker + "</p>"}
	s.tls = httptest.NewTLSServer(s)
	t.Cleanup(s.tls.Close)

	s.sshAddr, s.hostKey = startSSHTestServer(t, "cf:"+testCFAppGUID+"/0", testCFSSHCode, "ok\n"+testCFHostName+"\n")

	return s
}

// cfFake is the CF verbs on a blocFake, with a fake cf, the CF endpoints
// in process, and a dial that maps HAProxy's static to them.
type cfFake struct {
	*blocFake

	c   cfDeploy
	srv *cfServers
	v   cfTestVault
	bin string

	mu      sync.Mutex
	missing []string
	asked   []string
}

func cfFakeWith(t *testing.T) *cfFake {
	t.Helper()

	f := &cfFake{blocFake: blocFakeWith(t, "cf"), srv: startCFServers(t)}
	f.answering = append(f.answering, testCFOCFIP)
	f.bin = filepath.Join(filepath.Dir(f.out), "cfbin")

	must(t, os.MkdirAll(f.bin, 0o700))
	writeFake(t, filepath.Join(f.bin, "genesis"), cfFakeGenesis)
	writeFake(t, filepath.Join(f.bin, "cf"), cfFakeCF)
	must(t, os.MkdirAll(filepath.Join(f.repos, "cf", ".git"), 0o700))
	writeCFKitTarball(t, cfHeldKit(f, blocenv.CFKitVersion), fitCFKit())
	writeCFKitTarball(t, filepath.Join(f.out, "kit.tar.gz"), fitCFKit())

	f.v = cfTestVault{
		blob: map[string]any{
			"mode": "external", "endpoint": "https://192.0.2.20:9000", "host": "192.0.2.20",
			"region": "us-east-1", "bucket": testCFBucket, "path_style": "true",
		},
		creds: map[string]any{"access_key": "cfaccess", "secret_key": testCFSecret},
	}

	f.d.genesis.lookPath = func(name string) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()

		p := filepath.Join(f.bin, name)
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("%s: %w", name, exec404)
		}

		return p, nil
	}
	f.d.inputs = func(bloc string) (blocenv.Inputs, error) {
		return blocenv.Inputs{Bloc: bloc, Kit: "cf", Repo: "cf", Vault: f.v, Pins: mgmtenv.PVEPins(), Pools: testPools}, nil
	}

	f.c = cfDeploy{
		blocDeploy:  f.d,
		migrated:    func(string) (bool, error) { return true, nil },
		vaultAddr:   func(string) (string, error) { return testCFVault, nil },
		safeCurrent: func() (string, error) { return testCFVault + "/", nil },
		missingBuckets: func(_ context.Context, ep artifacts.Endpoint, creds artifacts.Credentials, names []string) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			if ep.Host != "192.0.2.20" || !ep.PathStyle || creds.SecretKey != testCFSecret {
				return nil, errors.New("the check got the wrong endpoint or credentials")
			}

			f.asked = names

			return f.missing, nil
		},
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			switch addr {
			case net.JoinHostPort(testCFHAProxy, "443"):
				addr = f.srv.tls.Listener.Addr().String()
			case net.JoinHostPort(testCFHAProxy, "2222"):
				addr = f.srv.sshAddr
			default:
				return nil, fmt.Errorf("the test has no route to %s", addr)
			}

			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		suffix: func() (string, error) { return "t1", nil },
		pause:  time.Millisecond,
		tries:  3,
	}

	sum := sha256.Sum256(f.srv.hostKey.Marshal())
	f.write(t, "root.json", `{"links":{"app_ssh":{"href":"ssh.`+testCFSystem+`:2222","meta":{"host_key_fingerprint":"`+base64.StdEncoding.EncodeToString(sum[:])+`"}}}}`)
	f.write(t, "routes.json", `{"resources":[{"url":"`+testCFRoute+`"}]}`)
	f.write(t, "configs.json", rows(`{"type":"cloud","name":"default"}`, `{"type":"cpi","name":"default"}`, `{"type":"runtime","name":"dns"}`))
	f.write(t, "stemcells.json", rows(`{"os":"ubuntu-noble","version":"1.647*","name":"bosh-openstack-kvm-ubuntu-noble"}`))
	f.write(t, "deploy-lists", rows(`{"name":"`+testCFDeploy+`"}`))
	f.write(t, "instances.json", rows(
		`{"instance":"api/0","process":"","process_state":"running"}`,
		`{"instance":"api/0","process":"cloud_controller_ng","process_state":"running"}`,
	))

	return f
}

// exec404 is the error of a program that is not on PATH.
var exec404 = errors.New("executable file not found in $PATH")

// cfCalls is what the fake cf was called with, with the smoke test's app
// directory written as APP.
func (f *cfFake) cfCalls(t *testing.T) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.out, "cf-calls")) //nolint:gosec // the test's own file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	must(t, err)

	app := filepath.Join(f.state, cfState, testBlocBloc+"-ocf", "cf-home", "app")

	return strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(data), app, "APP"), "\n"), "\n")
}

func (f *cfFake) lines(t *testing.T, name string) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.out, name)) //nolint:gosec // the test's own file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	must(t, err)

	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func (f *cfFake) gateMarker() string {
	return filepath.Join(f.state, cfState, testBlocBloc+"-ocf", "gate-passed")
}

// runCF runs one CF verb, checks that its records hold no secret, and
// returns its exit code and records.
func runCF(t *testing.T, f *cfFake, verb string) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	run := f.c.create
	switch verb {
	case verbCFSmoke:
		run = f.c.smokeOnly
	case verbCFUpdate:
		run = f.c.update
	}

	code, err := run(t.Context(), j)
	if err != nil {
		t.Fatalf("%s = %d, %v", verb, code, err)
	}

	for _, s := range []string{testCFSecret, testCFSSHCode} {
		if bytes.Contains(buf.Bytes(), []byte(s)) {
			t.Errorf("the job's records hold a secret value: %q", buf.String())
		}
	}

	return code, mgmtRecordsOf(t, buf)
}

// The genesis calls that read the OCF director's runtime config of DNS
// aliases and upload it, and that list the releases and upload the
// config's own, with the uploaded file's path written as FILE.
const (
	cfDNSAliasesList   = "bosh configs --type=runtime --name=" + blocenv.DNSAliasesConfig + " --json"
	cfDNSAliasesRead   = "bosh config --type=runtime --name=" + blocenv.DNSAliasesConfig + " --json"
	cfDNSAliasesUpload = "bosh update-config -n --type=runtime --name=" + blocenv.DNSAliasesConfig + " FILE"

	cfDNSAliasesReleases      = "bosh releases --json"
	cfDNSAliasesUploadRelease = "bosh upload-release -n FILE"
)

// cfSmokeCalls are the cf calls of a smoke test that passes.
var cfSmokeCalls = []string{
	"create-org " + testCFOrg,
	"create-space smoke -o " + testCFOrg,
	"target -o " + testCFOrg + " -s smoke",
	"push ocfp-smoke -p APP --random-route -m 64M",
	"app ocfp-smoke --guid",
	"curl /v3/apps/" + testCFAppGUID + "/routes",
	"enable-ssh ocfp-smoke",
	"restart ocfp-smoke",
	"curl /",
	"ssh-code",
	"delete-org " + testCFOrg + " -f",
}

func TestCFVerbsAreRegistered(t *testing.T) {
	t.Parallel()

	for _, name := range []string{verbCFCreate, verbCFUpdate, verbCFSmoke} {
		v, ok := verbs[name]
		if !ok || v.cancelBudget != cfBudget || v.run == nil {
			t.Errorf("verb %s is %+v, %v", name, v, ok)
		}
	}
}

func TestCFCreateDeploysLogsInSmokeTestsAndGates(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)

	code, got := runCF(t, f, verbCFCreate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if !slices.Equal(got.steps(), []string{
		"step_started render", "step_finished render succeeded",
		"step_started preflight", "step_finished preflight succeeded",
		"step_started dns-aliases", "step_finished dns-aliases succeeded",
		"step_started add-secrets", "step_finished add-secrets succeeded",
		"step_started deploy", "step_finished deploy succeeded",
		"step_started login", "step_finished login succeeded",
		"step_started smoke-test", "step_finished smoke-test succeeded",
		"step_started gate-ready", "step_finished gate-ready succeeded",
	}) {
		t.Errorf("steps %q", got.steps())
	}

	if calls := f.calls(t); !slices.Equal(calls, []string{
		"bosh deployments --json", "bosh --deployment=" + testCFDeploy + " manifest --json", "bosh configs --json", "bosh stemcells --json",
		cfDNSAliasesReleases, cfDNSAliasesUploadRelease, cfDNSAliasesList, cfDNSAliasesUpload,
		"add-secrets", "deploy --yes --redact", "do login -y", "bosh instances --ps --json",
	}) {
		t.Errorf("genesis calls %q", calls)
	}

	// Only the login addon, which runs cf, goes through the edge.
	if proxied := f.lines(t, "proxied"); !slices.Equal(proxied, []string{"do login -y"}) {
		t.Errorf("genesis calls through the edge %q", proxied)
	}

	if calls := f.cfCalls(t); !slices.Equal(calls, append([]string{"target"}, cfSmokeCalls...)) {
		t.Errorf("cf calls %q", calls)
	}

	if !slices.Equal(f.asked, []string{testCFBucket + "-droplets", testCFBucket + "-packages", testCFBucket + "-buildpacks", testCFBucket + "-resource-pool"}) {
		t.Errorf("buckets asked for %q", f.asked)
	}

	if !exists(f.out, "pushed") {
		t.Error("the smoke test did not push the embedded app")
	}

	if !slices.Equal(f.commits, []string{"cf/" + testBlocBloc + "-ocf.yml"}) {
		t.Errorf("commits %q", f.commits)
	}

	if msg := got.finished(cfStepSmoke).Message; !strings.Contains(msg, testCFRoute) || !strings.Contains(msg, testCFHostName) {
		t.Errorf("smoke-test finished %q, want the route and the app's host", msg)
	}

	if !slices.ContainsFunc(got.events, func(e progress.Event) bool { return e.Message == "api_url=https://api."+testCFSystem }) {
		t.Error("the gate did not record the API's URL")
	}

	if _, err := os.Stat(f.gateMarker()); err != nil {
		t.Errorf("no gate marker: %v", err)
	}

	if _, err := os.Stat(filepath.Join(filepath.Dir(f.gateMarker()), "cf-home")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the run left its CF_HOME: %v", err)
	}

}

// cfDeployed makes the fake hold a CF deployment that a cf.create built,
// with the env file that run wrote, and checked when gated is set.
func (f *cfFake) cfDeployed(t *testing.T, gated bool) {
	t.Helper()

	f.write(t, "deployments.json", f.read(t, "deploy-lists"))

	in, err := f.d.inputs(testBlocBloc)
	must(t, err)

	r, err := blocenv.RenderCF(in)
	must(t, err)

	_, err = blocenv.Write(filepath.Join(f.repos, "cf", r.Env+".yml"), r.Body, blocenv.CodeCFEnvHandEdited)
	must(t, err)

	if gated {
		must(t, os.MkdirAll(filepath.Dir(f.gateMarker()), 0o700))
		must(t, os.WriteFile(f.gateMarker(), nil, 0o600))
	}
}

// Genesis cannot resolve an env whose file the repository lacks, and
// prints its usage in place of the listing, so the first cf.create on a
// bloc writes the env file before its first genesis command.
// useDevKit renders the CF env for the kit checkout linked into the cf
// repository, as dev mode does.
func (f *cfFake) useDevKit() {
	f.d.inputs = func(bloc string) (blocenv.Inputs, error) {
		return blocenv.Inputs{Bloc: bloc, Kit: blocenv.DevKit, Repo: "cf", Vault: f.v, Pins: mgmtenv.PVEPins(), Pools: testPools}, nil
	}
	f.c.blocDeploy = f.d
}

// cfHeldKit is the path of the cf kit tarball of version in the cf
// repository.
func cfHeldKit(f *cfFake, version string) string {
	return filepath.Join(f.repos, "cf", ".genesis", "kits", "cf-"+version+".tar.gz")
}

// The env file pins the kit release, so a repository that holds only an
// older release fetches the pinned one before genesis loads the env.
func TestCFCreateFetchesThePinnedKit(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	must(t, os.Remove(cfHeldKit(f, blocenv.CFKitVersion)))

	if _, err := os.Stat(cfHeldKit(f, "1.0.0")); err != nil {
		t.Fatalf("the repository holds no older kit: %v", err)
	}

	code, got := runCF(t, f, verbCFCreate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if fetches := strings.TrimSpace(f.read(t, "fetches")); fetches != "cf/"+blocenv.CFKitVersion {
		t.Errorf("fetch-kit ran with %q, want cf/%s", fetches, blocenv.CFKitVersion)
	}

	if _, err := os.Stat(cfHeldKit(f, blocenv.CFKitVersion)); err != nil {
		t.Errorf("the pinned kit is not in the repository: %v", err)
	}
}

func TestCFCreateLeavesAHeldPinnedKitAlone(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)

	if code, got := runCF(t, f, verbCFCreate); code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if exists(f.out, "fetches") {
		t.Errorf("fetch-kit ran with the pinned kit held: %q", f.read(t, "fetches"))
	}
}

func TestCFCreateWritesTheEnvFileBeforeGenesisRuns(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	env := filepath.Join(f.repos, "cf", testBlocBloc+"-ocf.yml")

	if _, err := os.Stat(env); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the cf repository starts with an env file: %v", err)
	}

	code, got := runCF(t, f, verbCFCreate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if calls := f.calls(t); len(calls) == 0 || calls[0] != "bosh deployments --json" {
		t.Errorf("genesis calls %q do not start with the listing", calls)
	}

	if _, err := os.Stat(env); err != nil {
		t.Errorf("no env file: %v", err)
	}
}

// A cf repository without the env file has never deployed CF from this
// host, so cf.smoke refuses it before genesis prints its usage.
func TestCFSmokeRefusesARepositoryWithoutTheEnvFile(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)
	must(t, os.Remove(filepath.Join(f.repos, "cf", testBlocBloc+"-ocf.yml")))

	code, got := runCF(t, f, verbCFSmoke)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFNotDeployed)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "holds no env file "+testBlocBloc+"-ocf.yml") {
		t.Errorf("preflight finished %q", msg)
	}

	if calls := f.calls(t); calls != nil {
		t.Errorf("genesis ran without the env file: %q", calls)
	}
}

func TestCFCreateRefusesACFItBuiltAndChecked(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFExists)

	if calls := f.calls(t); !slices.Equal(calls, []string{"bosh deployments --json"}) {
		t.Errorf("genesis calls %q", calls)
	}
}

func TestCFCreateRedeploysACFThatNeverPassedTheGate(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, false)
	recordStarted(t, f.cfState(), verbCFCreate, testCFDeploy)

	code, got := runCF(t, f, verbCFCreate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if !slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("genesis calls %q lack the deploy", f.calls(t))
	}
}

func TestCFSmokeChecksADeployedCFAgain(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)

	code, got := runCF(t, f, verbCFSmoke)
	if code != 0 {
		t.Fatalf("cf.smoke exit code %d: %q", code, got.logs)
	}

	if !slices.Equal(got.steps(), []string{
		"step_started render", "step_finished render succeeded",
		"step_started preflight", "step_finished preflight succeeded",
		"step_started login", "step_finished login succeeded",
		"step_started smoke-test", "step_finished smoke-test succeeded",
		"step_started gate-ready", "step_finished gate-ready succeeded",
	}) {
		t.Errorf("steps %q", got.steps())
	}

	if calls := f.calls(t); !slices.Equal(calls, []string{"bosh deployments --json", "do login -y", "bosh instances --ps --json"}) {
		t.Errorf("cf.smoke genesis calls %q", calls)
	}

	if calls := f.cfCalls(t); !slices.Equal(calls, append([]string{"target"}, cfSmokeCalls...)) {
		t.Errorf("cf.smoke cf calls %q", calls)
	}

	if f.asked != nil || f.commits != nil {
		t.Errorf("cf.smoke asked for buckets %q or committed %q", f.asked, f.commits)
	}
}

func TestCFCreateRemovesAStaleGateMarker(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	must(t, os.MkdirAll(filepath.Dir(f.gateMarker()), 0o700))
	must(t, os.WriteFile(f.gateMarker(), nil, 0o600))
	f.write(t, "fail-deploy", "")

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, cfStepDeploy, blocenv.CodeCFDeployFailed)

	if _, err := os.Stat(f.gateMarker()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the marker of a deployment that is gone survived: %v", err)
	}
}

func TestCFSmokeRefusesABlocWithoutCF(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)

	code, got := runCF(t, f, verbCFSmoke)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFNotDeployed)

	if calls := f.cfCalls(t); calls != nil {
		t.Errorf("cf ran: %q", calls)
	}
}

func TestCFCreateRefusesWithoutTheHAProxyStatic(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.v.noHAProxy = true

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeCFConfigMissing)
}

func TestCFCreateRefusesADownDirector(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.answering = []string{"192.0.2.4"}

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFDirectorDown)
}

func TestCFCreateRefusesWhatThePreflightFinds(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name  string
		setup func(t *testing.T, f *cfFake)
		want  string
	}{
		{"no cpi config", func(t *testing.T, f *cfFake) {
			t.Helper()
			f.write(t, "configs.json", rows(`{"type":"cloud","name":"default"}`))
		}, "holds no cpi config"},
		{"no stemcell", func(t *testing.T, f *cfFake) {
			t.Helper()
			f.write(t, "stemcells.json", rows(`{"os":"ubuntu-jammy","version":"1.647"}`))
		}, "does not hold stemcell ubuntu-noble/1.647"},
		{"no bucket key", func(_ *testing.T, f *cfFake) { delete(f.v.blob, "bucket") }, "has no bucket"},
		{"no secret key", func(_ *testing.T, f *cfFake) { delete(f.v.creds, "secret_key") }, "have no secret_key"},
		{"missing buckets", func(_ *testing.T, f *cfFake) {
			f.missing = []string{testCFBucket + "-droplets", testCFBucket + "-packages"}
		}, "lacks the CF buckets " + testCFBucket + "-droplets, " + testCFBucket + "-packages"},
		{"another vault", func(t *testing.T, f *cfFake) {
			t.Helper()
			must(t, os.WriteFile(filepath.Join(f.repos, "cf", ".genesis", "config"), []byte("secrets_provider:\n  url: https://192.0.2.11:8200\n"), 0o600))
		}, "writes secrets through its secrets provider to a vault other than"},
		{"no safe target", func(_ *testing.T, f *cfFake) {
			f.c.safeCurrent = func() (string, error) { return "", errors.New("no target") }
		}, "names no secrets provider, and safe has no current target"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := cfFakeWith(t)
			c.setup(t, f)

			code, got := runCF(t, f, verbCFCreate)
			wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFPreflightFailed)

			if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, c.want) {
				t.Errorf("preflight finished %q, want %q", msg, c.want)
			}

			if slices.Contains(f.calls(t), "add-secrets") {
				t.Error("add-secrets ran after a failed preflight")
			}
		})
	}
}

// A bloc built in local blobstore mode has no artifacts store and no CF
// buckets, so cf.create renders the env without pve-blobstore, asks for no
// bucket, and needs no blobstore credentials.
func TestCFCreateDeploysOnTheLocalBlobstore(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.v.blob = map[string]any{"mode": "local", "status": "configured"}
	f.v.creds = nil

	code, got := runCF(t, f, verbCFCreate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if f.asked != nil {
		t.Errorf("a local-mode run asked for the buckets %q", f.asked)
	}

	env, err := os.ReadFile(filepath.Join(f.repos, "cf", testBlocBloc+"-ocf.yml"))
	must(t, err)

	if strings.Contains(string(env), "pve-blobstore") || !strings.Contains(string(env), "source-releases") {
		t.Errorf("the env file's features are wrong for local mode:\n%s", env)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "CF keeps its blobs on its internal blobstore") || strings.Contains(msg, "buckets") {
		t.Errorf("preflight finished %q", msg)
	}

	if !slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("genesis calls %q lack the deploy", f.calls(t))
	}
}

func TestCFSmokeChecksACFOnTheLocalBlobstore(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.v.blob = map[string]any{"mode": "local", "status": "configured"}
	f.v.creds = nil
	f.cfDeployed(t, true)

	code, got := runCF(t, f, verbCFSmoke)
	if code != 0 {
		t.Fatalf("cf.smoke exit code %d: %q", code, got.logs)
	}
}

// Both verbs render the env, so both refuse a blobstore mode the render
// does not know, by name, before anything acts on the bloc.
func TestCFVerbsRefuseAnUnknownBlobstoreMode(t *testing.T) {
	t.Parallel()

	for _, verb := range []string{verbCFCreate, verbCFSmoke} {
		for _, c := range []struct {
			name string
			blob map[string]any
			want string
		}{
			{"missing", map[string]any{"status": "configured"}, "names no blobstore mode"},
			{"unknown", map[string]any{"mode": "internal"}, `the blobstore mode "internal"`},
		} {
			t.Run(verb+" "+c.name, func(t *testing.T) {
				t.Parallel()

				f := cfFakeWith(t)
				f.cfDeployed(t, verb == verbCFSmoke)
				f.v.blob = c.blob

				code, got := runCF(t, f, verb)
				wantRefused(t, code, got, blocStepRender, blocenv.CodeCFConfigMissing)

				if msg := got.finished(blocStepRender).Message; !strings.Contains(msg, c.want) {
					t.Errorf("render finished %q, want %q", msg, c.want)
				}

				if calls := f.calls(t); calls != nil {
					t.Errorf("genesis ran after the render refused: %q", calls)
				}
			})
		}
	}
}

func TestCFCreateTakesTheSecretsProviderOfTheRepository(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.c.safeCurrent = func() (string, error) { return "https://192.0.2.11:8200", nil }
	must(t, os.WriteFile(filepath.Join(f.repos, "cf", ".genesis", "config"), []byte("secrets_provider:\n  url: "+strings.ToUpper(testCFVault)+"/\n"), 0o600))

	code, got := runCF(t, f, verbCFCreate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}
}

func TestCFCreateStopsAtAFailedGenesisStep(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ file, step, code string }{
		{"fail-add-secrets", cfStepSecrets, blocenv.CodeCFSecretsFailed},
		{"fail-deploy", cfStepDeploy, blocenv.CodeCFDeployFailed},
		{"fail-update-config", blocStepDNSAliases, blocenv.CodeCFDNSAliasesFailed},
		{"fail-upload-release", blocStepDNSAliases, blocenv.CodeCFDNSAliasesFailed},
		{"fail-releases", blocStepDNSAliases, blocenv.CodeCFDNSAliasesFailed},
		{"fail-do", cfStepLogin, blocenv.CodeCFLoginFailed},
		{"login-skips-auth", cfStepLogin, blocenv.CodeCFLoginFailed},
	} {
		t.Run(c.file, func(t *testing.T) {
			t.Parallel()

			f := cfFakeWith(t)
			f.write(t, c.file, "")

			code, got := runCF(t, f, verbCFCreate)
			wantRefused(t, code, got, c.step, c.code)

			if slices.Contains(got.steps(), "step_started gate-ready") {
				t.Error("the gate ran after a failed step")
			}

			if _, err := os.Stat(f.gateMarker()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a failed run left a gate marker: %v", err)
			}
		})
	}
}

// A host without the cf CLI is refused in the preflight, so a deploy that
// runs for an hour never ends in a login that could not have worked.
func TestCFPreflightRefusesWithoutTheCFCLI(t *testing.T) {
	t.Parallel()

	for _, verb := range []string{verbCFCreate, verbCFSmoke} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			f := cfFakeWith(t)
			f.cfDeployed(t, verb == verbCFSmoke)
			recordStarted(t, f.cfState(), verbCFCreate, testCFDeploy)
			must(t, os.Remove(filepath.Join(f.bin, "cf")))

			code, got := runCF(t, f, verb)
			wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFPreflightFailed)

			if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "cf CLI is not on this host's PATH") {
				t.Errorf("preflight finished %q", msg)
			}

			for _, c := range f.calls(t) {
				if c == "do login -y" || strings.HasPrefix(c, "deploy") || c == "add-secrets" {
					t.Errorf("genesis ran %q without the cf CLI", c)
				}
			}
		})
	}
}

// The CF secrets must never land in the inception vault, so cf.create
// refuses until the bloc's vault-migrated marker exists, and runs no
// genesis command that writes a secret.
func TestCFCreateRefusesUntilTheVaultMigrated(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.c.migrated = func(bloc string) (bool, error) {
		if bloc != testBlocBloc {
			t.Errorf("the marker was read for bloc %q", bloc)
		}

		return false, nil
	}

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFVaultNotMigrated)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "vault-migrated") {
		t.Errorf("preflight finished %q", msg)
	}

	for _, c := range f.calls(t) {
		if c == "add-secrets" || strings.HasPrefix(c, "deploy") {
			t.Errorf("genesis ran %q before the vault migrated", c)
		}
	}
}

// A marker that cannot be read is not a marker that is absent, so cf.create
// says so, whether it reads the marker itself or asks for the vault's
// address, and writes nothing.
func TestCFCreateRefusesAMarkerItCannotRead(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*cfFake){
		"the migration": func(f *cfFake) { f.c.migrated = func(string) (bool, error) { return false, errTestMarker } },
		"the address":   func(f *cfFake) { f.c.vaultAddr = func(string) (string, error) { return "", errTestMarker } },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := cfFakeWith(t)
			set(f)

			code, got := runCF(t, f, verbCFCreate)
			wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultMarkerUnreadable)

			for _, c := range f.calls(t) {
				if c == "add-secrets" || strings.HasPrefix(c, "deploy") {
					t.Errorf("genesis ran %q", c)
				}
			}
		})
	}
}

// A marker that goes missing after the preflight still stops each step
// that writes secrets.
func TestCFSecretStepsRefuseWithoutTheMarker(t *testing.T) {
	t.Parallel()

	for _, step := range []string{cfStepSecrets, cfStepDeploy} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()

			f := cfFakeWith(t)

			var mu sync.Mutex

			reads := 0
			allowed := map[string]int{cfStepSecrets: 1, cfStepDeploy: 2}[step]
			f.c.migrated = func(string) (bool, error) {
				mu.Lock()
				defer mu.Unlock()

				reads++

				return reads <= allowed, nil
			}

			code, got := runCF(t, f, verbCFCreate)
			wantRefused(t, code, got, step, blocenv.CodeCFVaultNotMigrated)

			for _, c := range f.calls(t) {
				if (step == cfStepSecrets && c == "add-secrets") || strings.HasPrefix(c, "deploy") {
					t.Errorf("genesis ran %q after the marker went missing", c)
				}
			}
		})
	}
}

// cf.smoke writes no secret, so it runs whether or not the vault migrated.
func TestCFSmokeRunsBeforeTheVaultMigrated(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)
	f.c.migrated = func(string) (bool, error) { return false, nil }

	code, got := runCF(t, f, verbCFSmoke)
	if code != 0 {
		t.Fatalf("cf.smoke exited %d: %q", code, got.steps())
	}
}

func TestCFSmokeFailsAndStillDeletesItsOrg(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name  string
		setup func(t *testing.T, f *cfFake)
		want  string
	}{
		{"push fails", func(t *testing.T, f *cfFake) {
			t.Helper()
			f.write(t, "fail-cf-push", "")
		}, "cf push exited 1"},
		{"wrong page", func(_ *testing.T, f *cfFake) { f.srv.appBody = "hello" }, "did not answer with its page"},
		{"no route", func(t *testing.T, f *cfFake) {
			t.Helper()
			f.write(t, "routes.json", `{"resources":[]}`)
		}, "lists no route"},
		{"no fingerprint", func(t *testing.T, f *cfFake) {
			t.Helper()
			f.write(t, "root.json", `{"links":{}}`)
		}, "no host key fingerprint"},
		{"host key mismatch", func(t *testing.T, f *cfFake) {
			t.Helper()
			f.write(t, "root.json", `{"links":{"app_ssh":{"meta":{"host_key_fingerprint":"`+strings.Repeat("A", 43)+`="}}}}`)
		}, "ssh into the app through HAProxy failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := cfFakeWith(t)
			c.setup(t, f)

			code, got := runCF(t, f, verbCFCreate)
			wantRefused(t, code, got, cfStepSmoke, blocenv.CodeCFSmokeFailed)

			if msg := got.finished(cfStepSmoke).Message; !strings.Contains(msg, c.want) {
				t.Errorf("smoke-test finished %q, want %q", msg, c.want)
			}

			calls := f.cfCalls(t)
			if len(calls) == 0 || calls[len(calls)-1] != "delete-org "+testCFOrg+" -f" {
				t.Errorf("cf calls %q, want the org deleted last", calls)
			}
		})
	}
}

func TestCFSmokeFailsWhenItsOrgCannotBeDeleted(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.write(t, "fail-cf-delete-org", "")

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, cfStepSmoke, blocenv.CodeCFSmokeFailed)

	if msg := got.finished(cfStepSmoke).Message; !strings.Contains(msg, "org "+testCFOrg+" is left on CF") {
		t.Errorf("smoke-test finished %q", msg)
	}
}

// cfManifest is the deployment manifest that bosh manifest --json prints,
// with the named instance groups as errands and the rest as long-running.
func cfManifest(errands []string, longRunning []string) string {
	var b strings.Builder

	b.WriteString("name: " + testCFDeploy + "\\ninstance_groups:\\n")

	for _, n := range longRunning {
		b.WriteString("- name: " + n + "\\n  instances: 1\\n")
	}

	for _, n := range errands {
		b.WriteString("- name: " + n + "\\n  lifecycle: errand\\n  instances: 1\\n")
	}

	return `{"Tables":null,"Blocks":["` + b.String() + `"]}`
}

func TestCFGateLeavesErrandsOut(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.write(t, "instances.json", rows(
		`{"instance":"api/0","process":"","process_state":"running"}`,
		`{"instance":"rotate-cc-database-key/97fbc363","process":"","process_state":""}`,
		`{"instance":"smoke-tests/e51f4558","process":"","process_state":""}`,
	))
	f.write(t, "manifest.json", cfManifest([]string{"rotate-cc-database-key", "smoke-tests"}, []string{"api"}))

	code, got := runCF(t, f, verbCFCreate)
	if code != 0 {
		t.Fatalf("a gate with only errands down exited %d: %v", code, got.steps())
	}

	if _, err := os.Stat(f.gateMarker()); err != nil {
		t.Errorf("the passed gate left no marker: %v", err)
	}
}

func TestCFGateStillRefusesADownInstanceBesideErrands(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.write(t, "instances.json", rows(
		`{"instance":"api/0","process":"","process_state":"running"}`,
		`{"instance":"uaa/0","process":"","process_state":""}`,
		`{"instance":"smoke-tests/e51f4558","process":"","process_state":""}`,
	))
	f.write(t, "manifest.json", cfManifest([]string{"smoke-tests"}, []string{"api", "uaa"}))

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, cfStepGate, blocenv.CodeCFGateFailed)

	if msg := got.finished(cfStepGate).Message; !strings.Contains(msg, "1 of 2 instances and processes of "+testCFDeploy+" are not running: uaa/0") {
		t.Errorf("gate-ready finished %q", msg)
	}
}

func TestCFGateRefuses(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name  string
		setup func(t *testing.T, f *cfFake)
		want  string
	}{
		{"a stopped process", func(t *testing.T, f *cfFake) {
			t.Helper()
			f.write(t, "instances.json", rows(
				`{"instance":"api/0","process":"","process_state":"running"}`,
				`{"instance":"uaa/0","process":"uaa","process_state":"failing"}`,
			))
		}, "1 of 2 instances and processes of " + testCFDeploy + " are not running: uaa/0 uaa is failing"},
		{"no instances", func(t *testing.T, f *cfFake) {
			t.Helper()
			f.write(t, "instances.json", rows())
		}, "lists no instances"},
		{"a failing API", func(_ *testing.T, f *cfFake) { f.srv.apiCode = http.StatusBadGateway }, "the CF API at https://api." + testCFSystem},
		{"an unhealthy UAA", func(_ *testing.T, f *cfFake) { f.srv.uaaBody = "starting" }, "UAA at https://uaa." + testCFSystem},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := cfFakeWith(t)
			c.setup(t, f)

			code, got := runCF(t, f, verbCFCreate)
			wantRefused(t, code, got, cfStepGate, blocenv.CodeCFGateFailed)

			if msg := got.finished(cfStepGate).Message; !strings.Contains(msg, c.want) {
				t.Errorf("gate-ready finished %q, want %q", msg, c.want)
			}

			if _, err := os.Stat(f.gateMarker()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a failed gate left its marker: %v", err)
			}
		})
	}
}

func TestCFSmokeCancelDeletesItsOrg(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.write(t, "push-waits", "")

	j, buf := newTestJob(t)

	done := make(chan error, 1)

	go func() {
		_, err := f.c.create(t.Context(), j)
		done <- err
	}()

	deadline := time.Now().Add(20 * time.Second)
	for !exists(f.out, "push-started") {
		select {
		case err := <-done:
			t.Fatalf("create ended before its push: %v; records %q", err, buf.String())
		case <-time.After(10 * time.Millisecond):
		}

		if time.Now().After(deadline) {
			t.Fatal("the push never started")
		}
	}

	j.cancel()

	err := <-done
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("create = %v, want a cancel", err)
	}

	must(t, j.runUndo(t.Context(), 5*time.Second))

	calls := f.cfCalls(t)
	if calls[len(calls)-1] != "delete-org "+testCFOrg+" -f" {
		t.Errorf("cf calls %q, want the undo to delete the org", calls)
	}

	got := mgmtRecordsOf(t, buf)
	if !slices.Contains(got.logs, "stderr: the cancel interrupted cf push") {
		t.Errorf("logs %q lack the interrupted push", got.logs)
	}

	if _, err := os.Stat(filepath.Join(filepath.Dir(f.gateMarker()), "cf-home")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the undo left the run's CF_HOME: %v", err)
	}
}

// cf.update rolls a changed env or kit onto a CF that was built and
// checked, through the same steps cf.create runs.
func TestCFUpdateRedeploysABuiltAndCheckedCF(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)

	code, got := runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if !slices.Equal(got.steps(), []string{
		"step_started render", "step_finished render succeeded",
		"step_started preflight", "step_finished preflight succeeded",
		"step_started dns-aliases", "step_finished dns-aliases succeeded",
		"step_started add-secrets", "step_finished add-secrets succeeded",
		"step_started deploy", "step_finished deploy succeeded",
		"step_started login", "step_finished login succeeded",
		"step_started smoke-test", "step_finished smoke-test succeeded",
		"step_started gate-ready", "step_finished gate-ready succeeded",
	}) {
		t.Errorf("steps %q", got.steps())
	}

	if calls := f.calls(t); !slices.Equal(calls, []string{
		"bosh deployments --json", "bosh configs --json", "bosh stemcells --json",
		cfDNSAliasesReleases, cfDNSAliasesUploadRelease, cfDNSAliasesList, cfDNSAliasesUpload,
		"add-secrets", "deploy --yes --redact", "do login -y", "bosh instances --ps --json",
	}) {
		t.Errorf("genesis calls %q", calls)
	}

	if _, err := os.Stat(f.gateMarker()); err != nil {
		t.Errorf("no gate marker after the update: %v", err)
	}
}

// The update renders the env file again, so a changed kit reaches the
// deploy.
func TestCFUpdateWritesTheEnvFileAgain(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)

	env := filepath.Join(f.repos, "cf", testBlocBloc+"-ocf.yml")

	before, err := os.ReadFile(env)
	must(t, err)

	f.useDevKit()
	writeCFDevKit(t, f, fitCFKit())

	code, got := runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	after, err := os.ReadFile(env)
	must(t, err)

	if string(after) == string(before) {
		t.Error("the update left the env file as it was")
	}

	if !slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("genesis calls %q lack the deploy", f.calls(t))
	}
}

func TestCFUpdateRefusesWhenNoCFExists(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)

	code, got := runCF(t, f, verbCFUpdate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFMissing)

	if calls := f.calls(t); !slices.Equal(calls, []string{"bosh deployments --json"}) {
		t.Errorf("genesis calls %q", calls)
	}

	if _, err := os.Stat(f.gateMarker()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused update left a gate marker: %v", err)
	}
}

// A CF that never finished a deploy is the create verb's to finish, so the
// update refuses it too. The director holds no manifest of it.
func TestCFUpdateRefusesACFThatNeverFinishedADeploy(t *testing.T) {
	t.Parallel()

	for name, manifest := range map[string]string{
		"no block":    `{"Tables":null,"Blocks":null,"Lines":["Succeeded"]}`,
		"empty block": `{"Tables":null,"Blocks":[""]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := cfFakeWith(t)
			f.cfDeployed(t, false)
			f.write(t, "manifest.json", manifest)

			code, got := runCF(t, f, verbCFUpdate)
			wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFMissing)

			if exists(f.cfState(), updatePendingFile) || slices.Contains(f.calls(t), "deploy --yes --redact") {
				t.Error("the refused update started")
			}
		})
	}
}

// A host that lost its state updates a CF that the director's manifest proves
// finished, and has its records back once the gate passes. The manifest can
// hold credentials, so none of it reaches the job.
func TestCFUpdateTakesACFTheDirectorSaysIsFinished(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, false)
	f.write(t, "manifest.json", cfManifest([]string{"smoke-tests"}, []string{"planted-group"}))

	code, got := runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "no record of building CF") {
		t.Errorf("the preflight does not say what it went by: %q", msg)
	}

	if !exists(f.cfState(), "gate-passed") || exists(f.cfState(), updatePendingFile) {
		t.Error("the update did not leave the records of a CF that passed its gate")
	}

	if strings.Contains(strings.Join(got.logs, "\n"), "planted-group") {
		t.Error("the job's log holds the manifest")
	}
}

// A create that has not finished has its own record, so the director is not
// asked and create goes on with it.
func TestCFUpdateLeavesAnUnfinishedCreateToCreate(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, false)
	recordStarted(t, f.cfState(), verbCFCreate, testCFDeploy)
	f.write(t, "manifest.json", cfManifest(nil, []string{"api"}))

	code, got := runCF(t, f, verbCFUpdate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFMissing)
}

func TestCFUpdateStopsWhenTheManifestCannotBeRead(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, false)
	f.write(t, "manifest.json", "no json")

	code, got := runCF(t, f, verbCFUpdate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFPreflightFailed)
}

// An update that its preflight refuses has changed nothing, so the CF it
// would have updated keeps its gate, and the update runs once the host
// has what it lacked.
func TestCFUpdateRefusedInThePreflightKeepsTheGate(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)

	cli := filepath.Join(f.bin, "cf")
	must(t, os.Rename(cli, cli+".aside"))

	code, got := runCF(t, f, verbCFUpdate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFPreflightFailed)

	if _, err := os.Stat(f.gateMarker()); err != nil {
		t.Fatalf("the refused update removed the gate marker: %v", err)
	}

	must(t, os.Rename(cli+".aside", cli))

	code, got = runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if _, err := os.Stat(f.gateMarker()); err != nil {
		t.Errorf("no gate marker after the update: %v", err)
	}
}

// An update whose deploy fails leaves CF without its gate, and running the
// update again finishes it.
func TestCFUpdateRerunFinishesAFailedUpdate(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)
	f.write(t, "fail-deploy", "")

	code, got := runCF(t, f, verbCFUpdate)
	wantRefused(t, code, got, cfStepDeploy, blocenv.CodeCFDeployFailed)

	if _, err := os.Stat(f.gateMarker()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the failed update left the gate marker: %v", err)
	}

	must(t, os.Remove(filepath.Join(f.out, "fail-deploy")))
	must(t, os.Remove(filepath.Join(f.out, "calls")))

	code, got = runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if !slices.Contains(f.calls(t), "deploy --yes --redact") {
		t.Errorf("genesis calls %q lack the deploy", f.calls(t))
	}

	if _, err := os.Stat(f.gateMarker()); err != nil {
		t.Errorf("no gate marker after the update: %v", err)
	}

	if _, err := os.Stat(filepath.Join(filepath.Dir(f.gateMarker()), "update-pending")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the finished update left its record: %v", err)
	}

	// With the update finished, create refuses CF as it always has.
	code, got = runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFExists)
}
