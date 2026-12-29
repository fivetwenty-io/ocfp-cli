//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// dropKits removes the kit tarballs of the named services, as a fresh
// bastion's repositories hold none.
func (f *servicesFake) dropKits(t *testing.T, names ...string) {
	t.Helper()

	for _, n := range names {
		kit := testSvcKits[n]
		must(t, os.Remove(filepath.Join(f.repos, n, ".genesis", "kits", kit[0]+"-"+kit[1]+".tar.gz")))
	}
}

// wantFetches checks that fetch-kit ran once for each named service, in
// order, in that service's repository, with the kit and release its env
// file pins.
func wantFetches(t *testing.T, f *servicesFake, names ...string) {
	t.Helper()

	want := make([]string, 0, len(names))
	for _, n := range names {
		want = append(want, n+" "+testSvcKits[n][0]+"/"+testSvcKits[n][1])
	}

	if got := f.lines(t, "fetches"); !slices.Equal(got, want) {
		t.Errorf("fetch-kit ran with\n%q\nwant\n%q", got, want)
	}
}

// On a fresh bastion no service repository holds its kit, so the mgmt
// tier's preflight fetches each pinned release before genesis loads an env.
func TestServicesMgmtFetchesEachPinnedKit(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.dropKits(t, servicesMgmtNames...)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantFetches(t, f, "shield", "prometheus", "doomsday", "concourse", "jumpbox")

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "genesis fetched kits shield/2.3.0, prometheus/3.0.1, doomsday/1.1.0, concourse/6.0.0, and jumpbox/3.1.0") {
		t.Errorf("preflight said %q", msg)
	}
}

// The OCF tier fetches by the kit each service names, which for the
// autoscaler is not its repository's name.
func TestServicesOCFFetchesEachPinnedKit(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)
	f.dropKits(t, servicesOCFNames...)

	code, got := runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantFetches(t, f, "blacksmith", "autoscaler", "scheduler")
}

func TestServicesLeaveHeldKitsAlone(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.dropKits(t, "doomsday")

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantFetches(t, f, "doomsday")

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "genesis fetched kit doomsday/1.1.0") {
		t.Errorf("preflight said %q", msg)
	}
}

// A kit checkout linked into a repository is never fetched.
func TestServicesSkipADevLinkedKit(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.devKits = map[string]bool{"shield": true, "jumpbox": true}
	f.dropKits(t, servicesMgmtNames...)

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantFetches(t, f, "prometheus", "doomsday", "concourse")
}

func TestServicesRefuseAKitGenesisCannotFetch(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.dropKits(t, "prometheus")
	f.write(t, "fail-fetch-prometheus", "[FATAL] Unable to locate v3.0.1 of prometheus kit\n")

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, mgmtenv.CodeKitFetchFailed)

	msg := got.finished(blocStepPreflight).Message
	for _, want := range []string{"the prometheus service", "prometheus/3.0.1", "Unable to locate v3.0.1 of prometheus kit"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal %q lacks %q", msg, want)
		}
	}

	for _, c := range f.lines(t, "calls") {
		if !strings.HasPrefix(c, mgmtRepo+" ") {
			t.Errorf("genesis loaded an env after a failed fetch: %q", c)
		}
	}
}

func TestServicesRefuseAFetchThatLeavesNoKit(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.dropKits(t, "concourse")
	f.write(t, "fetch-nothing", "")

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, mgmtenv.CodeKitFetchFailed)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "the concourse service") || !strings.Contains(msg, "concourse/6.0.0") {
		t.Errorf("the refusal %q names no service or kit", msg)
	}
}
