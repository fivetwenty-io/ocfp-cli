//go:build unix

package jobexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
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

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
)

// stratosFakeCF is a stand-in for the cf CLI for the Stratos verb. It
// records each call in cf-calls, fails unless the edge and the run's
// CF_HOME are set, and fails a command when fail-cf-<command> exists. A
// security group exists when sg-exists does, and a create or update of
// one copies its rules to sg-<group>.json. The CF API's answers come from
// the files key-list.json, key-details.json, apps.json, and stats.json,
// and its list of the console's database from db-1.json, db-2.json, and
// db-3.json in turn, each read once, then from db.json, and with none of
// them, an empty list.
const stratosFakeCF = `#!/bin/sh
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
space)
	echo space-guid-1
	;;
service)
	echo db-guid-1
	;;
security-group)
	[ -f "$out/sg-exists" ] || { echo "Security group stratos-db not found" >&2; exit 1; }
	echo "stratos-db"
	;;
create-security-group|update-security-group)
	cp "$3" "$out/sg-$2.json"
	echo "cf $cmd ok"
	;;
curl)
	case "$2" in
	/v3/service_instances*)
		for n in 1 2 3; do
			if [ -f "$out/db-$n.json" ]; then
				cat "$out/db-$n.json"
				rm -f "$out/db-$n.json"
				exit 0
			fi
		done
		if [ -f "$out/db.json" ]; then cat "$out/db.json"; else echo '{"resources":[]}'; fi
		;;
	/v3/service_credential_bindings/*/details) cat "$out/key-details.json" ;;
	/v3/service_credential_bindings*) cat "$out/key-list.json" ;;
	/v3/apps/*/processes/web/stats) cat "$out/stats.json" ;;
	/v3/apps*) cat "$out/apps.json" ;;
	*) echo '{}' ;;
	esac
	;;
*)
	echo "cf $cmd ok"
	;;
esac
`

// stratosFakeGenesis is a stand-in for genesis for the Stratos verb. The
// login addon logs the run's CF_HOME in, and the Stratos addon checks the
// release it is given and prints, as the kit's addon does, the console's
// info after the push, with the admin password and the client secret in
// it, on both streams.
const stratosFakeGenesis = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
env="$1"
shift
printf '%s\n' "$*" >> "$out/calls"
[ -n "${HTTPS_PROXY:-}" ] && printf '%s\n' "$*" >> "$out/proxied"
` + fakeGenesisVaultCheck + `
[ "$1" = do ] || { echo "$1 for $env"; exit 0; }
[ -n "${CF_HOME:-}" ] || { echo "no CF_HOME" >&2; exit 4; }
case "$2" in
login)
	: > "$CF_HOME/logged-in"
	echo "logged in to the CF of $env"
	;;
stratos)
	if [ -f "$out/fail-stratos" ]; then
		echo "Failed to deploy Stratos: push failed" >&2
		exit 4
	fi
	file=""
	while [ $# -gt 0 ]; do
		[ "$1" = --file ] && file="$2"
		shift
	done
	[ -f "$file" ] || { echo "no release at $file" >&2; exit 4; }
	echo "Deploying Stratos application..."
	echo "Stratos deployment completed successfully!"
	printf 'Stratos UI Deployment: %s\nURL: https://console.apps\n' "$env"
	echo "  Admin Password: ` + testStratosAdminPW + `"
	printf '  Client Secret: %s' "` + testStratosClient + `" >&2
	;;
esac
`

// The Stratos values of the tests. The secrets must never reach the job's
// records.
const (
	testStratosHost    = "console." + testCFApps
	testStratosSystem  = "console." + testCFSystem
	testStratosAdminPW = "adminpw-Hq3Nf8Vb2"
	testStratosClient  = "clientsecret-Lm5Tr9Wx4"
	testStratosDBPW    = "dbpw-Ke7Ys2Qa6"
	testStratosExodus  = "exodussecret-Rv8Jd3Pn1"
	testStratosCIDR    = "192.0.2.128/26"
	testStratosDBList  = "curl /v3/service_instances?names=stratos-db&space_guids=space-guid-1"
)

// stratosTestVault is the CF bloc vault with what the Stratos verb reads:
// the console's name, CF's exodus, and the broker's subnet.
type stratosTestVault struct {
	cfTestVault

	stratos  string
	noClient bool
}

func (v stratosTestVault) GetAll(p string) (map[string]any, error) {
	switch p {
	case "secret/config/" + testBlocBloc + "/ocf/fqdns":
		m := cfTestFQDNs()
		if v.stratos != "" {
			m["stratos"] = v.stratos
		}

		return m, nil
	case "secret/exodus/" + testBlocBloc + "-ocf/cf":
		m := map[string]any{"stratos_secret": testStratosExodus}
		if !v.noClient {
			m["stratos_client"] = "stratos"
		}

		return m, nil
	case "secret/config/" + testBlocBloc + "/ocf/net/subnets/ocfp-1":
		return map[string]any{"cidr": testStratosCIDR}, nil
	}

	return v.cfTestVault.GetAll(p)
}

// stratosFake is the Stratos verb on a cfFake, with the console's page in
// process, a fake release, and the writes to the bloc's vault recorded.
type stratosFake struct {
	*cfFake

	s stratosDeploy
	v stratosTestVault

	mu        sync.Mutex
	console   int
	resolved  map[string][]string
	unrouted  string
	version   string
	downloads int
	release   []byte
	writes    []string
	written   map[string]any
	migrated  bool
	// markerErr fails every read of the marker.
	markerErr error
}

func stratosFakeWith(t *testing.T) *stratosFake {
	t.Helper()

	f := &stratosFake{
		cfFake: cfFakeWith(t), console: http.StatusOK, release: []byte("the stratos release"), migrated: true,
		version: `{"proxy_version":"` + stratosVersion + `","database_version":20250101000000}`,
	}
	f.v = stratosTestVault{cfTestVault: f.cfFake.v, stratos: testStratosHost}

	writeFake(t, filepath.Join(f.bin, "cf"), stratosFakeCF)
	writeFake(t, filepath.Join(f.bin, "genesis"), stratosFakeGenesis)

	for _, tool := range []string{"jq", "spruce", "unzip"} {
		writeFake(t, filepath.Join(f.bin, tool), "#!/bin/sh\n")
	}

	page := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != testStratosHost && r.Host != testStratosSystem {
			f.srv.ServeHTTP(w, r)

			return
		}

		f.mu.Lock()
		code, version, unrouted := f.console, f.version, f.unrouted
		f.mu.Unlock()

		switch {
		case r.Host == unrouted:
			// The router has no route for the name.
			http.NotFound(w, r)
		case code != http.StatusOK:
			w.WriteHeader(code)
		case r.URL.Path == "/pp/v1/version":
			_, _ = io.WriteString(w, version)
		default:
			_, _ = io.WriteString(w, "<title>Stratos</title>")
		}
	}))
	t.Cleanup(page.Close)

	c := f.c
	c.inputs = func(bloc string) (blocenv.Inputs, error) {
		in, err := f.d.inputs(bloc)
		in.Vault = f.v

		return in, err
	}
	c.migrated = func(string) (bool, error) {
		f.mu.Lock()
		defer f.mu.Unlock()

		return f.migrated, f.markerErr
	}
	c.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != net.JoinHostPort(testCFHAProxy, "443") {
			return f.c.dial(ctx, network, addr)
		}

		return (&net.Dialer{}).DialContext(ctx, network, page.Listener.Addr().String())
	}

	sum := sha256.Sum256(f.release)

	f.s = stratosDeploy{
		cfDeploy: c,
		download: func(_ context.Context, url string, w io.Writer) error {
			f.mu.Lock()
			defer f.mu.Unlock()

			if url != "https://example.test/stratos.zip" {
				return errors.New("the job asked for another release")
			}

			f.downloads++

			_, err := w.Write(f.release)

			return err
		},
		writeVault: func(bloc, p string, data map[string]any) error {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.writes = append(f.writes, bloc+" "+p)
			f.written = maps.Clone(data)

			return nil
		},
		zipURL:    "https://example.test/stratos.zip",
		zipSHA256: hex.EncodeToString(sum[:]),
		dbTries:   3,
		dbPause:   time.Millisecond,
		lookup: func(_ context.Context, host string) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			if addrs, ok := f.resolved[host]; ok {
				return addrs, nil
			}

			if strings.HasSuffix(host, "."+testCFSystem) {
				return []string{testCFHAProxy}, nil
			}

			return nil, errors.New("no such host")
		},
	}

	f.write(t, "key-list.json", `{"resources":[{"guid":"key-guid-1"}]}`)
	f.write(t, "key-details.json", `{"credentials":{"hostname":"192.0.2.140","host":"192.0.2.140","port":5432,"username":"stratos","password":"`+testStratosDBPW+`","db_name":"postgres"}}`)
	f.write(t, "apps.json", `{"resources":[{"guid":"stratos-app-1","state":"STARTED"}]}`)
	f.write(t, "stats.json", `{"resources":[{"state":"RUNNING"},{"state":"RUNNING"}]}`)

	f.ready(t)

	return f
}

// ready writes the markers of CF and Blacksmith past their gates. The
// verb needs no ingress marker: it checks the console's names itself.
func (f *stratosFake) ready(t *testing.T) {
	t.Helper()

	for _, m := range []string{
		f.gateMarker(),
		filepath.Join(f.state, servicesState, testBlocBloc+"-ocf", "blacksmith.passed"),
	} {
		must(t, os.MkdirAll(filepath.Dir(m), 0o700))
		must(t, os.WriteFile(m, []byte("passed\n"), 0o600))
	}
}

func (f *stratosFake) marker() string {
	return filepath.Join(f.state, stratosState, testBlocBloc+"-ocf", "gate-passed")
}

// runStratos runs the verb, checks that its records hold no secret, and
// returns its exit code and records.
func runStratos(t *testing.T, f *stratosFake) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.s.run(t.Context(), j)
	if err != nil {
		t.Fatalf("%s = %d, %v", verbStratosDeploy, code, err)
	}

	for _, s := range []string{testStratosAdminPW, testStratosClient, testStratosDBPW, testStratosExodus, testCFSecret} {
		if bytes.Contains(buf.Bytes(), []byte(s)) {
			t.Errorf("the job's records hold a secret value: %q", buf.String())
		}
	}

	return code, mgmtRecordsOf(t, buf)
}

func TestStratosVerbIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbStratosDeploy]
	if !ok || v.cancelBudget != cfBudget || v.run == nil {
		t.Errorf("verb %s is %+v, %v", verbStratosDeploy, v, ok)
	}
}

// TestStratosFetchesTheV3Release checks that the host's verb fetches a
// Stratos that reads CF's v3 API, since CF has no v2 API, under the CF
// bundle's own asset name and the digest GitHub publishes for it.
func TestStratosFetchesTheV3Release(t *testing.T) {
	t.Parallel()

	s := hostStratosDeploy()

	const want = "https://github.com/cloudfoundry/stratos/releases/download/v5.5.3/stratos-cf-v5.5.3.zip"
	if s.zipURL != want {
		t.Errorf("the release is %s, want %s", s.zipURL, want)
	}

	if s.zipSHA256 != "ffae915e9f6e9fc627631d2aa12bdc50fd078e42a8d0434043d308e6f3bc85b3" {
		t.Errorf("the release's digest is %s", s.zipSHA256)
	}
}

func TestStratosDeploysTheConsoleWithItsDatabase(t *testing.T) {
	t.Parallel()

	f := stratosFakeWith(t)

	code, got := runStratos(t, f)
	if code != 0 {
		t.Fatalf("exit %d, records %+v", code, got)
	}

	want := stepsOf(blocStepRender, blocStepPreflight, stratosStepDeploy, stratosStepVerify, stratosStepGate)
	if !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q, want %q", got.steps(), want)
	}

	sg := filepath.Join(f.state, stratosState, testBlocBloc+"-ocf", "stratos-db.json")

	wantCF := []string{
		"target",
		"create-space stratos -o system",
		"target -o system -s stratos",
		"space stratos --guid",
		"security-group stratos-db",
		"create-security-group stratos-db " + sg,
		"bind-security-group stratos-db system --space stratos --lifecycle running",
		"security-group stratos-cf",
		"create-security-group stratos-cf " + filepath.Join(f.state, stratosState, testBlocBloc+"-ocf", "stratos-cf.json"),
		"bind-security-group stratos-cf system --space stratos --lifecycle running",
		"bind-security-group stratos-cf system --space stratos --lifecycle staging",
		testStratosDBList,
		"create-service postgresql standalone stratos-db --wait",
		"service stratos-db --guid",
		"create-service-key stratos-db stratos-db-key --wait",
		"curl /v3/service_credential_bindings?type=key&names=stratos-db-key&service_instance_guids=db-guid-1",
		"curl /v3/service_credential_bindings/key-guid-1/details",
		"curl /v3/apps?names=apps&space_guids=space-guid-1",
		"curl /v3/apps/stratos-app-1/processes/web/stats",
	}
	if calls := f.lines(t, "cf-calls"); !slices.Equal(calls, wantCF) {
		t.Errorf("cf calls\n%q\nwant\n%q", calls, wantCF)
	}

	if !slices.Contains(got.logs, "stdout: the console's database stratos-db does not exist yet, so the job creates it") {
		t.Errorf("logs %q do not say the database was created", got.logs)
	}

	rules, err := os.ReadFile(filepath.Join(f.out, "sg-stratos-db.json")) //nolint:gosec // the test's own file
	must(t, err)

	if !strings.Contains(string(rules), `"destination":"`+testStratosCIDR+`"`) || !strings.Contains(string(rules), `"ports":"5432"`) {
		t.Errorf("security group rules %s", rules)
	}

	zip := filepath.Join(f.state, stratosState, testBlocBloc+"-ocf", stratosZipName)
	addon := "do stratos deploy --force --version " + stratosVersion + " --file " + zip

	if !slices.Contains(f.lines(t, "proxied"), addon) {
		t.Errorf("genesis calls through the edge %q lack %q", f.lines(t, "proxied"), addon)
	}

	wantWrite := []string{testBlocBloc + " secret/" + strings.ReplaceAll(testBlocBloc, "-", "/") + "/ocf/cf/stratos/db/stratos"}
	if !slices.Equal(f.writes, wantWrite) {
		t.Errorf("vault writes %q, want %q", f.writes, wantWrite)
	}

	wantConn := map[string]any{"scheme": "postgres", "hostname": "192.0.2.140", "port": "5432", "username": "stratos", "password": testStratosDBPW, "database": "postgres"}
	if !maps.Equal(f.written, wantConn) {
		t.Errorf("the connection written is not the key's (keys %q)", slices.Sorted(maps.Keys(f.written)))
	}

	if !exists(filepath.Dir(f.marker()), "gate-passed") {
		t.Error("no gate marker")
	}

	if !slices.Contains(got.logs, "stdout: Stratos deployment completed successfully!") || !slices.Contains(got.logs, "stdout: "+stratosWithheld(blocenv.StratosDBPath(testBlocBloc+"-ocf"))) {
		t.Errorf("logs %q lack the push and the withheld line", got.logs)
	}

	for _, l := range got.logs {
		if strings.Contains(l, "Stratos UI Deployment") || strings.Contains(l, "Admin Password") || strings.Contains(l, "Client Secret") {
			t.Errorf("the job logged the console's info: %q", l)
		}
	}

	if !slices.Contains(got.progressOf(stratosStepGate), "stratos_url=https://"+testStratosSystem+"/") {
		t.Errorf("gate progress %q lacks the console's address", got.progressOf(stratosStepGate))
	}
}

// After Ingress, the bastion resolves the system domain to its own tailnet
// address, which forwards to HAProxy only what arrives over the tailnet,
// while the console's container resolves it to HAProxy through the bloc's
// bosh-dns aliases. The verb checks CF through HAProxy's static, and opens
// the console's egress to it on the CF API's port and app SSH's, wherever
// the bastion resolves the names.
func TestStratosReachesCFThroughHAProxyAfterIngress(t *testing.T) {
	t.Parallel()

	f := stratosFakeWith(t)

	const tailnet = "100.64.0.7"

	f.resolved = map[string][]string{"api." + testCFSystem: {tailnet}, "console." + testCFSystem: {tailnet}}

	code, got := runStratos(t, f)
	if code != 0 {
		t.Fatalf("exit %d, records %+v", code, got)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "through HAProxy at "+testCFHAProxy) {
		t.Errorf("the preflight's message %q does not name HAProxy's static", msg)
	}

	rules, err := os.ReadFile(filepath.Join(f.out, "sg-stratos-cf.json")) //nolint:gosec // the test's own file
	must(t, err)

	var opened []map[string]string
	must(t, json.Unmarshal(rules, &opened))

	if len(opened) != 1 || opened[0]["protocol"] != "tcp" || opened[0]["destination"] != testCFHAProxy || opened[0]["ports"] != "443,2222" {
		t.Errorf("the console's CF group rules %s", rules)
	}

	if strings.Contains(string(rules), tailnet) {
		t.Errorf("the console's CF group opens the bastion's tailnet address: %s", rules)
	}
}

func TestStratosUpdatesTheSecurityGroupAndKeepsTheRelease(t *testing.T) {
	t.Parallel()

	f := stratosFakeWith(t)

	code, _ := runStratos(t, f)
	if code != 0 {
		t.Fatalf("first run exit %d", code)
	}

	// A console that no longer answers is deployed again, over the release
	// the first run kept.
	f.write(t, "sg-exists", "")
	must(t, os.Remove(filepath.Join(f.out, "cf-calls")))

	j, buf := newTestJob(t)

	f.mu.Lock()
	f.console = http.StatusBadGateway
	f.mu.Unlock()

	code, err := f.s.run(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}

	got := mgmtRecordsOf(t, buf)
	wantRefused(t, code, got, stratosStepVerify, blocenv.CodeStratosVerifyFailed)

	if f.downloads != 1 {
		t.Errorf("the release was downloaded %d times", f.downloads)
	}

	for _, g := range []string{stratosDBGroup, "stratos-cf"} {
		if calls := f.lines(t, "cf-calls"); !slices.Contains(calls, "update-security-group "+g+" "+filepath.Join(f.state, stratosState, testBlocBloc+"-ocf", g+".json")) {
			t.Errorf("cf calls %q lack the update of the security group %s", calls, g)
		}
	}

	if exists(filepath.Dir(f.marker()), "gate-passed") {
		t.Error("the gate marker of the first run outlived a failed verify")
	}
}

func TestStratosRefusesAConsoleItAlreadyChecked(t *testing.T) {
	t.Parallel()

	f := stratosFakeWith(t)
	must(t, os.MkdirAll(filepath.Dir(f.marker()), 0o700))
	must(t, os.WriteFile(f.marker(), []byte("passed\n"), 0o600))

	code, got := runStratos(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeStratosExists)

	if f.lines(t, "cf-calls") != nil {
		t.Errorf("cf ran: %q", f.lines(t, "cf-calls"))
	}
}

func TestStratosRefusesANameUAACannotSendUsersTo(t *testing.T) {
	t.Parallel()

	for name, stratos := range map[string]string{"missing": "", "elsewhere": "stratos.ocf.test.example"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := stratosFakeWith(t)
			f.v.stratos = stratos

			code, got := runStratos(t, f)
			wantRefused(t, code, got, blocStepRender, blocenv.CodeStratosConfigMissing)
		})
	}
}

func TestStratosPreflightRefusesWhatTheConsoleNeeds(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		edit func(t *testing.T, f *stratosFake)
		code string
	}{
		"CF before its gate":    {func(t *testing.T, f *stratosFake) { must(t, os.Remove(f.gateMarker())) }, blocenv.CodeStratosCFNotReady},
		"CF without the client": {func(_ *testing.T, f *stratosFake) { f.v.noClient = true }, blocenv.CodeStratosCFNotReady},
		"Blacksmith before its step": {func(t *testing.T, f *stratosFake) {
			must(t, os.Remove(filepath.Join(f.state, servicesState, testBlocBloc+"-ocf", "blacksmith.passed")))
		}, blocenv.CodeStratosBrokerNotReady},
		"a CF API name that does not resolve": {func(_ *testing.T, f *stratosFake) {
			f.resolved = map[string][]string{"api." + testCFSystem: {}}
		}, blocenv.CodeStratosIngressNotReady},
		"a console name that does not resolve": {func(_ *testing.T, f *stratosFake) {
			f.resolved = map[string][]string{"console." + testCFSystem: {}}
		}, blocenv.CodeStratosIngressNotReady},
		"a CF API that does not answer": {func(_ *testing.T, f *stratosFake) {
			f.srv.mu.Lock()
			f.srv.apiCode = http.StatusBadGateway
			f.srv.mu.Unlock()
		}, blocenv.CodeStratosIngressNotReady},
		"an unmigrated vault":                  {func(_ *testing.T, f *stratosFake) { f.migrated = false }, blocenv.CodeStratosPreflightFailed},
		"a marker that cannot be read":         {func(_ *testing.T, f *stratosFake) { f.markerErr = errTestMarker }, blocenv.CodeVaultMarkerUnreadable},
		"no unzip":                             {func(t *testing.T, f *stratosFake) { must(t, os.Remove(filepath.Join(f.bin, "unzip"))) }, blocenv.CodeStratosPreflightFailed},
		"an OCF director that does not answer": {func(_ *testing.T, f *stratosFake) { f.answering = nil }, blocenv.CodeStratosPreflightFailed},
		"genesis acting on the env": {func(_ *testing.T, f *stratosFake) {
			f.procs = []mgmtProc{{pid: 4242, args: []string{"perl", "/usr/bin/genesis", testBlocBloc + "-ocf", "deploy"}}}
		}, blocenv.CodeStratosEnvBusy},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := stratosFakeWith(t)
			tc.edit(t, f)

			code, got := runStratos(t, f)
			wantRefused(t, code, got, blocStepPreflight, tc.code)

			if f.lines(t, "cf-calls") != nil || f.writes != nil {
				t.Errorf("the verb went on: cf %q, writes %q", f.lines(t, "cf-calls"), f.writes)
			}
		})
	}
}

// A CF deployed without the console's UAA client is healthy, and cf.create
// refuses a healthy CF, so the refusal points at the verb that deploys a
// change to it.
func TestStratosNamesTheUpdateForACFWithoutTheClient(t *testing.T) {
	t.Parallel()

	f := stratosFakeWith(t)
	f.v.noClient = true

	code, got := runStratos(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeStratosCFNotReady)

	msg := got.finished(blocStepPreflight).Message
	if !strings.Contains(msg, verbCFUpdate+" deploys it with the feature") || strings.Contains(msg, verbCFCreate) {
		t.Errorf("preflight said %q", msg)
	}
}

func TestStratosDeployRefusals(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		edit      func(t *testing.T, f *stratosFake)
		wrote     bool
		addonRuns bool
	}{
		// The login's own refusal takes the console's code.
		"a login that fails": {edit: func(t *testing.T, f *stratosFake) { f.write(t, "fail-cf-target", "") }},
		"no database":        {edit: func(t *testing.T, f *stratosFake) { f.write(t, "fail-cf-create-service", "") }},
		"a key without a password": {edit: func(t *testing.T, f *stratosFake) {
			f.write(t, "key-details.json", `{"credentials":{"hostname":"192.0.2.140","port":5432,"username":"stratos","db_name":"postgres"}}`)
		}},
		"a release that does not match its digest": {edit: func(_ *testing.T, f *stratosFake) { f.release = []byte("tampered") }, wrote: true},
		"an addon that fails":                      {edit: func(t *testing.T, f *stratosFake) { f.write(t, "fail-stratos", "") }, wrote: true, addonRuns: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := stratosFakeWith(t)
			tc.edit(t, f)

			code, got := runStratos(t, f)
			wantRefused(t, code, got, stratosStepDeploy, blocenv.CodeStratosDeployFailed)

			if (f.writes != nil) != tc.wrote {
				t.Errorf("vault writes %q", f.writes)
			}

			ran := slices.ContainsFunc(f.lines(t, "calls"), func(c string) bool { return strings.HasPrefix(c, "do stratos") })
			if ran != tc.addonRuns {
				t.Errorf("the addon ran: %v", ran)
			}

			if exists(filepath.Dir(f.marker()), "gate-passed") {
				t.Error("a gate marker after a failed deploy")
			}
		})
	}
}

// stratosDBInstance is the CF API's list of the console's database, with
// one instance whose last operation is op in state.
func stratosDBInstance(op, state string) string {
	return `{"resources":[{"guid":"db-guid-1","name":"stratos-db","last_operation":{"type":"` + op + `","state":"` + state + `"}}]}`
}

// TestStratosDatabaseRerunIsSafe checks that the deploy step looks at the
// console's database before it creates one, so a rerun reuses a database
// that was made, waits for one that is being made, and replaces one whose
// create failed, and says in the job's output which it found.
func TestStratosDatabaseRerunIsSafe(t *testing.T) {
	t.Parallel()

	const (
		create = "create-service postgresql standalone stratos-db --wait"
		del    = "delete-service stratos-db -f --wait"
	)

	for name, tc := range map[string]struct {
		lists []string
		calls []string
		logs  []string
	}{
		"none": {
			calls: []string{testStratosDBList, create},
			logs:  []string{"the console's database stratos-db does not exist yet, so the job creates it"},
		},
		"made": {
			lists: []string{stratosDBInstance("create", "succeeded")},
			calls: []string{testStratosDBList},
			logs:  []string{"the console's database stratos-db exists, and its last create succeeded, so the job reuses it"},
		},
		"a failed create": {
			lists: []string{stratosDBInstance("create", "failed")},
			calls: []string{testStratosDBList, del, testStratosDBList, create},
			logs: []string{
				"the console's database stratos-db exists, but its create failed, so the job deletes it, waits for the delete, and creates it again",
				"the console's database stratos-db does not exist yet, so the job creates it",
			},
		},
		"a create in progress": {
			lists: []string{stratosDBInstance("create", "in progress"), stratosDBInstance("create", "in progress"), stratosDBInstance("create", "succeeded")},
			calls: []string{testStratosDBList, testStratosDBList, testStratosDBList},
			logs: []string{
				"the console's database stratos-db has a create in progress, so the job waits for it to finish",
				"the console's database stratos-db exists, and its last create succeeded, so the job reuses it",
			},
		},
		"a create in progress that fails": {
			lists: []string{stratosDBInstance("create", "initial"), stratosDBInstance("create", "failed")},
			calls: []string{testStratosDBList, testStratosDBList, del, testStratosDBList, create},
			logs: []string{
				"the console's database stratos-db has a create in progress, so the job waits for it to finish",
				"the console's database stratos-db exists, but its create failed, so the job deletes it, waits for the delete, and creates it again",
			},
		},
		"a delete in progress": {
			lists: []string{stratosDBInstance("delete", "in progress")},
			calls: []string{testStratosDBList, testStratosDBList, create},
			logs: []string{
				"the console's database stratos-db has a delete in progress, so the job waits for it to finish",
				"the console's database stratos-db does not exist yet, so the job creates it",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := stratosFakeWith(t)
			for i, list := range tc.lists {
				f.write(t, "db-"+string(rune('1'+i))+".json", list)
			}

			if len(tc.lists) > 0 && strings.Contains(tc.lists[len(tc.lists)-1], `"succeeded"`) {
				f.write(t, "db.json", tc.lists[len(tc.lists)-1])
			}

			code, got := runStratos(t, f)
			if code != 0 {
				t.Fatalf("exit %d, records %+v", code, got)
			}

			if calls := stratosDBCalls(f.lines(t, "cf-calls")); !slices.Equal(calls, tc.calls) {
				t.Errorf("database calls\n%q\nwant\n%q", calls, tc.calls)
			}

			for _, l := range tc.logs {
				if !slices.Contains(got.logs, "stdout: "+l) {
					t.Errorf("logs %q lack %q", got.logs, l)
				}
			}

			if !slices.Contains(f.lines(t, "cf-calls"), "create-service-key stratos-db stratos-db-key --wait") {
				t.Error("no key to the database")
			}
		})
	}
}

// TestStratosDatabaseRefusals checks that the deploy step refuses a
// database it cannot make safe, and makes none in its place.
func TestStratosDatabaseRefusals(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		db     string
		reason string
	}{
		"still in progress":  {db: stratosDBInstance("create", "in progress"), reason: "still has a create in progress"},
		"a failed delete":    {db: stratosDBInstance("delete", "failed"), reason: "its last delete failed"},
		"a failed update":    {db: stratosDBInstance("update", "failed"), reason: "its last update failed"},
		"an unreadable list": {db: `{"resources":`, reason: "cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := stratosFakeWith(t)
			f.write(t, "db.json", tc.db)

			code, got := runStratos(t, f)
			wantRefused(t, code, got, stratosStepDeploy, blocenv.CodeStratosDeployFailed)

			if fin := got.finished(stratosStepDeploy); !strings.Contains(fin.Message, tc.reason) {
				t.Errorf("the refusal %q does not say %q", fin.Message, tc.reason)
			}

			for _, c := range stratosDBCalls(f.lines(t, "cf-calls")) {
				if c != testStratosDBList {
					t.Errorf("ran cf %s on a database it refused", c)
				}
			}
		})
	}
}

// stratosDBCalls are the cf calls among calls that read, create, or delete
// the console's database.
func stratosDBCalls(calls []string) []string {
	var out []string

	for _, c := range calls {
		if c == testStratosDBList || strings.HasPrefix(c, "create-service ") || strings.HasPrefix(c, "delete-service ") {
			out = append(out, c)
		}
	}

	return out
}

// TestStratosVerifyRefusesAConsoleThatIsNotWhole checks that the verify
// step asks for the console on both of its names, and for its backend's
// release and database, and not only for a page.
func TestStratosVerifyRefusesAConsoleThatIsNotWhole(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		edit func(f *stratosFake)
		want string
	}{
		"no route on the system domain": {func(f *stratosFake) { f.unrouted = testStratosSystem }, "https://" + testStratosSystem + "/ answered 404"},
		"no route on the apps domain":   {func(f *stratosFake) { f.unrouted = testStratosHost }, "https://" + testStratosHost + "/ answered 404"},
		"an older release": {func(f *stratosFake) {
			f.version = `{"proxy_version":"4.9.2","database_version":20250101000000}`
		}, "reports the release 4.9.2, not " + stratosVersion},
		"no database schema": {func(f *stratosFake) {
			f.version = `{"proxy_version":"` + stratosVersion + `","database_version":0}`
		}, "no database schema"},
		"no backend": {func(f *stratosFake) { f.version = "<html>" }, "reports no release"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := stratosFakeWith(t)
			f.mu.Lock()
			tc.edit(f)
			f.mu.Unlock()

			code, got := runStratos(t, f)
			wantRefused(t, code, got, stratosStepVerify, blocenv.CodeStratosVerifyFailed)

			if fin := got.finished(stratosStepVerify); !strings.Contains(fin.Message, tc.want) {
				t.Errorf("the verify's refusal %q lacks %q", fin.Message, tc.want)
			}

			if exists(filepath.Dir(f.marker()), "gate-passed") {
				t.Error("a gate marker after a failed verify")
			}
		})
	}
}

// TestStratosRedeploysAnOlderConsoleItChecked checks that a console this
// verb checked under an older release is deployed again, not refused as
// one that exists.
func TestStratosRedeploysAnOlderConsoleItChecked(t *testing.T) {
	t.Parallel()

	f := stratosFakeWith(t)
	must(t, os.MkdirAll(filepath.Dir(f.marker()), 0o700))
	must(t, os.WriteFile(f.marker(), []byte("passed\n"), 0o600))

	f.mu.Lock()
	f.version = `{"proxy_version":"4.9.2","database_version":20250101000000}`
	f.mu.Unlock()

	j, buf := newTestJob(t)

	code, err := f.s.run(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}

	got := mgmtRecordsOf(t, buf)
	wantRefused(t, code, got, stratosStepVerify, blocenv.CodeStratosVerifyFailed)

	if !slices.ContainsFunc(f.lines(t, "calls"), func(c string) bool { return strings.HasPrefix(c, "do stratos deploy") }) {
		t.Errorf("the addon did not run: %q", f.lines(t, "calls"))
	}
}

func TestStratosGateRefusesAConsoleThatIsNotRunning(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(t *testing.T, f *stratosFake){
		"stopped": func(t *testing.T, f *stratosFake) {
			f.write(t, "apps.json", `{"resources":[{"guid":"stratos-app-1","state":"STOPPED"}]}`)
		},
		"crashing": func(t *testing.T, f *stratosFake) {
			f.write(t, "stats.json", `{"resources":[{"state":"RUNNING"},{"state":"CRASHED"}]}`)
		},
		"missing": func(t *testing.T, f *stratosFake) { f.write(t, "apps.json", `{"resources":[]}`) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := stratosFakeWith(t)
			edit(t, f)

			code, got := runStratos(t, f)
			wantRefused(t, code, got, stratosStepGate, blocenv.CodeStratosGateFailed)

			if exists(filepath.Dir(f.marker()), "gate-passed") {
				t.Error("a gate marker after a failed gate")
			}
		})
	}
}

// TestWithholdingLogCutsAtTheConsoleInfo checks the cut on both streams,
// for lines that arrive in pieces and a last line with no newline.
func TestWithholdingLogCutsAtTheConsoleInfo(t *testing.T) {
	t.Parallel()

	j, buf := newTestJob(t)
	l := &withholdingLog{j: j, note: stratosWithheld("secret/y/ocf/cf/stratos/db/stratos")}
	out, errs := l.stream("stdout"), l.stream("stderr")

	for _, w := range []struct {
		s *withholdingStream
		p string
	}{
		{out, "Deploying Stratos"},
		{out, " application...\n"},
		{errs, "a warning\n"},
		{out, "=====\nStratos UI Deployment: y-ocf\nAdmin Password: " + testStratosAdminPW + "\n"},
		{errs, "Client Secret: " + testStratosClient},
	} {
		if _, err := w.s.Write([]byte(w.p)); err != nil {
			t.Fatal(err)
		}
	}

	must(t, l.close())

	got := mgmtRecordsOf(t, buf).logs
	want := []string{"stdout: Deploying Stratos application...", "stderr: a warning", "stdout: =====", "stdout: " + l.note}

	if !slices.Equal(got, want) {
		t.Errorf("logs\n%q\nwant\n%q", got, want)
	}

	for _, part := range []string{"secret/y/ocf/cf/stratos/db/stratos", "scheme, hostname, port, username, password, and database", "UAA"} {
		if !strings.Contains(l.note, part) {
			t.Errorf("the withheld line %q does not name %q", l.note, part)
		}
	}
}

// TestStratosFilesNameNoClosedProduct keeps the closed product's name out
// of the Stratos verb.
func TestStratosFilesNameNoClosedProduct(t *testing.T) {
	t.Parallel()

	closed := "cos" + "mos"

	for _, name := range []string{"stratos.go", "stratos_unix_test.go", "../blocenv/codes_stratos.go"} {
		data, err := os.ReadFile(name) //nolint:gosec // the package's own files
		must(t, err)

		if strings.Contains(strings.ToLower(string(data)), closed) {
			t.Errorf("%s names the closed product", name)
		}
	}
}
