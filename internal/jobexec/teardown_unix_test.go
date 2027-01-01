//go:build unix

package jobexec

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// tdFakeGenesis is a stand-in for genesis that keeps what each director
// lists in deps-mgmt and deps-ocf, one deployment a line, and each
// director's orphaned disks in orphans-mgmt and orphans-ocf, one
// "<cid> [<deployment>]" a line. A terminate
// removes <env>-<repo> unless stuck-<deployment> exists, adds the disks
// in orphans-after-<deployment> to the mgmt director's orphans, as BOSH
// orphans a deleted deployment's persistent disk, and exits with the code
// in terminate-exit, or 0. A director answers nothing while
// down-mgmt or down-ocf exists. clean-up --all clears the orphans unless
// stuck-orphans-<director> exists, as does delete-disk for its one disk,
// and delete-deployment removes its
// deployment unless stuck-<deployment> exists. A deployment that
// directors-<director> lists has the bosh release, as a director's
// deployment does. instances lists the addresses in ips-<deployment>.
// Each director's configs are in configs-mgmt and configs-ocf, one
// "<type> <name>" a line. A terminate also removes the configs named
// <env>.<repository>, as genesis does, unless terminate-keeps-configs
// exists, and delete-config removes its config unless
// stuck-config-<name> exists. Each call goes to calls as
// "<env> <args> @<repository>". secrets-provider <alias> writes the alias
// to the repository's .genesis/config. disks answers first as tdFakeRefused
// says.
const tdFakeGenesis = `#!/bin/sh
set -u
out="${GENESIS_FAKE_OUT:?}"
` + tdFakeRefused + `
env="$1"
shift
printf '%s %s @%s\n' "$env" "$*" "$(basename "$PWD")" >> "$out/calls"
cmd="$1"
if [ "$env" = secrets-provider ]; then
	printf 'secrets_provider:\n  alias: %s\n' "$cmd" > .genesis/config
	exit 0
fi
rows() {
	printf '{"Tables":[{"Rows":['
	sep=""
	if [ -f "$2" ]; then
		while IFS= read -r l; do
			[ -n "$l" ] || continue
			printf '%s{"%s":"%s"}' "$sep" "$1" "$l"
			sep=","
		done < "$2"
	fi
	printf ']}]}\n'
}
orphans() {
	printf '{"Tables":[{"Rows":['
	sep=""
	if [ -f "$1" ]; then
		while IFS=' ' read -r cid dep; do
			[ -n "$cid" ] || continue
			printf '%s{"disk_cid":"%s","deployment":"%s"}' "$sep" "$cid" "${dep:-}"
			sep=","
		done < "$1"
	fi
	printf ']}]}\n'
}
unorphan() {
	awk -v c="$2" '$1 != c' "$1" > "$1.tmp" || true
	mv "$1.tmp" "$1"
}
deps() {
	printf '{"Tables":[{"Rows":['
	sep=""
	if [ -f "$out/deps-$1" ]; then
		while IFS= read -r l; do
			[ -n "$l" ] || continue
			rel="bpm/1.4.26"
			grep -qx "$l" "$out/directors-$1" 2>/dev/null && rel="bosh/280.1.10\\nbpm/1.4.26"
			printf '%s{"name":"%s","release_s":"%s"}' "$sep" "$l" "$rel"
			sep=","
		done < "$out/deps-$1"
	fi
	printf ']}]}\n'
}
configs() {
	printf '{"Tables":[{"Rows":['
	sep=""
	if [ -f "$1" ]; then
		while IFS=' ' read -r type name; do
			[ -n "$type" ] || continue
			printf '%s{"type":"%s","name":"%s"}' "$sep" "$type" "$name"
			sep=","
		done < "$1"
	fi
	printf ']}]}\n'
}
unconfig() {
	[ -f "$1" ] || return 0
	awk -v t="$2" -v n="$3" '!(($1 == t || t == "") && $2 == n)' "$1" > "$1.tmp" || true
	mv "$1.tmp" "$1"
}
drop() {
	for d in mgmt ocf; do
		[ -f "$out/deps-$d" ] || continue
		grep -vx "$1" "$out/deps-$d" > "$out/deps-$d.tmp" || true
		mv "$out/deps-$d.tmp" "$out/deps-$d"
	done
}
case "$cmd" in
do)
	[ -n "${CF_HOME:-}" ] || { echo "no CF_HOME" >&2; exit 4; }
	: > "$CF_HOME/logged-in"
	echo "logged in to the CF of $env"
	;;
terminate)
	dep="$env-$(basename "$PWD")"
	if [ ! -f "$out/stuck-$dep" ]; then
		drop "$dep"
		[ -f "$out/orphans-after-$dep" ] && cat "$out/orphans-after-$dep" >> "$out/orphans-mgmt"
		if [ ! -f "$out/terminate-keeps-configs" ]; then
			unconfig "$out/configs-mgmt" "" "$env.$(basename "$PWD")"
			unconfig "$out/configs-ocf" "" "$env.$(basename "$PWD")"
		fi
	fi
	echo "terminated $dep"
	code=0
	[ -f "$out/terminate-exit" ] && code=$(cat "$out/terminate-exit")
	exit "$code"
	;;
bosh)
	shift
	at=mgmt
	if [ "$1" = --self ]; then at=ocf; shift; fi
	[ "$1" = -n ] && shift
	dep=""
	case "$1" in --deployment=*) dep="${1#--deployment=}"; shift ;; esac
	[ -f "$out/down-$at" ] && { echo "director unreachable" >&2; exit 1; }
	case "$1" in
	deployments) deps "$at" ;;
	disks) refused "$at"; orphans "$out/orphans-$at" ;;
	clean-up) [ -f "$out/stuck-orphans-$at" ] || : > "$out/orphans-$at"; echo cleaned ;;
	delete-disk) [ -f "$out/stuck-orphans-$at" ] || unorphan "$out/orphans-$at" "$2"; echo "deleted disk $2" ;;
	delete-deployment) [ -f "$out/stuck-$dep" ] || drop "$dep"; echo "deleted $dep" ;;
	instances) rows ips "$out/ips-$dep" ;;
	configs) configs "$out/configs-$at" ;;
	delete-config)
		n="${3#--name=}"
		[ -f "$out/stuck-config-$n" ] || unconfig "$out/configs-$at" "${2#--type=}" "$n"
		echo "deleted config $n"
		;;
	*) echo "bosh $1" ;;
	esac
	;;
*)
	echo "$cmd for $env"
	;;
esac
`

// tdFakeCF is a stand-in for the cf CLI that lists the orgs, spaces, apps,
// and service instances in cf-orgs, cf-spaces, cf-apps, and cf-services,
// one "<guid> <name> <type>" a line. A delete empties cf-apps unless
// stuck-app exists. A delete-service removes its instance unless
// stuck-service exists or cf-keys-<guid> still lists a key of it, and
// then, as the broker would, the deployment named in svc-dep-<name>
// unless svc-dep-lingers exists. The service keys of an instance are in
// cf-keys-<guid> and the security groups in cf-groups, and each delete
// removes its line.
const tdFakeCF = `#!/bin/sh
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
list() {
	printf '{"resources":['
	sep=""
	if [ -f "$1" ]; then
		while IFS=' ' read -r guid name type; do
			[ -n "$guid" ] || continue
			printf '%s{"guid":"%s","name":"%s","type":"%s"}' "$sep" "$guid" "$name" "$type"
			sep=","
		done < "$1"
	fi
	printf ']}\n'
}
case "$cmd" in
target)
	[ -f "$CF_HOME/logged-in" ] || { echo "Not logged in." >&2; exit 1; }
	echo "api endpoint: https://api.example"
	;;
curl)
	case "$2" in
	/v3/organizations*) list "$out/cf-orgs" ;;
	/v3/spaces*) list "$out/cf-spaces" ;;
	/v3/apps*) list "$out/cf-apps" ;;
	/v3/service_instances*) list "$out/cf-services" ;;
	/v3/service_credential_bindings*)
		g="${2##*service_instance_guids=}"
		list "$out/cf-keys-${g%%&*}"
		;;
	/v3/security_groups*)
		n="${2##*names=}"
		grep " ${n%%&*} " "$out/cf-groups" > "$out/cf-groups.named" 2>/dev/null || true
		list "$out/cf-groups.named"
		;;
	*) echo '{"errors":[{"detail":"unknown path"}]}' ;;
	esac
	;;
delete)
	[ -f "$out/stuck-app" ] || : > "$out/cf-apps"
	echo "deleted $2"
	;;
delete-service)
	[ -f "$out/stuck-service" ] && exit 1
	g="$(grep " $2 " "$out/cf-services" | cut -d' ' -f1)"
	if [ -n "$g" ] && [ -s "$out/cf-keys-$g" ]; then
		echo "Service keys must be deleted first." >&2
		exit 1
	fi
	grep -v " $2 " "$out/cf-services" > "$out/cf-services.tmp" || true
	mv "$out/cf-services.tmp" "$out/cf-services"
	if [ -f "$out/svc-dep-$2" ] && [ ! -f "$out/svc-dep-lingers" ]; then
		grep -vx "$(cat "$out/svc-dep-$2")" "$out/deps-ocf" > "$out/deps-ocf.tmp" || true
		mv "$out/deps-ocf.tmp" "$out/deps-ocf"
	fi
	echo "deleted service $2"
	;;
delete-service-key)
	for k in "$out"/cf-keys-*; do
		[ -f "$k" ] || continue
		grep -v " $3 " "$k" > "$k.tmp" || true
		mv "$k.tmp" "$k"
	done
	echo "deleted service key $3"
	;;
delete-security-group)
	if [ -f "$out/cf-groups" ]; then
		grep -v " $2 " "$out/cf-groups" > "$out/cf-groups.tmp" || true
		mv "$out/cf-groups.tmp" "$out/cf-groups"
	fi
	echo "deleted security group $2"
	;;
*)
	echo "cf $cmd ok"
	;;
esac
`

// The names of the test bloc's deployments.
const (
	tdMgmt       = testBlocBloc + "-mgmt"
	tdOCF        = testBlocBloc + "-ocf"
	tdOCFBosh    = tdOCF + "-bosh"
	tdOpenbao    = tdMgmt + "-openbao"
	tdStratosDB  = "postgres-small-sguid1"
	tdBrokerDep  = "redis-small-rguid1"
	tdBrokerPass = "brokerpass-Qw3Er5Ty"
)

// tdFake is the teardown verbs on a cfFake, with a whole bloc standing.
type tdFake struct {
	*cfFake

	t      teardownDeploy
	dry    bool
	broker *tdFakeBroker

	// keep is the bloc's teardown section.
	keep *config.TeardownConfig
}

// tdFakeBroker answers the broker's exodus data and status page.
type tdFakeBroker struct {
	body   string
	gotReq brokerRequest
}

func (b *tdFakeBroker) exodus(bloc, env, kit string) (map[string]any, error) {
	if bloc != testBlocBloc || env != tdOCF || kit != "blacksmith" {
		return nil, errors.New("the wrong exodus path")
	}

	return map[string]any{"broker_url": "http://blacksmith.example:80", "broker_username": "blacksmith", "broker_password": tdBrokerPass}, nil
}

func (b *tdFakeBroker) status(_ context.Context, req brokerRequest) ([]byte, error) {
	b.gotReq = req

	return []byte(b.body), nil
}

func tdFakeWith(t *testing.T) *tdFake {
	t.Helper()

	f := &tdFake{cfFake: cfFakeWith(t), broker: &tdFakeBroker{
		body: `{"instances":{"rguid1":{"plan_id":"redis-small"},"sguid1":{"deployment_name":"` + tdStratosDB + `"}}}`,
	}}

	writeFake(t, filepath.Join(f.bin, "genesis"), tdFakeGenesis)
	writeFake(t, filepath.Join(f.bin, "cf"), tdFakeCF)

	for _, r := range []string{"autoscaler", "scheduler", "blacksmith", "concourse", "jumpbox", "doomsday", "shield", "prometheus", "openbao"} {
		must(t, os.MkdirAll(filepath.Join(f.repos, r, ".genesis"), 0o700))
	}

	f.write(t, "deps-mgmt", lines(tdMgmt+"-concourse", tdMgmt+"-jumpbox", tdMgmt+"-doomsday", tdMgmt+"-shield", tdMgmt+"-prometheus", tdOpenbao, tdOCFBosh))
	f.write(t, "deps-ocf", lines(tdOCF+"-cf", tdOCF+"-autoscaler", tdOCF+"-scheduler", tdOCF+"-blacksmith", tdStratosDB, tdBrokerDep))
	f.write(t, "ips-"+tdOCF+"-blacksmith", lines("192.0.2.80"))
	f.write(t, "cf-orgs", lines("org-1 system x"))
	f.write(t, "cf-spaces", lines("space-1 stratos x"))
	f.write(t, "cf-apps", lines("app-1 apps x"))
	f.write(t, "cf-services", lines("sguid1 stratos-db managed", "ups-1 console_db_tls_verify_ca user-provided"))
	f.write(t, "svc-dep-stratos-db", tdStratosDB)
	f.write(t, "cf-keys-sguid1", lines("kguid1 stratos-db-key key"))
	f.write(t, "cf-groups", lines("group-1 stratos-db x", "group-2 public_networks x", "group-3 stratos-api x", "group-4 stratos-app-ssh x", "group-5 stratos-cf x"))

	f.marker(t, "stratos", tdOCF, "gate-passed")

	for _, kit := range []string{"autoscaler", "scheduler", "blacksmith"} {
		f.marker(t, "services", tdOCF, kit+".passed")
	}

	f.marker(t, "services", tdOCF, "gate-passed")
	f.marker(t, "cf", tdOCF, "gate-passed")

	for _, kit := range tdMgmtServiceKits {
		f.marker(t, "services", tdMgmt, kit+".passed")
	}

	f.marker(t, "services", tdMgmt, "gate-passed")
	f.marker(t, "ocf", tdOCF, "gate-passed")
	f.marker(t, "ocf", tdOCF, "deployed")

	f.t = teardownDeploy{
		blocDeploy: f.d,
		blocConfig: func(bloc string) (tdBlocConfig, error) {
			if bloc != testBlocBloc {
				return tdBlocConfig{}, errors.New("the wrong bloc")
			}

			return tdBlocConfig{backend: "openbao", keep: f.keep}, nil
		},
		dryRun: func() bool { return f.dry },
		now:    func() time.Time { return time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC) },
		cf:     func() cfDeploy { return f.c },
		broker: f.broker,
		pve:    func(pvepool.Conn) (leftover.Getter, error) { return noVMs(), nil },
		// The bloc holds nothing of an old mgmt vault.
		targets: noRecord{&testTargets{}},
		dial: func(ctx context.Context, addr string) error {
			if f.d.probe(ctx, addr) {
				return nil
			}

			return syscall.ECONNREFUSED
		},
		tries: 2,
		pause: time.Millisecond,
	}

	return f
}

// noRecord are safe targets whose vaults keep versions and hold nothing.
type noRecord struct{ *testTargets }

func (noRecord) open(string, []byte) (vault.KV, error) {
	return emptyVersions{newTestKV(map[string]map[string]any{})}, nil
}

// emptyVersions is a vault that keeps versions and holds no secret.
type emptyVersions struct{ *testKV }

var _ vault.VersionedKV = emptyVersions{}

func (emptyVersions) History(string) (vault.History, error) {
	return vault.History{}, vault.ErrSecretNotFound
}

func (emptyVersions) GetVersion(string, int) (map[string]any, error) {
	return nil, vault.ErrSecretNotFound
}

func (emptyVersions) RemoveHistory(string) error { return nil }

// lines is each of ls on a line of its own.
func lines(ls ...string) string { return strings.Join(ls, "\n") + "\n" }

// marker writes a gate marker under the state home.
func (f *tdFake) marker(t *testing.T, kind, env, name string) {
	t.Helper()

	p := filepath.Join(f.state, kind, env, name)
	must(t, os.MkdirAll(filepath.Dir(p), 0o700))
	must(t, os.WriteFile(p, nil, 0o600))
}

func (f *tdFake) held(kind, env, name string) bool {
	_, err := os.Stat(filepath.Join(f.state, kind, env, name))

	return err == nil
}

func (f *tdFake) deps(t *testing.T, at string) []string {
	t.Helper()

	return strings.Fields(f.read(t, "deps-"+at))
}

// terminates are the terminate calls genesis got, as "<env> @<repo>".
func (f *tdFake) terminates(t *testing.T) []string {
	t.Helper()

	var out []string

	for _, c := range f.calls(t) {
		if env, rest, ok := strings.Cut(c, " terminate -y "); ok {
			out = append(out, env+" "+rest)
		}
	}

	return out
}

// unwound leaves the bloc as the verbs before verb would.
func (f *tdFake) unwound(t *testing.T, verb string) {
	t.Helper()

	at := slices.Index(tdOrder, verb)
	ocf, mgmt := f.deps(t, "ocf"), f.deps(t, "mgmt")

	drop := func(list []string, gone ...string) []string {
		return slices.DeleteFunc(list, func(d string) bool { return slices.Contains(gone, d) })
	}

	if at > 0 {
		must(t, os.Remove(filepath.Join(f.state, "stratos", tdOCF, "gate-passed")))
		ocf = drop(ocf, tdStratosDB)
	}

	if at > 1 {
		ocf = drop(ocf, tdOCF+"-autoscaler", tdOCF+"-scheduler")
	}

	if at > 2 {
		ocf = drop(ocf, tdOCF+"-blacksmith", tdBrokerDep)
	}

	if at > 3 {
		ocf = drop(ocf, tdOCF+"-cf")
	}

	if at > 4 {
		mgmt = drop(mgmt, prefixAll(tdMgmt+"-", tdMgmtServiceKits)...)
	}

	if at > 6 {
		mgmt, ocf = drop(mgmt, tdOCFBosh), nil
	}

	f.write(t, "deps-ocf", lines(ocf...))
	f.write(t, "deps-mgmt", lines(mgmt...))
}

func runTD(t *testing.T, f *tdFake, run func(teardownDeploy, context.Context, Job) (int, error)) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := run(f.t, t.Context(), j)
	if err != nil {
		t.Fatalf("run = %d, %v", code, err)
	}

	for _, s := range []string{tdBrokerPass, testCFSecret, tdAdminPass, tdDirectorCA, tdPVEToken, tdPVEPass} {
		if bytes.Contains(buf.Bytes(), []byte(s)) {
			t.Errorf("the job's records hold a secret value: %q", buf.String())
		}
	}

	return code, mgmtRecordsOf(t, buf)
}

func TestTeardownVerbsAreRegistered(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		verbTeardownPlan, verbTeardownStratos, verbTeardownOCFAddons, verbTeardownCF,
		verbTeardownBlacksmith, verbTeardownMgmtServices, verbTeardownSweepDirectors, verbTeardownOCFBosh,
		verbTeardownRescue, verbTeardownMgmtVault, verbTeardownSweepMgmtDirector, verbTeardownMgmtBosh,
	} {
		v, ok := verbs[name]
		if !ok || v.cancelBudget != tdBudget || v.run == nil {
			t.Errorf("verb %s = %+v, %v; want it registered with the teardown budget", name, v, ok)
		}
	}
}

func TestTheTeardownDryRunPasses(t *testing.T) {
	t.Parallel()

	got := passedEnv(map[string]string{envTeardownDryRun: "true", "PATH": "/evil"})
	if want := []string{envTeardownDryRun + "=true"}; !slices.Equal(got, want) {
		t.Fatalf("passedEnv = %q, want %q", got, want)
	}
}

func TestTeardownFilesNameNoClosedProduct(t *testing.T) {
	t.Parallel()

	name := "cos" + "mos"

	paths, err := filepath.Glob("teardown*")
	must(t, err)

	if len(paths) < 5 {
		t.Fatalf("found only %q", paths)
	}

	for _, p := range paths {
		data, err := os.ReadFile(p) //nolint:gosec // the package's own files
		must(t, err)

		if bytes.Contains(bytes.ToLower(data), []byte(name)) {
			t.Errorf("%s names the closed product", p)
		}
	}
}

func TestTeardownPlanReportsEveryVerbAndChangesNothing(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.write(t, "orphans-ocf", lines("disk-o1"))

	code, got := runTD(t, f, teardownDeploy.plan)
	if code != 0 {
		t.Fatalf("plan = %d, %q", code, got.steps())
	}

	logs := strings.Join(got.logs, "\n")
	for _, want := range []string{
		"teardown.stratos: the Stratos gate marker",
		"teardown.ocf-addons: would terminate " + tdOCF + "-autoscaler, which the OCF director lists, from the autoscaler repository",
		"teardown.cf: would terminate " + tdOCF + "-cf",
		"teardown.blacksmith: would terminate " + tdOCF + "-blacksmith",
		"teardown.blacksmith: would delete " + tdBrokerDep,
		"teardown.mgmt-services: would terminate " + tdMgmt + "-shield",
		"teardown.sweep-directors: would delete the orphaned disk on the OCF director disk-o1",
		"teardown.ocf-bosh: would terminate " + tdOCFBosh,
		"teardown.ocf-bosh: would then delete the persistent disk that this orphans on the mgmt director",
		"teardown.rescue: would write",
		"teardown.mgmt-vault: would terminate " + tdOpenbao,
		"teardown.mgmt-bosh: would delete the mgmt director " + tdMgmt,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("the plan's log lacks %q:\n%s", want, logs)
		}
	}

	if got := f.terminates(t); len(got) != 0 {
		t.Errorf("the plan terminated %q", got)
	}

	if !f.held("stratos", tdOCF, "gate-passed") {
		t.Error("the plan removed a marker")
	}
}

func TestTeardownPlanOfAnUnwoundBlocHasNothingLeft(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	must(t, os.MkdirAll(filepath.Join(f.state, tdState, testBlocBloc), 0o700))
	must(t, os.WriteFile(filepath.Join(f.state, tdState, testBlocBloc, tdMgmtDeletedName), nil, 0o600))
	must(t, os.Remove(filepath.Join(f.state, "stratos", tdOCF, "gate-passed")))

	code, got := runTD(t, f, teardownDeploy.plan)
	if code != 0 {
		t.Fatalf("plan = %d, %q", code, got.steps())
	}

	if msg := got.finished(tdStepInventory).Message; !strings.Contains(msg, "all 11 verbs of the unwind have nothing left to do") {
		t.Errorf("the inventory says %q", msg)
	}
}

func TestTeardownRefusesOutOfOrder(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)

	code, got := runTD(t, f, teardownDeploy.ocfAddons)
	if code == 0 || refusedWith(got) != codeTeardownOrder {
		t.Fatalf("ocf-addons = %d, %q, want %s", code, got.steps(), codeTeardownOrder)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "teardown.stratos comes before teardown.ocf-addons") {
		t.Errorf("the refusal says %q", msg)
	}

	if got := f.terminates(t); len(got) != 0 {
		t.Errorf("an out-of-order run terminated %q", got)
	}
}

func TestTeardownOCFAddonsTerminatesAndClearsMarkers(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownOCFAddons)

	code, got := runTD(t, f, teardownDeploy.ocfAddons)
	if code != 0 {
		t.Fatalf("ocf-addons = %d, %q", code, got.steps())
	}

	want := []string{tdOCF + " @autoscaler", tdOCF + " @scheduler"}
	if got := f.terminates(t); !slices.Equal(got, want) {
		t.Errorf("terminates = %q, want %q", got, want)
	}

	for _, m := range []string{"autoscaler.passed", "scheduler.passed", "gate-passed"} {
		if f.held("services", tdOCF, m) {
			t.Errorf("the marker %s is still there", m)
		}
	}

	if !f.held("services", tdOCF, "blacksmith.passed") {
		t.Error("the verb removed Blacksmith's marker")
	}
}

// An update that failed leaves its record behind. A teardown of any of the
// tier's services takes the record away, because an update that found it
// would take whatever stands there next for a tier to finish. The records of
// the services it removed go for the same reason, and no others do.
func TestTeardownServicesRemovesTheRecords(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		verb, env  string
		run        func(teardownDeploy, context.Context, Job) (int, error)
		gone, left []string
	}{
		{verbTeardownOCFAddons, tdOCF, teardownDeploy.ocfAddons, []string{"autoscaler", "scheduler"}, []string{"blacksmith"}},
		{verbTeardownBlacksmith, tdOCF, teardownDeploy.blacksmith, []string{"blacksmith"}, []string{"autoscaler", "scheduler"}},
		{verbTeardownMgmtServices, tdMgmt, teardownDeploy.mgmtServices, servicesMgmtNames, nil},
	} {
		t.Run(c.verb, func(t *testing.T) {
			t.Parallel()

			f := tdFakeWith(t)
			f.unwound(t, c.verb)
			f.marker(t, servicesState, c.env, updatePendingFile)

			for _, name := range append(slices.Clone(c.gone), c.left...) {
				f.marker(t, servicesState, c.env, serviceRecord(name))
			}

			code, got := runTD(t, f, c.run)
			if code != 0 {
				t.Fatalf("%s = %d, %q", c.verb, code, got.steps())
			}

			if f.held(servicesState, c.env, updatePendingFile) {
				t.Errorf("%s left the record of the update that failed", c.verb)
			}

			for _, name := range c.gone {
				if f.held(servicesState, c.env, serviceRecord(name)) {
					t.Errorf("%s left the record of %s", c.verb, name)
				}
			}

			for _, name := range c.left {
				if !f.held(servicesState, c.env, serviceRecord(name)) {
					t.Errorf("%s removed the record of %s", c.verb, name)
				}
			}
		})
	}
}

func TestTeardownTrustsTheDirectorOverTheExitCode(t *testing.T) {
	t.Parallel()

	g := tdFakeWith(t)
	g.unwound(t, verbTeardownCF)
	g.write(t, "stuck-"+tdOCF+"-cf", "")

	code, got := runTD(t, g, teardownDeploy.cfVerb)
	if code == 0 || refusedWith(got) != codeTeardownTerminateFailed {
		t.Fatalf("a stuck cf = %d, %q, want %s", code, got.steps(), codeTeardownTerminateFailed)
	}

	if !g.held("cf", tdOCF, "gate-passed") {
		t.Error("a failed terminate removed the CF marker")
	}
}

// A genesis terminate that deletes the deployment and then exits nonzero
// stopped somewhere in its own cleanup, so the verb never reads it as a
// clean success. It removes the configs genesis names for the env that
// are left, and warns with a code that names what it found.
func TestTeardownWarnsWhenGenesisTerminateFails(t *testing.T) {
	t.Parallel()

	cfg := tdOCF + ".cf"

	for name, keeps := range map[string]bool{"configs left": true, "configs gone": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := tdFakeWith(t)
			f.unwound(t, verbTeardownCF)
			f.write(t, "terminate-exit", "1")
			f.write(t, "configs-ocf", lines("cloud "+cfg, "runtime "+cfg, "cloud "+tdOCF+".bosh-dns", "runtime bosh.dns"))
			f.write(t, "configs-mgmt", lines("cloud "+cfg))

			if keeps {
				f.write(t, "terminate-keeps-configs", "")
			}

			code, got := runTD(t, f, teardownDeploy.cfVerb)
			if code != 0 {
				t.Fatalf("cf = %d, %q, %q", code, got.steps(), got.warnings())
			}

			warned := strings.Join(got.warnings(), "\n")
			for _, want := range []string{codeTeardownTerminateIncomplete + ": genesis " + tdOCF + " terminate exited 1", tdOCF + "-cf", "the job's log holds"} {
				if !strings.Contains(warned, want) {
					t.Errorf("the warnings %q lack %q", warned, want)
				}
			}

			msg := got.finished(tdStepTerminate).Message
			if !strings.Contains(msg, codeTeardownTerminateIncomplete) {
				t.Errorf("the terminate reads as a clean success: %q", msg)
			}

			if keeps && (!strings.Contains(warned, "removed the cloud config "+cfg) || !strings.Contains(warned, "runtime config "+cfg)) {
				t.Errorf("the warning does not name the configs it removed: %q", warned)
			}

			if !keeps && !strings.Contains(warned, "no config named "+cfg) {
				t.Errorf("the warning does not say the configs are gone: %q", warned)
			}

			if left := f.lines(t, "configs-ocf"); !slices.Equal(left, []string{"cloud " + tdOCF + ".bosh-dns", "runtime bosh.dns"}) {
				t.Errorf("the OCF director's configs = %q", left)
			}

			if left := f.lines(t, "configs-mgmt"); !slices.Equal(left, []string{"cloud " + cfg}) && keeps {
				t.Errorf("the verb touched the other director's configs: %q", left)
			}

			if f.held("cf", tdOCF, "gate-passed") {
				t.Error("the verify did not finish")
			}
		})
	}
}

func TestTeardownRefusesAConfigItCannotRemove(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownCF)
	f.write(t, "terminate-exit", "1")
	f.write(t, "terminate-keeps-configs", "")
	f.write(t, "configs-ocf", lines("cloud "+tdOCF+".cf"))
	f.write(t, "stuck-config-"+tdOCF+".cf", "")

	code, got := runTD(t, f, teardownDeploy.cfVerb)
	if code == 0 || refusedWith(got) != codeTeardownConfigLeft {
		t.Fatalf("cf = %d, %q, want %s", code, got.steps(), codeTeardownConfigLeft)
	}

	msg := got.finished(tdStepTerminate).Message
	for _, want := range []string{"cloud config " + tdOCF + ".cf", "genesis " + tdOCF + " b --self delete-config --type=cloud --name=" + tdOCF + ".cf"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal %q lacks %q", msg, want)
		}
	}

	if !f.held("cf", tdOCF, "gate-passed") {
		t.Error("a refused terminate removed the CF marker")
	}
}

// A config that an earlier terminate left is work for its verb: the plan
// names it, the next verb refuses until it goes, and a rerun removes it
// though its deployment is gone. Configs named for no subject stay.
func TestTeardownRemovesAConfigAnEarlierTerminateLeft(t *testing.T) {
	t.Parallel()

	cfg := tdOCF + ".blacksmith"

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownCF)
	f.write(t, "configs-ocf", lines("cloud "+cfg, "runtime bosh.dns"))
	f.write(t, "configs-mgmt", lines("cloud "+tdMgmt+".hosted.seed"))

	if logs := f.planLogs(t); !strings.Contains(logs, verbTeardownBlacksmith+": would remove the cloud config "+cfg+" on the OCF director") {
		t.Errorf("the plan does not name the config:\n%s", logs)
	}

	code, got := runTD(t, f, teardownDeploy.cfVerb)
	if code == 0 || refusedWith(got) != codeTeardownOrder {
		t.Fatalf("cf with Blacksmith's config left = %d, %q, want %s", code, got.steps(), codeTeardownOrder)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, verbTeardownBlacksmith+" comes before "+verbTeardownCF) || !strings.Contains(msg, cfg) {
		t.Errorf("the refusal says %q", msg)
	}

	f.dry = true

	code, got = runTD(t, f, teardownDeploy.blacksmith)
	if code != 0 {
		t.Fatalf("a dry blacksmith = %d, %q", code, got.steps())
	}

	if msg := got.finished(tdStepTerminate).Message; !strings.HasPrefix(msg, "dry run: would remove the cloud config "+cfg) {
		t.Errorf("the dry terminate says %q", msg)
	}

	if !slices.Contains(f.lines(t, "configs-ocf"), "cloud "+cfg) {
		t.Error("a dry run removed the config")
	}

	f.dry = false

	code, got = runTD(t, f, teardownDeploy.blacksmith)
	if code != 0 {
		t.Fatalf("blacksmith = %d, %q, %q", code, got.steps(), got.finished(tdStepTerminate).Message)
	}

	if len(f.terminates(t)) != 0 {
		t.Errorf("the rerun terminated %q", f.terminates(t))
	}

	if msg := got.finished(tdStepTerminate).Message; !strings.Contains(msg, "removed the cloud config "+cfg+" on the OCF director") {
		t.Errorf("the terminate says %q", msg)
	}

	if w := got.warnings(); len(w) != 0 {
		t.Errorf("a clean removal warned %q", w)
	}

	if left := f.lines(t, "configs-ocf"); !slices.Equal(left, []string{"runtime bosh.dns"}) {
		t.Errorf("the OCF director's configs = %q", left)
	}

	if left := f.lines(t, "configs-mgmt"); !slices.Equal(left, []string{"cloud " + tdMgmt + ".hosted.seed"}) {
		t.Errorf("the mgmt director's configs = %q", left)
	}

	code, got = runTD(t, f, teardownDeploy.cfVerb)
	if code != 0 {
		t.Fatalf("cf = %d, %q", code, got.finished(blocStepPreflight).Message)
	}
}

func TestTeardownDryRunChangesNothing(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownOCFAddons)
	f.dry = true

	code, got := runTD(t, f, teardownDeploy.ocfAddons)
	if code != 0 {
		t.Fatalf("a dry ocf-addons = %d, %q", code, got.steps())
	}

	if msg := got.finished(tdStepTerminate).Message; !strings.HasPrefix(msg, "dry run: would terminate "+tdOCF+"-autoscaler") {
		t.Errorf("the terminate says %q", msg)
	}

	if got := f.terminates(t); len(got) != 0 {
		t.Errorf("a dry run terminated %q", got)
	}

	if !f.held("services", tdOCF, "autoscaler.passed") {
		t.Error("a dry run removed a marker")
	}
}

func TestTeardownStratosDeletesTheAppAndItsDatabase(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)

	code, got := runTD(t, f, teardownDeploy.stratos)
	if code != 0 {
		t.Fatalf("stratos = %d, %q", code, got.steps())
	}

	calls := strings.Join(f.cfCalls(t), "\n")
	for _, want := range []string{"target -o system -s stratos", "delete apps -f -r", "delete-service-key stratos-db stratos-db-key -f", "delete-service stratos-db -f --wait", "delete-service console_db_tls_verify_ca -f --wait",
		"delete-security-group stratos-db -f", "delete-security-group stratos-api -f", "delete-security-group stratos-app-ssh -f", "delete-security-group stratos-cf -f",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("cf was not called with %q:\n%s", want, calls)
		}
	}

	key := strings.Index(calls, "delete-service-key stratos-db")
	svc := strings.Index(calls, "delete-service stratos-db ")
	group := strings.Index(calls, "delete-security-group")

	if key > svc || svc > group {
		t.Errorf("cf deleted out of order, want the key, then the instance, then the group:\n%s", calls)
	}

	if strings.Contains(calls, "delete-security-group public_networks") || !slices.Equal(f.lines(t, "cf-groups"), []string{"group-2 public_networks x"}) {
		t.Errorf("the security groups = %q", f.lines(t, "cf-groups"))
	}

	if slices.Contains(f.deps(t, "ocf"), tdStratosDB) {
		t.Error("Stratos's database deployment is still listed")
	}

	if f.held("stratos", tdOCF, "gate-passed") {
		t.Error("the Stratos marker is still there")
	}

	rec, err := readRecordNames(filepath.Join(f.state, tdState, testBlocBloc, tdStratosRecordName))
	if err != nil || !slices.Equal(rec, []string{"sguid1"}) {
		t.Errorf("the record = %q, %v", rec, err)
	}
}

func TestTeardownStratosTakesAMissingKeyOrGroupAsGone(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	must(t, os.Remove(filepath.Join(f.out, "cf-keys-sguid1")))
	must(t, os.Remove(filepath.Join(f.out, "cf-groups")))

	code, got := runTD(t, f, teardownDeploy.stratos)
	if code != 0 {
		t.Fatalf("stratos = %d, %q", code, got.steps())
	}

	calls := strings.Join(f.cfCalls(t), "\n")
	if strings.Contains(calls, "delete-service-key") || strings.Contains(calls, "delete-security-group") {
		t.Errorf("cf deleted something that was already gone:\n%s", calls)
	}
}

func TestTeardownStratosDeletesTheGroupWithoutASpace(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.write(t, "cf-spaces", "")

	code, got := runTD(t, f, teardownDeploy.stratos)
	if code != 0 {
		t.Fatalf("stratos = %d, %q", code, got.steps())
	}

	if !slices.Equal(f.lines(t, "cf-groups"), []string{"group-2 public_networks x"}) {
		t.Errorf("the console's security groups are still there: %q", f.lines(t, "cf-groups"))
	}
}

func TestTeardownStratosRefusesWhatCFKeeps(t *testing.T) {
	t.Parallel()

	for fail, want := range map[string]string{
		"delete-service-key":    "the service instance stratos-db still has the service keys",
		"delete-security-group": "CF still lists the security group " + stratosDBGroup,
	} {
		t.Run(fail, func(t *testing.T) {
			t.Parallel()

			f := tdFakeWith(t)
			f.write(t, "fail-cf-"+fail, "")

			code, got := runTD(t, f, teardownDeploy.stratos)
			if code == 0 || refusedWith(got) != codeTeardownServiceDeleteFailed {
				t.Fatalf("stratos = %d, %q, want %s", code, got.steps(), codeTeardownServiceDeleteFailed)
			}

			if msg := got.finished(tdStepDeleteDatabase).Message; !strings.Contains(msg, want) {
				t.Errorf("the refusal %q does not say %q", msg, want)
			}

			if !f.held("stratos", tdOCF, "gate-passed") {
				t.Error("a refused teardown removed the Stratos marker")
			}
		})
	}
}

func TestTeardownStratosDryRunNamesTheKeysAndGroup(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.dry = true

	code, got := runTD(t, f, teardownDeploy.stratos)
	if code != 0 {
		t.Fatalf("a dry stratos = %d, %q", code, got.steps())
	}

	msg := got.finished(tdStepDeleteDatabase).Message
	for _, want := range []string{"dry run:", "cf delete-service-key -f", "cf delete-service -f --wait", "cf delete-security-group " + stratosDBGroup + " -f",
		"cf delete-security-group stratos-api -f", "cf delete-security-group stratos-app-ssh -f", "cf delete-security-group stratos-cf -f", "changed nothing",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the dry run's message %q does not name %q", msg, want)
		}
	}

	if calls := strings.Join(f.cfCalls(t), "\n"); strings.Contains(calls, "delete") {
		t.Errorf("a dry run deleted:\n%s", calls)
	}
}

func TestTeardownStratosVerifyWaitsForTheBroker(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.write(t, "svc-dep-lingers", "")

	code, got := runTD(t, f, teardownDeploy.stratos)
	if code == 0 || refusedWith(got) != codeTeardownVerifyFailed {
		t.Fatalf("stratos = %d, %q, want %s", code, got.steps(), codeTeardownVerifyFailed)
	}

	if !f.held("stratos", tdOCF, "gate-passed") {
		t.Error("a failed verify removed the Stratos marker")
	}

	// The record names the deployment, so the next verb waits for it too.
	code, got = runTD(t, f, teardownDeploy.ocfAddons)
	if code == 0 || refusedWith(got) != codeTeardownOrder {
		t.Fatalf("ocf-addons = %d, %q, want %s", code, got.steps(), codeTeardownOrder)
	}
}

func TestTeardownBlacksmithDeletesIndexedInstances(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownBlacksmith)

	code, got := runTD(t, f, teardownDeploy.blacksmith)
	if code != 0 {
		t.Fatalf("blacksmith = %d, %q", code, got.steps())
	}

	if f.broker.gotReq.ip != "192.0.2.80" || f.broker.gotReq.pass != tdBrokerPass {
		t.Errorf("the broker was asked at %q", f.broker.gotReq.ip)
	}

	if left := f.deps(t, "ocf"); !slices.Equal(left, []string{tdOCF + "-cf"}) {
		t.Errorf("the OCF director lists %q, want only CF", left)
	}

	if f.held("services", tdOCF, "blacksmith.passed") {
		t.Error("Blacksmith's marker is still there")
	}
}

// A bloc can be built without the OCF director's services. The unwind still
// runs their verbs, and each one finds nothing to remove.
func TestTeardownPassesServicesThatWereNeverBuilt(t *testing.T) {
	t.Parallel()

	for verb, run := range map[string]func(teardownDeploy, context.Context, Job) (int, error){
		verbTeardownOCFAddons:  teardownDeploy.ocfAddons,
		verbTeardownBlacksmith: teardownDeploy.blacksmith,
	} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			f := tdFakeWith(t)
			f.unwound(t, verb)
			f.write(t, "deps-ocf", lines(tdOCF+"-cf"))

			for _, m := range []string{"autoscaler.passed", "scheduler.passed", "blacksmith.passed", "gate-passed"} {
				must(t, os.Remove(filepath.Join(f.state, "services", tdOCF, m)))
			}

			code, got := runTD(t, f, run)
			if code != 0 {
				t.Fatalf("%s = %d, %q", verb, code, got.steps())
			}

			if got := f.terminates(t); len(got) != 0 {
				t.Errorf("genesis terminated %q", got)
			}

			for _, c := range f.calls(t) {
				if strings.Contains(c, "delete-deployment") {
					t.Errorf("a deployment was deleted: %q", c)
				}
			}

			if f.broker.gotReq.ip != "" {
				t.Error("the status page of a Blacksmith that was never built was read")
			}

			if left := f.deps(t, "ocf"); !slices.Equal(left, []string{tdOCF + "-cf"}) {
				t.Errorf("the OCF director lists %q, want only CF", left)
			}
		})
	}
}

// Genesis renders Blacksmith's manifest to clean up after its terminate,
// and the kit's cf-haproxy-ca feature reads CF's exodus data and haproxy
// CA for that render, so Blacksmith goes while CF still stands.
func TestTeardownBlacksmithGoesBeforeCF(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownOCFAddons)
	f.write(t, "deps-ocf", lines(tdOCF+"-cf", tdOCF+"-blacksmith", tdBrokerDep))

	logs := f.planLogs(t)
	if b, c := strings.Index(logs, verbTeardownBlacksmith+": "), strings.Index(logs, verbTeardownCF+": "); b < 0 || c < 0 || b > c {
		t.Errorf("the plan does not put %s before %s:\n%s", verbTeardownBlacksmith, verbTeardownCF, logs)
	}

	code, got := runTD(t, f, teardownDeploy.cfVerb)
	if code == 0 || refusedWith(got) != codeTeardownOrder {
		t.Fatalf("cf before blacksmith = %d, %q, want %s", code, got.steps(), codeTeardownOrder)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, verbTeardownBlacksmith+" comes before "+verbTeardownCF) {
		t.Errorf("the refusal says %q", msg)
	}

	code, got = runTD(t, f, teardownDeploy.blacksmith)
	if code != 0 {
		t.Fatalf("blacksmith while CF stands = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
	}

	if got := f.terminates(t); !slices.Equal(got, []string{tdOCF + " @blacksmith"}) {
		t.Errorf("terminates = %q", got)
	}

	code, got = runTD(t, f, teardownDeploy.cfVerb)
	if code != 0 {
		t.Fatalf("cf after blacksmith = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
	}

	if left := f.deps(t, "ocf"); len(left) != 0 {
		t.Errorf("the OCF director still lists %q", left)
	}
}

func TestTeardownBlacksmithLeavesAnUnknownDeployment(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownBlacksmith)
	f.write(t, "deps-ocf", lines(f.deps(t, "ocf")...)+"hand-made\n")

	code, got := runTD(t, f, teardownDeploy.blacksmith)
	if code == 0 || refusedWith(got) != codeTeardownInstanceDeleteFailed {
		t.Fatalf("blacksmith = %d, %q, want %s", code, got.steps(), codeTeardownInstanceDeleteFailed)
	}

	if !slices.Contains(f.deps(t, "ocf"), tdBrokerDep) || len(f.terminates(t)) != 0 {
		t.Error("the verb deleted something before it refused")
	}

	if msg := got.finished(tdStepDeleteInstances).Message; !strings.Contains(msg, "genesis "+tdOCF+" b --self --deployment=<deployment> delete-deployment") {
		t.Errorf("the refusal says %q", msg)
	}
}

func TestTeardownSweepDeletesOrphans(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownSweepDirectors)
	f.write(t, "orphans-ocf", lines("disk-o1"))
	f.write(t, "orphans-mgmt", lines("disk-m1", "disk-m2"))

	code, got := runTD(t, f, teardownDeploy.sweepDirectors)
	if code != 0 {
		t.Fatalf("sweep = %d, %q", code, got.steps())
	}

	if f.read(t, "orphans-ocf") != "" || f.read(t, "orphans-mgmt") != "" {
		t.Error("orphans are left")
	}

	g := tdFakeWith(t)
	g.unwound(t, verbTeardownSweepDirectors)
	g.write(t, "orphans-ocf", lines("disk-o1"))
	g.write(t, "stuck-orphans-ocf", "")

	code, got = runTD(t, g, teardownDeploy.sweepDirectors)
	if code == 0 || refusedWith(got) != codeTeardownSweepFailed {
		t.Fatalf("a stuck sweep = %d, %q, want %s", code, got.steps(), codeTeardownSweepFailed)
	}
}

func TestTeardownOCFBoshWaitsForTheSweepAndRetiresRecords(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownOCFBosh)
	f.write(t, "orphans-mgmt", lines("disk-m1"))
	recordStarted(t, filepath.Join(f.state, "ocf", tdOCF), verbOCFCreate, tdOCF+"-bosh")

	code, got := runTD(t, f, teardownDeploy.ocfBoshVerb)
	if code == 0 || refusedWith(got) != codeTeardownOrder {
		t.Fatalf("ocf-bosh with an orphan = %d, %q, want %s", code, got.steps(), codeTeardownOrder)
	}

	f.write(t, "orphans-mgmt", "")

	code, got = runTD(t, f, teardownDeploy.ocfBoshVerb)
	if code != 0 {
		t.Fatalf("ocf-bosh = %d, %q", code, got.steps())
	}

	if got := f.terminates(t); !slices.Equal(got, []string{tdOCF + " @bosh"}) {
		t.Errorf("terminates = %q", got)
	}

	if f.held("ocf", tdOCF, "gate-passed") || !f.held("ocf", tdOCF, "gate-passed.retired-20261209T100000Z") {
		t.Error("the OCF director's records were not retired")
	}

	if f.held("ocf", tdOCF, startedFile) {
		t.Error("the director that is gone still has the record of a create that has not finished")
	}
}

// The OCF director's persistent disk is orphaned on the mgmt director only
// once ocf-bosh deletes its deployment, after the sweep before it, so
// ocf-bosh sweeps the mgmt director itself, and a rerun after an
// interrupted sweep finishes it.
func TestTeardownOCFBoshSweepsTheDiskItOrphans(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownOCFBosh)
	f.write(t, "orphans-after-"+tdOCFBosh, lines("disk-director"))

	code, got := runTD(t, f, teardownDeploy.ocfBoshVerb)
	if code != 0 {
		t.Fatalf("ocf-bosh = %d, %q", code, got.steps())
	}

	var steps []string

	for _, s := range got.steps() {
		if name, ok := strings.CutPrefix(s, "step_finished "); ok {
			steps = append(steps, strings.TrimSuffix(name, " succeeded"))
		}
	}

	want := []string{blocStepRender, blocStepPreflight, tdStepTerminate, tdStepSweep, tdStepVerify}
	if !slices.Equal(steps, want) {
		t.Errorf("steps = %q, want %q", steps, want)
	}

	if f.read(t, "orphans-mgmt") != "" {
		t.Error("the OCF director's disk is left orphaned on the mgmt director")
	}

	// A rerun once the deployment is gone and its disk still orphaned, as
	// after a sweep that was cut short.
	g := tdFakeWith(t)
	g.unwound(t, verbTeardownRescue)
	g.write(t, "orphans-mgmt", lines("disk-director"))

	code, got = runTD(t, g, teardownDeploy.ocfBoshVerb)
	if code != 0 {
		t.Fatalf("a rerun of ocf-bosh = %d, %q", code, got.steps())
	}

	if g.read(t, "orphans-mgmt") != "" {
		t.Error("the rerun left the disk orphaned")
	}

	h := tdFakeWith(t)
	h.unwound(t, verbTeardownOCFBosh)
	h.write(t, "orphans-after-"+tdOCFBosh, lines("disk-director"))
	h.write(t, "stuck-orphans-mgmt", "")

	code, got = runTD(t, h, teardownDeploy.ocfBoshVerb)
	if code == 0 || refusedWith(got) != codeTeardownSweepFailed {
		t.Fatalf("a stuck sweep = %d, %q, want %s", code, got.steps(), codeTeardownSweepFailed)
	}

	d := tdFakeWith(t)
	d.unwound(t, verbTeardownOCFBosh)
	d.write(t, "orphans-after-"+tdOCFBosh, lines("disk-director"))
	d.dry = true

	code, got = runTD(t, d, teardownDeploy.ocfBoshVerb)
	if code != 0 {
		t.Fatalf("a dry ocf-bosh = %d, %q", code, got.steps())
	}

	if msg := got.finished(tdStepSweep).Message; !strings.HasPrefix(msg, "dry run: would delete") {
		t.Errorf("the dry sweep says %q", msg)
	}

	if strings.Contains(d.read(t, "calls"), "clean-up") {
		t.Error("a dry run cleaned up a director")
	}
}

func TestTeardownRefusesWhileBusyOrDown(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownCF)

	dir := filepath.Join(f.state, tdState, testBlocBloc)
	must(t, os.MkdirAll(dir, 0o700))

	held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own lock
	must(t, err)
	must(t, lockOut(held))

	code, got := runTD(t, f, teardownDeploy.cfVerb)
	if code == 0 || refusedWith(got) != codeTeardownBusy {
		t.Fatalf("cf under a held lock = %d, %q, want %s", code, got.steps(), codeTeardownBusy)
	}

	must(t, held.Close())

	// A fresh bloc, since a process another test forks can hold the closed
	// lock for a moment.
	g := tdFakeWith(t)
	g.unwound(t, verbTeardownCF)
	g.write(t, "down-mgmt", "")

	code, got = runTD(t, g, teardownDeploy.cfVerb)
	if code == 0 || refusedWith(got) != codeTeardownDirectorDown {
		t.Fatalf("cf with the director down = %d, %q, want %s", code, got.finished(blocStepPreflight).Message, codeTeardownDirectorDown)
	}
}

// The bloc's teardown lock is held by a teardown, and shared by every job
// that changes one of the bloc's environments, so the refusal names both.
func TestTeardownDoesNotCallAChangeOfAnEnvironmentATeardown(t *testing.T) {
	t.Parallel()

	for name, hold := range map[string]func(t *testing.T, f *tdFake) func(){
		"a job that changes an environment": func(t *testing.T, f *tdFake) func() {
			t.Helper()

			l := envLocks{stateHome: f.state, procs: func() ([]mgmtProc, error) { return nil, nil }}
			release, err := l.claim(context.Background(), genesisTarget{name: testBlocBloc + "-ocf", dir: filepath.Join(t.TempDir(), "cf")})
			must(t, err)

			return release
		},
		"another teardown": func(t *testing.T, f *tdFake) func() {
			t.Helper()

			dir := filepath.Join(f.state, tdState, testBlocBloc)
			must(t, os.MkdirAll(dir, 0o700))

			held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own lock
			must(t, err)
			must(t, lockOut(held))

			return func() { unlockClose(held) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := tdFakeWith(t)
			f.unwound(t, verbTeardownCF)
			t.Cleanup(hold(t, f))

			code, got := runTD(t, f, teardownDeploy.cfVerb)
			if code == 0 || refusedWith(got) != codeTeardownBusy {
				t.Fatalf("cf under a held lock = %d, %q, want %s", code, got.steps(), codeTeardownBusy)
			}

			want := "another job holds the teardown lock of bloc " + testBlocBloc + ", either a teardown or a job that is changing one of its environments"
			if msg := got.finished(blocStepPreflight).Message; !strings.HasSuffix(msg, want) {
				t.Errorf("the refusal %q, want it to end %q", msg, want)
			}
		})
	}
}

// A teardown also holds the lock of each environment that a create or an
// update of the bloc works under, so neither starts beside the other.
func TestTeardownRefusesWhileAnEnvironmentIsBuilt(t *testing.T) {
	t.Parallel()

	for _, c := range [][2]string{
		{"mgmt", testBlocBloc + "-mgmt"}, {"ocf", testBlocBloc + "-ocf"}, {cfState, testBlocBloc + "-ocf"},
		{vaultState, testBlocBloc + "-mgmt"}, {servicesState, testBlocBloc + "-mgmt"}, {servicesState, testBlocBloc + "-ocf"},
	} {
		t.Run(filepath.Join(c[0], c[1]), func(t *testing.T) {
			t.Parallel()

			f := tdFakeWith(t)
			f.unwound(t, verbTeardownCF)

			dir := filepath.Join(f.state, c[0], c[1])
			must(t, os.MkdirAll(dir, 0o700))

			held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own lock
			must(t, err)
			must(t, lockOut(held))
			t.Cleanup(func() { unlockClose(held) })

			code, got := runTD(t, f, teardownDeploy.cfVerb)
			if code == 0 || refusedWith(got) != codeTeardownBusy {
				t.Fatalf("cf beside a build = %d, %q, want %s", code, got.steps(), codeTeardownBusy)
			}
		})
	}
}

func TestTeardownWaitsBrieflyForALockThatFrees(t *testing.T) {
	t.Parallel()

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownCF)

	dir := filepath.Join(f.state, tdState, testBlocBloc)
	must(t, os.MkdirAll(dir, 0o700))

	held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own lock
	must(t, err)
	must(t, lockOut(held))

	freed := time.AfterFunc(300*time.Millisecond, func() { _ = held.Close() })
	t.Cleanup(func() { freed.Stop() })

	code, got := runTD(t, f, teardownDeploy.cfVerb)
	if code != 0 {
		t.Fatalf("cf with a lock that frees = %d, %q, %q", code, got.steps(), got.finished(blocStepPreflight).Message)
	}
}

func TestBrokerStatusReadsOverTLSAndPlain(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "blacksmith" || pass != tdBrokerPass || r.URL.Path != "/b/status" {
			http.Error(w, "no", http.StatusUnauthorized)

			return
		}

		_, _ = io.WriteString(w, `{"instances":{}}`)
	})

	for _, tls := range []bool{true, false} {
		srv := httptest.NewUnstartedServer(handler)
		if tls {
			srv.StartTLS()
		} else {
			srv.Start()
		}

		t.Cleanup(srv.Close)

		req := brokerRequest{ip: "192.0.2.80", url: "http://example.com:80", user: "blacksmith", pass: tdBrokerPass}
		if tls {
			req.ca = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
		}

		var dialed string

		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialed = addr

			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}

		body, err := brokerStatus(t.Context(), req, dial)
		if err != nil || string(body) != `{"instances":{}}` {
			t.Fatalf("tls %v: status = %q, %v", tls, body, err)
		}

		if want := map[bool]string{true: "192.0.2.80:443", false: "192.0.2.80:80"}[tls]; dialed != want {
			t.Errorf("tls %v dialed %q, want %q", tls, dialed, want)
		}
	}

	if _, err := statusDeployments([]byte(`{"plans":{}}`), codeTeardownInstanceDeleteFailed); err == nil {
		t.Error("a page with no instances passed")
	}

}

// The OCF env's own CPI is a cpi config on the mgmt director that genesis
// names <env>.pve.bosh, apart from the <env>.bosh configs its terminate
// removes, so it outlived the OCF director. teardown.ocf-bosh removes it
// once the OCF director is gone, and leaves the mgmt director's own cpi
// config, and every other config, alone.
func TestTeardownOCFBoshRemovesTheOCFDirectorsCPIConfig(t *testing.T) {
	t.Parallel()

	cpi := tdOCF + ".pve.bosh"
	own := []string{"cpi " + tdMgmt + ".pve.bosh.director", "cloud " + tdMgmt + ".hosted.seed", "cpi " + tdMgmt + "-other.pve.bosh"}

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownOCFBosh)
	f.write(t, "configs-mgmt", lines(append([]string{"cpi " + cpi}, own...)...))

	code, got := runTD(t, f, teardownDeploy.ocfBoshVerb)
	if code != 0 {
		t.Fatalf("ocf-bosh = %d, %q, %q", code, got.steps(), got.finished(tdStepTerminate).Message)
	}

	if msg := got.finished(tdStepTerminate).Message; !strings.Contains(msg, "removed the cpi config "+cpi+" on the mgmt director") {
		t.Errorf("the terminate says %q", msg)
	}

	if left := f.lines(t, "configs-mgmt"); !slices.Equal(left, own) {
		t.Errorf("the mgmt director's configs = %q, want %q", left, own)
	}

	// One an earlier run left blocks the verbs after it, and a rerun
	// removes it without a terminate.
	g := tdFakeWith(t)
	g.unwound(t, verbTeardownRescue)
	g.write(t, "configs-mgmt", lines(append([]string{"cpi " + cpi}, own...)...))

	if logs := g.planLogs(t); !strings.Contains(logs, verbTeardownOCFBosh+": would remove the cpi config "+cpi+" on the mgmt director") {
		t.Errorf("the plan does not name the cpi config:\n%s", logs)
	}

	code, got = runTD(t, g, teardownDeploy.ocfBoshVerb)
	if code != 0 {
		t.Fatalf("an ocf-bosh rerun = %d, %q", code, got.steps())
	}

	if len(g.terminates(t)) != 0 {
		t.Errorf("the rerun terminated %q", g.terminates(t))
	}

	if left := g.lines(t, "configs-mgmt"); !slices.Equal(left, own) {
		t.Errorf("after the rerun, the mgmt director's configs = %q, want %q", left, own)
	}
}

// cf.create and the services tier give the OCF director the runtime
// config ocfp-dns-aliases for CF's domains, which no genesis terminate
// removes. The services go before CF, so teardown.cf removes it once the
// OCF director no longer lists CF, and the verbs before it leave it.
func TestTeardownCFRemovesTheDNSAliases(t *testing.T) {
	t.Parallel()

	aliases := "runtime ocfp-dns-aliases"
	other := []string{"runtime bosh.dns", "cloud " + tdOCF + ".bosh-dns"}

	f := tdFakeWith(t)
	f.unwound(t, verbTeardownBlacksmith)
	f.write(t, "configs-ocf", lines(append([]string{aliases}, other...)...))

	code, got := runTD(t, f, teardownDeploy.blacksmith)
	if code != 0 {
		t.Fatalf("blacksmith = %d, %q", code, got.steps())
	}

	if !slices.Contains(f.lines(t, "configs-ocf"), aliases) {
		t.Fatal("teardown.blacksmith removed the DNS aliases CF's domains still need")
	}

	if logs := f.planLogs(t); !strings.Contains(logs, verbTeardownCF+": would then remove the runtime config ocfp-dns-aliases on the OCF director, which ocfp gave it for CF's domains") {
		t.Errorf("the plan does not name the DNS aliases:\n%s", logs)
	}

	code, got = runTD(t, f, teardownDeploy.cfVerb)
	if code != 0 {
		t.Fatalf("cf = %d, %q, %q", code, got.steps(), got.finished(tdStepTerminate).Message)
	}

	if msg := got.finished(tdStepTerminate).Message; !strings.Contains(msg, "removed the runtime config ocfp-dns-aliases on the OCF director, which ocfp gave it for CF's domains") {
		t.Errorf("the terminate says %q", msg)
	}

	if left := f.lines(t, "configs-ocf"); !slices.Equal(left, other) {
		t.Errorf("the OCF director's configs = %q, want %q", left, other)
	}

	if logs := f.planLogs(t); strings.Contains(logs, "ocfp-dns-aliases") {
		t.Errorf("the plan still names the DNS aliases:\n%s", logs)
	}
}
