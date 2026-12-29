//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
)

const testSvcMgmt = testBlocBloc + "-mgmt"

// mgmtRecorded are the services of the mgmt tier that hold a record naming
// their own deployment, in the order the verbs run them.
func (f *servicesFake) mgmtRecorded(t *testing.T) []string {
	t.Helper()

	var out []string

	for _, name := range servicesMgmtNames {
		data, err := os.ReadFile(f.stateOf(testSvcMgmt, serviceRecord(name)))
		if os.IsNotExist(err) {
			continue
		}

		must(t, err)

		if !strings.Contains(string(data), `"deployment":"`+testSvcMgmt+"-"+name+`"`) {
			t.Errorf("the record of %s holds %q", name, data)
		}

		out = append(out, name)
	}

	return out
}

// buildMgmt builds the mgmt tier.
func (f *servicesFake) buildMgmt(t *testing.T) {
	t.Helper()

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}
}

// before leaves the state of an ocfp that kept no service records.
func (f *servicesFake) before(t *testing.T) {
	t.Helper()

	for _, name := range servicesMgmtNames {
		must(t, os.RemoveAll(f.stateOf(testSvcMgmt, serviceRecord(name))))
	}
}

// refuseAfterTheListing has the mgmt preflight refuse at a check that comes
// after it has read the director's list.
func (f *servicesFake) refuseAfterTheListing(t *testing.T, tier servicesTier) {
	t.Helper()

	caps := f.caps
	f.caps = map[string][]string{}

	code, got := runServices(t, f, tier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesApproleDenied)

	f.caps = caps
}

// The record says that this host deployed the service, so it is there before
// the deploy, stays when the deploy fails, and stays once the service passed.
func TestServicesRecordEachServiceTheyDeploy(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.write(t, "fail-prometheus-deploy", "")

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, "prometheus", blocenv.CodeServicesPrometheusFailed)

	if rec := f.mgmtRecorded(t); !slices.Equal(rec, []string{"shield", "prometheus"}) {
		t.Errorf("the failed create recorded %q", rec)
	}

	must(t, os.Remove(filepath.Join(f.out, "fail-prometheus-deploy")))
	f.buildMgmt(t)

	if rec := f.mgmtRecorded(t); !slices.Equal(rec, servicesMgmtNames) {
		t.Errorf("the finished tier has records of %q", rec)
	}
}

// An earlier ocfp left only the marker of each service. The service whose
// env file is written again loses its marker in a preflight that may then
// fail, so the record is written first.
func TestServicesRecordWhatAnEarlierReleaseMarked(t *testing.T) {
	t.Parallel()

	for _, tier := range []servicesTier{servicesMgmtTier, servicesMgmtUpdateTier} {
		t.Run(tier.verb, func(t *testing.T) {
			t.Parallel()

			f := servicesFakeWith(t)
			f.buildMgmt(t)
			f.before(t)

			must(t, os.Remove(filepath.Join(f.repos, "doomsday", testSvcMgmt+".yml")))
			f.refuseAfterTheListing(t, tier)

			if exists(filepath.Dir(f.stateOf(testSvcMgmt, "x")), "doomsday.passed") {
				t.Fatal("the new env file left its service's marker, so the test shows nothing")
			}

			if rec := f.mgmtRecorded(t); !slices.Equal(rec, servicesMgmtNames) {
				t.Errorf("the markers became records of %q", rec)
			}
		})
	}
}

// Only a service's own marker makes its record. The gate marker and the
// record of an update name no service, and a teardown by an earlier ocfp
// left the latter behind for a tier that was gone.
func TestServicesRecordNothingWithoutAServicesMarker(t *testing.T) {
	t.Parallel()

	for _, names := range [][]string{{updatePendingFile}, {"gate-passed", updatePendingFile}} {
		t.Run(strings.Join(names, " and "), func(t *testing.T) {
			t.Parallel()

			f := servicesFakeWith(t)
			f.buildMgmt(t)
			must(t, os.RemoveAll(filepath.Join(f.state, servicesState)))
			must(t, os.MkdirAll(filepath.Dir(f.stateOf(testSvcMgmt, "x")), 0o700))

			for _, name := range names {
				must(t, os.WriteFile(f.stateOf(testSvcMgmt, name), nil, 0o600))
			}

			f.refuseAfterTheListing(t, servicesMgmtTier)

			if rec := f.mgmtRecorded(t); rec != nil {
				t.Errorf("%q made records of %q", names, rec)
			}
		})
	}
}

// The record of a service that the director lost says nothing about a
// deployment that turns up later under the same name.
func TestServicesDropTheRecordOfAServiceTheDirectorLost(t *testing.T) {
	t.Parallel()

	for name, prepare := range map[string]func(*servicesFake, *testing.T){
		"recorded": func(*servicesFake, *testing.T) {},
		"marked":   (*servicesFake).before,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := servicesFakeWith(t)
			f.buildMgmt(t)
			prepare(f, t)

			f.list(t, slices.DeleteFunc(f.lines(t, "listed"), func(d string) bool { return d == testSvcMgmt+"-doomsday" })...)
			f.refuseAfterTheListing(t, servicesMgmtTier)

			if rec := f.mgmtRecorded(t); !slices.Equal(rec, []string{"shield", "prometheus", "concourse", "jumpbox"}) {
				t.Errorf("the host holds records of %q", rec)
			}
		})
	}
}
