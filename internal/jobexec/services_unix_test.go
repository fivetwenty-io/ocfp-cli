//go:build unix

package jobexec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// servicesFakeGenesis is a stand-in for genesis in the services verbs'
// tests. It records each call as its repository and its arguments after the
// env's name, and each addon's proxy settings in addon-env. A deploy adds
// <env>-<repo> to the file listed, which bosh deployments lists, and copies
// deploy-vms-<repo> to what bosh vms answers in that repository. bosh
// manifest answers manifest-<repo>.json, or no manifest without it. Asked for
// a deployment by name, it fails with the director's word that there is none,
// or with the text of asked-<deployment>, and waits-<deployment> has it make
// the file asking and wait. A file
// fail-<repo>-<command> makes that command fail, and fail-<repo>-do-<addon>
// makes that addon fail. fetch-kit adds its repository and kit to fetches
// and puts the kit's tarball in the repository, unless fail-fetch-<repo>
// makes it fail with that file's text or fetch-nothing makes it put none.
const servicesFakeGenesis = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
env="$1"
shift
repo="$(basename "$PWD")"
if [ "$env" = fetch-kit ]; then
	printf '%s %s\n' "$repo" "$1" >> "$out/fetches"
	if [ -f "$out/fail-fetch-$repo" ]; then cat "$out/fail-fetch-$repo" >&2; exit 4; fi
	[ -f "$out/fetch-nothing" ] && exit 0
	mkdir -p .genesis/kits && : > ".genesis/kits/${1%/*}-${1#*/}.tar.gz"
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
printf '%s %s\n' "$repo" "$line" >> "$out/calls"
cmd="$1"
asked=""
if [ "$cmd" = bosh ]; then
	while :; do
		case "${2:-}" in
		--self) ;;
		--deployment=*) asked="${2#--deployment=}" ;;
		*) break ;;
		esac
		shift 2
		set -- bosh "$@"
	done
fi
if [ "$cmd" = do ]; then
	printf '%s %s proxy=%s none=%s home=%s\n' "$repo" "$2" "${HTTPS_PROXY:-}" "${NO_PROXY:-}" "${CF_HOME:-}" >> "$out/addon-env"
fi
if [ -f "$out/fail-$repo-$cmd" ] || { [ "$cmd" = bosh ] && [ -f "$out/fail-$repo-${2:-}" ]; }; then echo "genesis $cmd failed" >&2; exit 4; fi
case "$cmd" in
do)
	if [ -f "$out/fail-$repo-do-$2" ]; then echo "addon $2 failed" >&2; exit 4; fi
	echo "ran $2"
	;;
deploy)
	grep -qx "$env-$repo" "$out/listed" 2>/dev/null || echo "$env-$repo" >> "$out/listed"
	[ -f "$out/deploy-vms-$repo" ] && cp "$out/deploy-vms-$repo" "$out/vms-$repo.json"
	echo "deployed $env-$repo"
	;;
bosh)
	case "$2" in
	deployments)
		printf '{"Tables":[{"Rows":['
		sep=""
		if [ -f "$out/listed" ]; then
			while read -r d; do printf '%s{"name":"%s"}' "$sep" "$d"; sep=","; done < "$out/listed"
		fi
		printf ']}]}\n'
		;;
	vms)
		if [ -f "$out/vms-$repo.json" ]; then cat "$out/vms-$repo.json"; else echo '{"Tables":[{"Rows":[]}]}'; fi
		;;
	manifest)
		if [ -n "$asked" ]; then
			if [ -f "$out/waits-$asked" ]; then : > "$out/asking"; exec sleep 20; fi
			if [ -f "$out/asked-$asked" ]; then cat "$out/asked-$asked"; exit 1; fi
			cat <<JSON
{"Lines":["Finding deployment '$asked':\n Director responded with non-successful status code '404' response '{\"code\":70000,\"description\":\"Deployment '$asked' doesn't exist\"}\\n'"]}
JSON
			exit 1
		fi
		if [ -f "$out/manifest-$repo.json" ]; then cat "$out/manifest-$repo.json"; else echo '{"Tables":null,"Blocks":[""]}'; fi
		;;
	configs|config|releases)
		if [ -f "$out/$2.json" ]; then cat "$out/$2.json"; else echo '{"Tables":[{"Rows":[]}]}'; fi
		;;
	esac
	;;
esac
`

// The statics the test vault reserves for the services, and the directors'.
const (
	testSvcMgmtDirector = "192.0.2.4"
	testSvcOCFDirector  = "192.0.2.64"
	testSvcVaultHost    = "192.0.2.10"
	testSvcPassword     = "Zq7Wm2Kx9Lp4Rt6Vb8Nc1Hd3Jf5Gs0Ya"
)

// testSvcKits are the kit name and release each service's env file pins,
// whose tarballs the fake's repositories hold unless a test removes them.
var testSvcKits = map[string][2]string{ //nolint:gochecknoglobals // the test's fixed table
	"shield": {"shield", "2.3.0"}, "prometheus": {"prometheus", "3.0.1"}, "doomsday": {"doomsday", "1.1.0"},
	"concourse": {"concourse", "6.0.0"}, "jumpbox": {"jumpbox", "3.1.0"},
	"blacksmith": {"blacksmith", "1.6.5"}, "autoscaler": {"cf-app-autoscaler", "5.1.1"}, "scheduler": {"scheduler", "1.1.1"},
}

// testSvcStatics are each service's static in the test vault.
var testSvcStatics = map[string]string{ //nolint:gochecknoglobals // the test's fixed table
	"shield": "192.0.2.9", "prometheus": "192.0.2.8", "doomsday": "192.0.2.18",
	"concourse": "192.0.2.7", "jumpbox": "192.0.2.6", "blacksmith": "192.0.2.67",
}

// servicesTestVault is a bloc vault with what the services read, over the
// one the other bloc verbs read, and what the verbs write to it.
type servicesTestVault struct {
	mu    sync.Mutex
	paths map[string]map[string]any

	// unread fails every read of the path it names.
	unread string
}

func (v *servicesTestVault) GetAll(p string) (map[string]any, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	name := strings.TrimPrefix(p, "secret/config/"+testBlocBloc+"/")
	if v.unread != "" && name == v.unread {
		return nil, vault.ErrMountsDenied
	}

	if m, ok := v.paths[name]; ok {
		return m, nil
	}

	return testBlocVault{}.GetAll(p)
}

func (v *servicesTestVault) set(p string, m map[string]any) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if m == nil {
		delete(v.paths, p)

		return
	}

	v.paths[p] = m
}

// merge adds m's keys to the record at p, as a write to the bloc's vault
// keeps the keys it does not name.
func (v *servicesTestVault) merge(p string, m map[string]any) {
	v.mu.Lock()
	defer v.mu.Unlock()

	cur := maps.Clone(v.paths[p])
	if cur == nil {
		cur = map[string]any{}
	}

	maps.Copy(cur, m)
	v.paths[p] = cur
}

func newServicesTestVault() *servicesTestVault {
	blob := func(bucket string) map[string]any {
		return map[string]any{"mode": "external", "endpoint": "https://192.0.2.30:9000", "host": "192.0.2.30", "region": "us-east-1", "bucket": bucket}
	}
	creds := map[string]any{"access_key": "AKEXAMPLE", "secret_key": "SKEXAMPLE"}

	return &servicesTestVault{paths: map[string]map[string]any{
		"mgmt/net/subnets/ocfp-0/reserved-ips": {"shield_ip": "192.0.2.9", "prometheus_ip": "192.0.2.8", "concourse_ip": "192.0.2.7", "jumpbox_ip": "192.0.2.5"},
		"mgmt/net/subnets/ocfp-1/reserved-ips": {"doomsday_ip": "192.0.2.18", "jumpbox_ip": "192.0.2.6"},
		"mgmt/fqdns": {
			"shield": "shield.y.example.org", "prometheus": "prometheus.y.example.org", "grafana": "grafana.y.example.org",
			"alertmanager": "alertmanager.y.example.org", "concourse": "concourse.y.example.org",
		},
		"ocf/net/subnets/ocfp-0/reserved-ips": {"bosh_ip": testSvcOCFDirector, "haproxy_ip": "192.0.2.97"},
		"ocf/net/subnets/ocfp-1/reserved-ips": {"blacksmith_ip": "192.0.2.67", "available_0": "192.0.2.96", "available_1": "192.0.2.254"},
		"ocf/fqdns":                           {"blacksmith": "blacksmith.y.example.org", "system": "system.y.example.org", "apps": "apps.y.example.org"},
		"ocf/cf/blobstores/main":              {"mode": "local"},
		"mgmt/shield/blobstores/main":         blob(testBlocBloc + "-mgmt-shield"),
		"mgmt/shield/blobstores/main/creds":   creds,
		"ocf/shield/blobstores/main":          blob(testBlocBloc + "-ocf-shield"),
		"ocf/shield/blobstores/main/creds":    creds,
	}}
}

// servicesFake is either services verb against a deployments directory,
// state home, vault, and fake genesis of the test's own.
type servicesFake struct {
	s     servicesDeploy
	v     *servicesTestVault
	out   string
	repos string
	state string

	mu       sync.Mutex
	migrated bool
	// markerErr fails every read of the marker.
	markerErr error
	answers   []string
	procs     []mgmtProc
	caps      map[string][]string
	missing   []string
	asked     [][]string
	written   map[string]map[string]any
	commits   []string

	// devKits are the repositories whose kit is a linked checkout.
	devKits map[string]bool

	// shield is the SHIELD core the run registers its store with.
	shield *fakeShield

	// agentExcluded are the bloc's agent-excluded deployments.
	agentExcluded []string
}

func servicesFakeWith(t *testing.T) *servicesFake {
	t.Helper()

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin", "genesis")
	deployments := filepath.Join(dir, "deployments")
	out := filepath.Join(dir, "out")

	must(t, os.MkdirAll(filepath.Dir(bin), 0o700))
	writeFake(t, bin, servicesFakeGenesis)
	must(t, os.MkdirAll(out, 0o700))

	for _, r := range blocenv.ServiceRepos() {
		kit, ok := testSvcKits[r]
		if !ok {
			t.Fatalf("no kit pin for the %s service", r)
		}

		must(t, os.MkdirAll(filepath.Join(deployments, r, ".genesis", "kits"), 0o700))
		must(t, os.WriteFile(filepath.Join(deployments, r, ".genesis", "kits", kit[0]+"-"+kit[1]+".tar.gz"), nil, 0o600))
	}

	// The directors' own env files, which their verbs wrote.
	must(t, os.MkdirAll(filepath.Join(deployments, mgmtRepo), 0o700))

	for _, env := range []string{testBlocBloc + "-mgmt", testBlocBloc + "-ocf"} {
		must(t, os.WriteFile(filepath.Join(deployments, mgmtRepo, env+".yml"), nil, 0o600))
	}

	f := &servicesFake{
		v: newServicesTestVault(), out: out, repos: deployments, state: filepath.Join(dir, "state"),
		migrated: true, answers: []string{testSvcMgmtDirector, testSvcOCFDirector},
		caps: map[string][]string{}, written: map[string]map[string]any{},
	}

	for _, r := range blocenv.ServiceRepos() {
		ip := testSvcStatics[r]
		if ip == "" {
			ip = "192.0.2.200"
		}

		f.write(t, "deploy-vms-"+r, rows(fmt.Sprintf(`{"instance":"%s/0","process_state":"running","ips":"%s"}`, r, ip)))
	}

	for _, p := range approlePaths() {
		f.caps[p.path] = []string{"create", "read", "update", "delete", "list", "sudo"}
	}

	f.s = servicesDeploy{
		blocDeploy: blocDeploy{
			genesis: genesisRun{
				budget:      5 * time.Second,
				margin:      time.Second,
				lookPath:    func(name string) (string, error) { return filepath.Join(filepath.Dir(bin), name), nil },
				deployments: deployments,
				environ:     []string{"PATH=" + os.Getenv("PATH"), fakeOutEnv + "=" + out, VerbChildEnv + "=1", "HTTPS_PROXY=http://host-proxy:3128"},
				interrupter: interruptGenesisAlone,
			},
			stateHome: f.state,
			bloc:      func() (string, error) { return testBlocBloc, nil },
			probe: func(_ context.Context, addr string) bool {
				f.mu.Lock()
				defer f.mu.Unlock()

				return slices.Contains(f.answers, addr[:strings.LastIndex(addr, ":")])
			},
			procs: func() ([]mgmtProc, error) { return f.procs, nil },
			commit: func(_ context.Context, repo, file string) error {
				f.commits = append(f.commits, filepath.Base(repo)+"/"+file)

				return nil
			},
			self: os.Getpid(),
		},
		inputs: func(bloc string) (blocenv.ServicesInputs, error) {
			return blocenv.ServicesInputs{
				Inputs:  blocenv.Inputs{Bloc: bloc, Vault: f.v, Pins: mgmtenv.PVEPins(), Pools: testPools},
				DevKits: f.devKits, AgentExcludedDeployments: f.agentExcluded,
			}, nil
		},
		migrated:  func(string) (bool, error) { return f.migrated, f.markerErr },
		vaultAddr: func(string) (string, error) { return "https://" + testSvcVaultHost + ":8200", nil },
		missingBuckets: func(_ context.Context, _ artifacts.Endpoint, _ artifacts.Credentials, names []string) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.asked = append(f.asked, names)

			var out []string
			for _, n := range names {
				if slices.Contains(f.missing, n) {
					out = append(out, n)
				}
			}

			return out, nil
		},
		capabilities: func(_ context.Context, _ string, paths []string) (map[string][]string, error) {
			out := map[string][]string{}
			for _, p := range paths {
				out[p] = f.caps[p]
			}

			return out, nil
		},
		writeSecret: func(_, p string, data map[string]any) error {
			f.mu.Lock()
			f.written[p] = data
			f.mu.Unlock()

			f.v.merge(strings.TrimPrefix(p, "secret/config/"+testBlocBloc+"/"), data)

			return nil
		},
		password: func() (string, error) { return testSvcPassword, nil },
	}

	f.useShield(newFakeShield(t))

	return f
}

func (f *servicesFake) write(t *testing.T, name, body string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(f.out, name), []byte(body), 0o600))
}

func (f *servicesFake) lines(t *testing.T, name string) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.out, name)) //nolint:gosec // the test's own file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	must(t, err)

	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// list makes the director list deployments, as if they were deployed.
func (f *servicesFake) list(t *testing.T, names ...string) {
	t.Helper()
	f.write(t, "listed", strings.Join(names, "\n")+"\n")
}

// cfReady leaves CF's gate marker and has the OCF director list CF.
func (f *servicesFake) cfReady(t *testing.T) {
	t.Helper()

	dir := filepath.Join(f.state, cfState, testBlocBloc+"-ocf")
	must(t, os.MkdirAll(dir, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "gate-passed"), []byte("x\n"), 0o600))
	must(t, os.MkdirAll(filepath.Join(f.repos, "cf", ".genesis"), 0o700))
	f.list(t, testBlocBloc+"-ocf-cf")
}

func (f *servicesFake) stateOf(env, name string) string {
	return filepath.Join(f.state, servicesState, env, name)
}

func runServices(t *testing.T, f *servicesFake, tier servicesTier) (int, mgmtRecords) {
	t.Helper()

	names := servicesMgmtNames
	if tier.ocf {
		names = servicesOCFNames
	}

	j, buf := newTestJob(t)

	code, err := f.s.create(t.Context(), tier, names, j)
	if err != nil {
		t.Fatalf("%s = %d, %v", tier.verb, code, err)
	}

	for _, s := range []string{testSvcPassword, "SKEXAMPLE", "AKEXAMPLE"} {
		if bytes.Contains(buf.Bytes(), []byte(s)) {
			t.Errorf("the job's records hold a secret value: %q", buf.String())
		}
	}

	return code, mgmtRecordsOf(t, buf)
}

func stepsOf(names ...string) []string {
	var out []string
	for _, n := range names {
		out = append(out, "step_started "+n, "step_finished "+n+" succeeded")
	}

	return out
}

func TestServicesVerbsAreRegistered(t *testing.T) {
	t.Parallel()

	for _, name := range []string{verbServicesMgmtCreate, verbServicesMgmtUpdate, verbServicesOCFCreate, verbServicesOCFUpdate} {
		v, ok := verbs[name]
		if !ok || v.cancelBudget != servicesBudget || v.run == nil {
			t.Errorf("verb %s is %+v, %v", name, v, ok)
		}
	}
}

func TestServicesMgmtCreateDeploysEachServiceAndGates(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repos, "shield", ".git"), 0o700))

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	// Only a repository that is a git checkout gets a commit.
	if !slices.Equal(f.commits, []string{"shield/" + testBlocBloc + "-mgmt.yml"}) {
		t.Errorf("commits %q", f.commits)
	}

	if want := stepsOf("render", "preflight", "shield", "prometheus", "doomsday", "concourse", "jumpbox", "gate"); !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q", got.steps())
	}

	deploy := strings.Join(servicesDeployArgs(), " ")

	asked := func(service string) string {
		return "bosh bosh --self --deployment=" + testSvcMgmt + "-" + service + " manifest --json"
	}

	want := []string{
		"bosh bosh --self deployments --json",
		asked("shield"), asked("prometheus"), asked("doomsday"), asked("concourse"), asked("jumpbox"),
		"shield add-secrets", "shield " + deploy, "shield do rc --yes", "shield bosh deployments --json", "shield bosh vms --json",
		"prometheus add-secrets", "prometheus " + deploy, "prometheus bosh deployments --json", "prometheus bosh vms --json",
		"doomsday do setup-approle --yes", "doomsday add-secrets", "doomsday " + deploy, "doomsday bosh deployments --json", "doomsday bosh vms --json",
		"concourse do setup-approle --yes", "concourse add-secrets", "concourse " + deploy, "concourse bosh deployments --json", "concourse bosh vms --json",
		"jumpbox add-secrets", "jumpbox " + deploy, "jumpbox bosh deployments --json", "jumpbox bosh vms --json",
		"shield bosh deployments --json",
	}
	if calls := f.lines(t, "calls"); !slices.Equal(calls, want) {
		t.Errorf("genesis calls\n%q\nwant\n%q", calls, want)
	}

	if deploy != "deploy -F -y --redact" {
		t.Errorf("the deploy runs %q", deploy)
	}

	for _, name := range append(slices.Clone(servicesMgmtNames), "gate-passed") {
		file := name + ".passed"
		if name == "gate-passed" {
			file = name
		}

		if !exists(filepath.Join(f.state, servicesState, testBlocBloc+"-mgmt"), file) {
			t.Errorf("no marker %s", file)
		}
	}

	for _, r := range servicesMgmtNames {
		data, err := os.ReadFile(filepath.Join(f.repos, r, testBlocBloc+"-mgmt.yml")) //nolint:gosec // the test's own file
		if err != nil || !bytes.Contains(data, []byte("bosh_env: "+testBlocBloc+"-mgmt\n")) {
			t.Errorf("the %s env file is %q, %v", r, data, err)
		}
	}

	// SHIELD's admin login goes to the bloc's vault, which the kit reads.
	admin := f.written["secret/config/"+testBlocBloc+"/mgmt/shield/admin"]
	if admin["username"] != servicesShieldAdminUser || admin["password"] != testSvcPassword {
		t.Errorf("SHIELD's admin login was written with %d keys, or not as made", len(admin))
	}

	// A local-blobstore bloc has no SHIELD buckets to ask for.
	if len(f.asked) != 0 {
		t.Errorf("asked for the buckets %q", f.asked)
	}

	if !strings.Contains(got.finished(blocStepPreflight).Message, "SHIELD buckets check is skipped") {
		t.Errorf("preflight said %q", got.finished(blocStepPreflight).Message)
	}

	if f.lines(t, "addon-env") != nil && strings.Contains(strings.Join(f.lines(t, "addon-env"), "\n"), "127.0.0.1") {
		t.Errorf("a mgmt addon ran through the edge: %q", f.lines(t, "addon-env"))
	}
}

// shieldAgentConfig is the fake director's answer to bosh config for a
// SHIELD agent runtime config whose addon excludes what exclude holds.
func shieldAgentConfig(t *testing.T, exclude string) string {
	t.Helper()

	content := "addons:\n- name: shield-agent\n  exclude:\n" + exclude + "  jobs:\n  - name: shield-agent\n    release: shield\n"

	b, err := json.Marshal(map[string]any{"Tables": []any{map[string]any{"Rows": []any{map[string]any{"content": content}}}}})
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// A bloc that names agent-excluded deployments has SHIELD's step check,
// after the kit's addon uploads the agent's runtime config, that the
// director's copy keeps the agent off each of them and off SHIELD.
func TestServicesMgmtCreateChecksTheSHIELDAgentExclude(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.agentExcluded = []string{testBlocBloc + "-mgmt-hosted"}
	f.write(t, "config.json", shieldAgentConfig(t, "    deployments:\n    - "+testBlocBloc+"-mgmt-shield\n    - "+testBlocBloc+"-mgmt-hosted\n"))

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	data, err := os.ReadFile(filepath.Join(f.repos, "shield", testBlocBloc+"-mgmt.yml")) //nolint:gosec // the test's own file
	if err != nil || !bytes.Contains(data, []byte("  agent_excluded_deployments:\n    - "+testBlocBloc+"-mgmt-hosted\n")) {
		t.Errorf("SHIELD's env file is %q, %v", data, err)
	}

	calls := f.lines(t, "calls")
	rc := slices.Index(calls, "shield do rc --yes")
	check := slices.Index(calls, "shield bosh config --type=runtime --name="+testBlocBloc+"-mgmt.shield.agent --json")

	if rc < 0 || check != rc+1 {
		t.Errorf("the agent's runtime config was not read right after the addon: %q", calls)
	}
}

// A director whose SHIELD agent runtime config still puts the agent on an
// excluded deployment, as a kit that predates the param uploads it, fails
// SHIELD's step rather than leaving the agent to reach that deployment's
// next deploy.
func TestServicesMgmtCreateRefusesAnAgentExcludeTheDirectorLacks(t *testing.T) {
	t.Parallel()

	for name, exclude := range map[string]string{
		"job rule only": "    jobs:\n    - name: shield-agent\n      release: shield\n",
		"SHIELD only":   "    deployments:\n    - " + testBlocBloc + "-mgmt-shield\n",
		"listed only":   "    deployments:\n    - " + testBlocBloc + "-mgmt-hosted\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := servicesFakeWith(t)
			f.agentExcluded = []string{testBlocBloc + "-mgmt-hosted"}
			f.write(t, "config.json", shieldAgentConfig(t, exclude))

			code, got := runServices(t, f, servicesMgmtTier)
			wantRefused(t, code, got, "shield", blocenv.CodeServicesShieldFailed)

			if msg := got.finished("shield").Message; !strings.Contains(msg, "agent_excluded_deployments") {
				t.Errorf("shield said %q", msg)
			}

			if exists(filepath.Join(f.state, servicesState, testBlocBloc+"-mgmt"), "shield.passed") {
				t.Error("SHIELD passed its check")
			}
		})
	}
}

// A bloc that names no agent-excluded deployments leaves the kit's
// default exclude, so the step reads no runtime config.
func TestServicesMgmtCreateReadsNoAgentConfigWithoutAnExclude(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	for _, c := range f.lines(t, "calls") {
		if strings.Contains(c, "bosh config ") {
			t.Errorf("the run read a runtime config: %q", c)
		}
	}
}

func TestServicesMgmtCreateKeepsSHIELDsAdminLogin(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.v.set("mgmt/shield/admin", map[string]any{"username": "ops", "password": "kept"})

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if len(f.written) != 0 {
		t.Errorf("wrote %d secrets over the existing login", len(f.written))
	}
}

// A login that cannot be read may still be there, so the run stops and
// makes no new password over it.
func TestServicesMgmtCreateRefusesAnUnreadSHIELDLogin(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.v.unread = "mgmt/shield/admin"

	code, got := runServices(t, f, servicesMgmtTier)
	if code == 0 || refusedWith(got) == "" {
		t.Fatalf("exit code %d, steps %q", code, got.steps())
	}

	wantRefusalNames(t, got, "secret/config/"+testBlocBloc+"/mgmt/shield/admin", "sys/mounts")

	if len(f.written) != 0 {
		t.Errorf("wrote %d secrets over a login that could not be read", len(f.written))
	}
}

// Half a login is not a missing one. SHIELD may run with it, so the run names
// the key that is missing, shows no value, and writes nothing over it.
func TestServicesMgmtCreateRefusesHalfASHIELDLogin(t *testing.T) {
	t.Parallel()

	const value = "HELD-VALUE"

	for name, c := range map[string]struct {
		held  map[string]any
		lacks string
	}{
		"a username alone":  {map[string]any{"username": value}, "has no password"},
		"a password alone":  {map[string]any{"password": value}, "has no username"},
		"an empty password": {map[string]any{"username": value, "password": ""}, "has no password"},
		"another key":       {map[string]any{"token": value}, "has no username or password"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := servicesFakeWith(t)
			f.v.set("mgmt/shield/admin", c.held)

			code, got := runServices(t, f, servicesMgmtTier)
			wantRefused(t, code, got, "shield", blocenv.CodeServicesShieldFailed)
			wantRefusalNames(t, got, "secret/config/"+testBlocBloc+"/mgmt/shield/admin", c.lacks)

			if msg := got.finished("shield").Message; strings.Contains(msg, value) {
				t.Errorf("the refusal %q shows a value", msg)
			}

			if len(f.written) != 0 {
				t.Errorf("wrote %d secrets over half a login", len(f.written))
			}
		})
	}
}

// A login that was deleted is one the operator wants made again.
func TestServicesMgmtCreateMakesADeletedSHIELDLoginAgain(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.v.set("mgmt/shield/admin", map[string]any{"data": nil, "metadata": map[string]any{"version": 1}})

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if admin := f.written["secret/config/"+testBlocBloc+"/mgmt/shield/admin"]; admin["username"] == "" || admin["password"] == "" || len(admin) != 2 {
		t.Errorf("wrote a login with %d keys, want a username and a password", len(admin))
	}
}

func TestServicesOCFCreateRegistersThroughTheEdge(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)

	code, got := runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if want := stepsOf("render", "preflight", "dns-aliases", "blacksmith", "autoscaler", "scheduler", "gate"); !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q", got.steps())
	}

	deploy := strings.Join(servicesDeployArgs(), " ")

	want := []string{
		"bosh bosh --self deployments --json",
		"bosh bosh --self --deployment=" + testBlocBloc + "-ocf-blacksmith manifest --json",
		"bosh bosh --self --deployment=" + testBlocBloc + "-ocf-autoscaler manifest --json",
		"bosh bosh --self --deployment=" + testBlocBloc + "-ocf-scheduler manifest --json",
		"blacksmith " + cfDNSAliasesReleases, "blacksmith " + cfDNSAliasesUploadRelease,
		"blacksmith " + cfDNSAliasesList, "blacksmith " + cfDNSAliasesUpload,
		"blacksmith add-secrets", "blacksmith " + deploy, "cf " + strings.Join(genesisDeployArgs(), " "), "blacksmith do register", "blacksmith bosh deployments --json", "blacksmith bosh vms --json",
		"autoscaler add-secrets", "autoscaler " + deploy, "autoscaler do bind-autoscaler", "autoscaler bosh deployments --json", "autoscaler bosh vms --json",
		"scheduler add-secrets", "scheduler " + deploy, "scheduler bosh deployments --json", "scheduler bosh vms --json",
		"blacksmith bosh deployments --json",
	}
	if calls := f.lines(t, "calls"); !slices.Equal(calls, want) {
		t.Errorf("genesis calls\n%q\nwant\n%q", calls, want)
	}

	env := f.lines(t, "addon-env")
	if len(env) != 2 {
		t.Fatalf("addon env %q", env)
	}

	for _, line := range env {
		if !strings.Contains(line, "proxy=http://127.0.0.1:") || strings.Contains(line, "host-proxy") {
			t.Errorf("an addon does not reach CF through the edge: %q", line)
		}

		for _, direct := range []string{testSvcOCFDirector, testSvcMgmtDirector, testSvcVaultHost, "192.0.2.67", "10.0.0.0/8"} {
			if !strings.Contains(line, direct) {
				t.Errorf("an addon sends %s to the edge: %q", direct, line)
			}
		}

		if !strings.Contains(line, "home="+f.stateOf(testBlocBloc+"-ocf", "cf-home")) {
			t.Errorf("an addon runs outside the run's CF_HOME: %q", line)
		}
	}

	if exists(filepath.Join(f.state, servicesState, testBlocBloc+"-ocf"), "cf-home") {
		t.Error("the run left its CF_HOME behind")
	}

	if !exists(filepath.Join(f.state, servicesState, testBlocBloc+"-ocf"), "gate-passed") {
		t.Error("no gate marker")
	}
}

func TestServicesOCFCreateWaitsForCF(t *testing.T) {
	t.Parallel()

	t.Run("no gate marker", func(t *testing.T) {
		t.Parallel()

		f := servicesFakeWith(t)
		f.list(t, testBlocBloc+"-ocf-cf")

		code, got := runServices(t, f, servicesOCFTier)
		wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesCFNotReady)
	})

	t.Run("not listed", func(t *testing.T) {
		t.Parallel()

		f := servicesFakeWith(t)
		f.cfReady(t)
		f.list(t, "other")

		code, got := runServices(t, f, servicesOCFTier)
		wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesCFNotReady)
	})
}

func TestServicesRetryStartsAtTheServiceThatFailed(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.write(t, "fail-concourse-deploy", "")

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, "concourse", blocenv.CodeServicesConcourseFailed)

	must(t, os.Remove(filepath.Join(f.out, "fail-concourse-deploy")))
	must(t, os.Remove(filepath.Join(f.out, "calls")))

	code, got = runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	for _, c := range f.lines(t, "calls") {
		if strings.HasPrefix(c, "shield do") || strings.HasPrefix(c, "shield deploy") || strings.HasPrefix(c, "prometheus deploy") || strings.HasPrefix(c, "doomsday ") {
			t.Errorf("the retry ran %q again", c)
		}
	}

	if !strings.HasPrefix(got.finished("shield").Message, "skipped") {
		t.Errorf("shield said %q", got.finished("shield").Message)
	}
}

// Genesis exits non-zero when it cannot read the vault or cannot add a
// secret, and a deploy must not follow either.
func TestServicesStopWhenAddSecretsFails(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		tier    servicesTier
		service string
		code    string
	}{
		"mgmt": {servicesMgmtTier, "prometheus", blocenv.CodeServicesPrometheusFailed},
		"ocf":  {servicesOCFTier, "scheduler", blocenv.CodeServicesSchedulerFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := servicesFakeWith(t)
			f.cfReady(t)
			f.write(t, "fail-"+c.service+"-add-secrets", "")

			code, got := runServices(t, f, c.tier)
			wantRefused(t, code, got, c.service, c.code)

			calls := f.lines(t, "calls")
			if last := calls[len(calls)-1]; last != c.service+" add-secrets" {
				t.Errorf("the run went on to %q", last)
			}
		})
	}
}

func TestServicesRedeployAServiceTheDirectorLost(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	// The director lost Prometheus, so its marker and the gate's are stale.
	var keep []string
	for _, d := range f.lines(t, "listed") {
		if d != testBlocBloc+"-mgmt-prometheus" {
			keep = append(keep, d)
		}
	}

	f.list(t, keep...)
	must(t, os.Remove(filepath.Join(f.out, "calls")))

	code, got = runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	deploys := slices.DeleteFunc(f.lines(t, "calls"), func(c string) bool { return !strings.Contains(c, " deploy ") })
	if !slices.Equal(deploys, []string{"prometheus " + strings.Join(servicesDeployArgs(), " ")}) {
		t.Errorf("deploys %q", deploys)
	}
}

func TestServicesRefuseATierTheyBuiltAndChecked(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	code, got = runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesExists)
}

func TestServicesRefuseBeforeTheVaultMigrated(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.migrated = false

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesVaultNotMigrated)

	if calls := f.lines(t, "calls"); calls != nil {
		t.Errorf("genesis calls %q", calls)
	}
}

// A marker that cannot be read is not a marker that is absent, so the
// refusal says so instead of sending the operator to the migration.
func TestServicesRefuseAMarkerTheyCannotRead(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.markerErr = errTestMarker

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeVaultMarkerUnreadable)

	if calls := f.lines(t, "calls"); calls != nil {
		t.Errorf("genesis calls %q", calls)
	}
}

func TestServicesRefuseADirectorThatDoesNotAnswer(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.answers = []string{testSvcMgmtDirector}
	f.cfReady(t)

	code, got := runServices(t, f, servicesOCFTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesDirectorDown)

	f = servicesFakeWith(t)
	f.answers = []string{testSvcOCFDirector}

	code, got = runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesDirectorDown)
}

func TestServicesRefuseAnEnvGenesisActsOn(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.procs = []mgmtProc{{pid: 4242, args: []string{"perl", "/usr/bin/genesis", testBlocBloc + "-mgmt", "deploy"}}}

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesEnvBusy)
}

func TestServicesRefuseAMissingRepository(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	must(t, os.RemoveAll(filepath.Join(f.repos, "jumpbox")))

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeServicesConfigMissing)
}

func TestServicesRefuseAHandEditedEnvFile(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	must(t, os.WriteFile(filepath.Join(f.repos, "doomsday", testBlocBloc+"-mgmt.yml"), []byte("---\nkit: {name: mine}\n"), 0o600))

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesEnvHandEdited)
}

func TestServicesMgmtChecksSHIELDBucketsOnAnExternalBloc(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.external(newFakeShield(t))
	f.missing = []string{testBlocBloc + "-ocf-shield"}

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesBucketsMissing)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, testBlocBloc+"-ocf-shield") || strings.Contains(msg, testBlocBloc+"-mgmt-shield") {
		t.Errorf("preflight said %q", msg)
	}

	f.missing = nil

	code, got = runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}
}

// SHIELD's env file turns on webdav-store by the mode, so the render
// refuses a mode it does not know before the preflight reads it.
func TestServicesMgmtRefusesAnUnknownBlobstoreMode(t *testing.T) {
	t.Parallel()

	for name, cfg := range map[string]map[string]any{"unknown": {"mode": "s3ish"}, "missing": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := servicesFakeWith(t)
			f.v.set("ocf/cf/blobstores/main", cfg)

			code, got := runServices(t, f, servicesMgmtTier)
			wantRefused(t, code, got, blocStepRender, blocenv.CodeServicesConfigMissing)

			if msg := got.finished(blocStepRender).Message; !strings.Contains(msg, "cf/blobstores/main") {
				t.Errorf("render said %q", msg)
			}
		})
	}
}

func TestServicesMgmtChecksTheApprolePolicy(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.caps["sys/auth/approle"] = []string{"update"}
	f.caps["auth/approle/role/genesis-pipelines"] = []string{"read"}

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesApproleDenied)

	msg := got.finished(blocStepPreflight).Message
	if !strings.Contains(msg, "sys/auth/approle, auth/approle/role/genesis-pipelines") || strings.Contains(msg, "role/doomsday") {
		t.Errorf("preflight said %q", msg)
	}

	// A root token may do everything.
	for p := range f.caps {
		f.caps[p] = []string{"root"}
	}

	code, got = runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}
}

func TestServicesMgmtSkipsTheApproleCheckOnceItsServicesPassed(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.write(t, "fail-jumpbox-deploy", "")

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, "jumpbox", blocenv.CodeServicesJumpboxFailed)

	must(t, os.Remove(filepath.Join(f.out, "fail-jumpbox-deploy")))

	for p := range f.caps {
		f.caps[p] = nil
	}

	code, got = runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}
}

func TestServicesCheckEachServiceFromTheDirector(t *testing.T) {
	t.Parallel()

	t.Run("not running", func(t *testing.T) {
		t.Parallel()

		f := servicesFakeWith(t)
		f.write(t, "deploy-vms-prometheus", rows(`{"instance":"prometheus/0","process_state":"failing","ips":"192.0.2.8"}`))

		code, got := runServices(t, f, servicesMgmtTier)
		wantRefused(t, code, got, "prometheus", blocenv.CodeServicesPrometheusFailed)

		if exists(filepath.Join(f.state, servicesState, testBlocBloc+"-mgmt"), "prometheus.passed") {
			t.Error("a failed check left a marker")
		}
	})

	t.Run("wrong static", func(t *testing.T) {
		t.Parallel()

		f := servicesFakeWith(t)
		f.write(t, "deploy-vms-doomsday", rows(`{"instance":"doomsday/0","process_state":"running","ips":"192.0.2.99"}`))

		code, got := runServices(t, f, servicesMgmtTier)
		wantRefused(t, code, got, "doomsday", blocenv.CodeServicesDoomsdayFailed)
	})

	t.Run("no instances", func(t *testing.T) {
		t.Parallel()

		f := servicesFakeWith(t)
		f.cfReady(t)
		f.write(t, "deploy-vms-scheduler", rows())

		code, got := runServices(t, f, servicesOCFTier)
		wantRefused(t, code, got, "scheduler", blocenv.CodeServicesSchedulerFailed)
	})

	t.Run("failed addon", func(t *testing.T) {
		t.Parallel()

		f := servicesFakeWith(t)
		f.cfReady(t)
		f.write(t, "fail-blacksmith-do-register", "")

		code, got := runServices(t, f, servicesOCFTier)
		wantRefused(t, code, got, "blacksmith", blocenv.CodeServicesBlacksmithFailed)
	})

	t.Run("failed CF redeploy", func(t *testing.T) {
		t.Parallel()

		f := servicesFakeWith(t)
		f.cfReady(t)
		f.write(t, "fail-cf-deploy", "")

		code, got := runServices(t, f, servicesOCFTier)
		wantRefused(t, code, got, "blacksmith", blocenv.CodeServicesBlacksmithFailed)

		for _, call := range f.lines(t, "calls") {
			if strings.Contains(call, "do register") {
				t.Errorf("the broker was registered after the CF redeploy failed: %q", call)
			}
		}
	})
}

func TestAllowsReadsTheCapabilities(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		have, want []string
		all, ok    bool
	}{
		{[]string{"root"}, []string{"sudo"}, true, true},
		{[]string{"sudo", "update"}, []string{"sudo", "update"}, true, true},
		{[]string{"update"}, []string{"sudo", "update"}, true, false},
		{[]string{"update"}, []string{"create", "update"}, false, true},
		{[]string{"read"}, []string{"create", "update"}, false, false},
		{nil, []string{"create"}, false, false},
	} {
		if allows(c.have, c.want, c.all) != c.ok {
			t.Errorf("allows(%q, %q, %v) != %v", c.have, c.want, c.all, c.ok)
		}
	}
}

// TestServicesFilesNameNoClosedProduct keeps the closed product's name out
// of the services verbs' files.
func TestServicesFilesNameNoClosedProduct(t *testing.T) {
	t.Parallel()

	closed := "cos" + "mos"

	for _, name := range []string{"services.go", "servicesmgmt.go", "servicesocf.go", "servicesrecord.go", "services_unix_test.go", "servicesrecord_unix_test.go"} {
		data, err := os.ReadFile(name) //nolint:gosec // the package's own files
		must(t, err)

		if strings.Contains(strings.ToLower(string(data)), closed) {
			t.Errorf("%s names the closed product", name)
		}
	}
}

// An update deploys every service of a tier that was built and checked,
// including those whose env file has not changed, so a changed kit
// reaches them.
func TestServicesMgmtUpdateDeploysEveryServiceAgain(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	must(t, os.Remove(filepath.Join(f.out, "calls")))

	code, got = runServices(t, f, servicesMgmtUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if want := stepsOf("render", "preflight", "shield", "prometheus", "doomsday", "concourse", "jumpbox", "gate"); !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q", got.steps())
	}

	deploy := strings.Join(servicesDeployArgs(), " ")
	if deploys := deploysOf(f.lines(t, "calls")); !slices.Equal(deploys, []string{
		"shield " + deploy, "prometheus " + deploy, "doomsday " + deploy, "concourse " + deploy, "jumpbox " + deploy,
	}) {
		t.Errorf("deploys %q", deploys)
	}

	for _, name := range servicesMgmtNames {
		if strings.HasPrefix(got.finished(name).Message, "skipped") {
			t.Errorf("%s said %q", name, got.finished(name).Message)
		}
	}

	if !exists(filepath.Join(f.state, servicesState, testBlocBloc+"-mgmt"), "gate-passed") {
		t.Error("no gate marker after the update")
	}
}

func TestServicesOCFUpdateDeploysEveryServiceAgain(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)

	code, got := runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	must(t, os.Remove(filepath.Join(f.out, "calls")))

	code, got = runServices(t, f, servicesOCFUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if want := stepsOf("render", "preflight", "dns-aliases", "blacksmith", "autoscaler", "scheduler", "gate"); !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q", got.steps())
	}

	deploy := strings.Join(servicesDeployArgs(), " ")
	for _, want := range []string{"blacksmith " + deploy, "autoscaler " + deploy, "scheduler " + deploy} {
		if !slices.Contains(f.lines(t, "calls"), want) {
			t.Errorf("genesis calls %q lack %q", f.lines(t, "calls"), want)
		}
	}
}

func TestServicesUpdateRefusesATierThatIsNotBuilt(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)

	code, got := runServices(t, f, servicesMgmtUpdateTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesMissing)

	if deploys := deploysOf(f.lines(t, "calls")); len(deploys) != 0 {
		t.Errorf("deploys %q", deploys)
	}

	f = servicesFakeWith(t)
	f.cfReady(t)

	code, got = runServices(t, f, servicesOCFUpdateTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesMissing)
}

// A tier that passed its gate but whose director has lost one of its
// deployments has nothing for the update to roll onto, so the update
// refuses it and the create verb builds the lost service again.
func TestServicesUpdateRefusesAGatedTierMissingADeployment(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	env := testBlocBloc + "-mgmt"
	if !exists(filepath.Join(f.state, servicesState, env), "gate-passed") {
		t.Fatal("no gate marker after the create")
	}

	var kept []string

	for _, d := range f.lines(t, "listed") {
		if d != env+"-prometheus" {
			kept = append(kept, d)
		}
	}

	f.list(t, kept...)
	must(t, os.Remove(filepath.Join(f.out, "calls")))

	code, got = runServices(t, f, servicesMgmtUpdateTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesMissing)

	if deploys := deploysOf(f.lines(t, "calls")); len(deploys) != 0 {
		t.Errorf("deploys %q", deploys)
	}
}

// An update that its preflight refuses has changed nothing, so the tier
// keeps its gate, and the update runs once the host's token may write the
// approle roles again.
func TestServicesUpdateRefusedInThePreflightKeepsTheGate(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	caps := map[string][]string{}
	for p, c := range f.caps {
		caps[p] = c
		f.caps[p] = nil
	}

	dir := filepath.Join(f.state, servicesState, testBlocBloc+"-mgmt")

	code, got = runServices(t, f, servicesMgmtUpdateTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesApproleDenied)

	if !exists(dir, "gate-passed") {
		t.Fatal("the refused update removed the gate marker")
	}

	f.caps = caps

	code, got = runServices(t, f, servicesMgmtUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if !exists(dir, "gate-passed") {
		t.Error("no gate marker after the update")
	}
}

// failMgmtUpdateAtPrometheus builds the mgmt tier and runs an update whose
// prometheus deploy fails, and clears the failure and the calls.
func failMgmtUpdateAtPrometheus(t *testing.T, f *servicesFake) {
	t.Helper()

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	f.write(t, "fail-prometheus-deploy", "")

	code, got = runServices(t, f, servicesMgmtUpdateTier)
	wantRefused(t, code, got, "prometheus", blocenv.CodeServicesPrometheusFailed)

	if exists(filepath.Join(f.state, servicesState, testBlocBloc+"-mgmt"), "gate-passed") {
		t.Fatal("the failed update left the gate marker")
	}

	must(t, os.Remove(filepath.Join(f.out, "fail-prometheus-deploy")))
	must(t, os.Remove(filepath.Join(f.out, "calls")))
}

// An update that fails partway leaves the tier without its gate, and
// running the update again deploys every service that the failed run had
// not finished, then writes the gate.
func TestServicesUpdateRerunFinishesAFailedUpdate(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	failMgmtUpdateAtPrometheus(t, f)

	code, got := runServices(t, f, servicesMgmtUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	deploy := strings.Join(servicesDeployArgs(), " ")
	if deploys := deploysOf(f.lines(t, "calls")); !slices.Equal(deploys, []string{
		"prometheus " + deploy, "doomsday " + deploy, "concourse " + deploy, "jumpbox " + deploy,
	}) {
		t.Errorf("deploys %q", deploys)
	}

	dir := filepath.Join(f.state, servicesState, testBlocBloc+"-mgmt")
	if !exists(dir, "gate-passed") {
		t.Error("no gate marker after the update")
	}

	if exists(dir, "update-pending") {
		t.Error("the finished update left its record")
	}
}

// Create never writes the gate over services that a failed update had not
// reached: it deploys each of them, as the update would have.
func TestServicesCreateFinishesAFailedUpdate(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	failMgmtUpdateAtPrometheus(t, f)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	deploy := strings.Join(servicesDeployArgs(), " ")
	if deploys := deploysOf(f.lines(t, "calls")); !slices.Equal(deploys, []string{
		"prometheus " + deploy, "doomsday " + deploy, "concourse " + deploy, "jumpbox " + deploy,
	}) {
		t.Errorf("deploys %q", deploys)
	}

	dir := filepath.Join(f.state, servicesState, testBlocBloc+"-mgmt")
	if !exists(dir, "gate-passed") || exists(dir, "update-pending") {
		t.Error("create did not finish the update")
	}
}

// cfDir is the state directory of the bloc's CF env.
func (f *servicesFake) cfDir() string {
	return filepath.Join(f.state, cfState, testBlocBloc+"-ocf")
}

// cfLockFree reports whether nothing holds CF's lock.
func (f *servicesFake) cfLockFree(t *testing.T) bool {
	t.Helper()

	l, err := os.OpenFile(filepath.Join(f.cfDir(), "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)

	defer func() { _ = l.Close() }()

	return lockOut(l) == nil
}

// The CF redeploy that makes CF trust the broker takes CF's own lock, so it
// never deploys CF while another job holds that lock, and it does not say which
// job that is.
func TestServicesOCFLeavesCFAloneWhileItsLockIsHeld(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)

	release := holdAsAChange(t, f.state, "cf", testBlocBloc+"-ocf")

	code, got := runServices(t, f, servicesOCFTier)
	wantRefused(t, code, got, "blacksmith", blocenv.CodeServicesEnvBusy)

	want := "another job on this host holds CF's lock, and this run can't tell which job, so this run leaves CF alone " +
		"and has not deployed it to trust " + testBlocBloc + "-ocf-blacksmith's broker; run this verb again once that job ends"
	if msg := got.finished("blacksmith").Message; !strings.HasSuffix(msg, want) {
		t.Errorf("blacksmith finished %q, want it to end %q", msg, want)
	}

	for _, call := range f.lines(t, "calls") {
		if strings.HasPrefix(call, "cf ") || strings.Contains(call, "do register") {
			t.Errorf("the run went on while CF's lock was held: %q", call)
		}
	}

	if !exists(f.cfDir(), "gate-passed") {
		t.Error("the refused run removed CF's gate marker")
	}

	release()

	code, got = runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if !f.cfLockFree(t) {
		t.Error("the run kept CF's lock")
	}

	if !exists(f.cfDir(), "gate-passed") || exists(f.cfDir(), "update-pending") {
		t.Error("a CF redeploy that succeeded changed CF's gate or left an update record")
	}
}

// A CF redeploy that fails inside the services run leaves CF partway
// through an update, so CF loses its gate, and the refusal names the verb
// that finishes CF.
func TestServicesOCFFailedCFRedeployRemovesCFsGate(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)
	f.write(t, "fail-cf-deploy", "")

	code, got := runServices(t, f, servicesOCFTier)
	wantRefused(t, code, got, "blacksmith", blocenv.CodeServicesBlacksmithFailed)

	if msg := got.finished("blacksmith").Message; !strings.Contains(msg, verbCFUpdate) {
		t.Errorf("blacksmith finished %q", msg)
	}

	if exists(f.cfDir(), "gate-passed") {
		t.Error("the failed CF redeploy left CF's gate marker")
	}

	if !exists(f.cfDir(), "update-pending") {
		t.Error("the failed CF redeploy left no update record for cf.update to finish")
	}

	if !f.cfLockFree(t) {
		t.Error("the run kept CF's lock")
	}
}
