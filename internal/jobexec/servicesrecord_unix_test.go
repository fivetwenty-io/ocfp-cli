//go:build unix

package jobexec

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

			code, got := runServices(t, f, servicesMgmtTier)
			wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesStateMissing)
			wantInOrder(t, got.finished(blocStepPreflight).Message, f.state, testSvcMgmt+"-shield", "no record of deploying them", verbServicesMgmtUpdate+" takes over")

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

// finished has the director hold the manifest of each named service of the
// mgmt tier, as it does once a deploy of the service finished.
func (f *servicesFake) finished(t *testing.T, names ...string) {
	t.Helper()

	for _, name := range names {
		f.write(t, "manifest-"+name+".json", `{"Tables":null,"Blocks":["name: `+testSvcMgmt+"-"+name+`\ninstance_groups:\n- name: `+name+`\n  instances: 1\n"]}`)
	}
}

// loseState removes everything the host keeps of the tier, as a rebuilt host
// has, and forgets the calls so far.
func (f *servicesFake) loseState(t *testing.T) {
	t.Helper()

	must(t, os.RemoveAll(filepath.Join(f.state, servicesState)))
	must(t, os.Remove(filepath.Join(f.out, "calls")))
}

// A host that lost its state updates a tier whose every service finished a
// deploy, and holds its records again.
func TestServicesUpdateTakesOverATierWithNoRecords(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.buildMgmt(t)
	f.loseState(t)
	f.finished(t, servicesMgmtNames...)

	code, got := runServices(t, f, servicesMgmtUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "no record of deploying") {
		t.Errorf("the preflight does not say that the records were lost: %q", msg)
	}

	if deploys := deploysOf(f.lines(t, "calls")); len(deploys) != len(servicesMgmtNames) {
		t.Errorf("deploys %q", deploys)
	}

	if rec := f.mgmtRecorded(t); !slices.Equal(rec, servicesMgmtNames) {
		t.Errorf("the update left records of %q", rec)
	}
}

// The records are there from the update's start, so what it did not reach
// is still known as this host's.
func TestServicesUpdateRecordsTheWholeTierItTakesOver(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.buildMgmt(t)
	f.loseState(t)
	f.finished(t, servicesMgmtNames...)
	f.write(t, "fail-shield-deploy", "")

	code, got := runServices(t, f, servicesMgmtUpdateTier)
	wantRefused(t, code, got, "shield", blocenv.CodeServicesShieldFailed)

	if rec := f.mgmtRecorded(t); !slices.Equal(rec, servicesMgmtNames) {
		t.Errorf("the failed update left records of %q", rec)
	}

	must(t, os.Remove(filepath.Join(f.out, "fail-shield-deploy")))

	code, got = runServices(t, f, servicesMgmtUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}
}

// A service that no deploy ever finished has nothing to update. An update
// record that a teardown by an earlier ocfp left behind changes nothing,
// since it does not say whose the tier is.
func TestServicesUpdateRefusesATierNoDeployFinished(t *testing.T) {
	t.Parallel()

	for _, pending := range []bool{false, true} {
		f := servicesFakeWith(t)
		f.buildMgmt(t)
		f.loseState(t)
		f.finished(t, "shield", "prometheus", "doomsday", "concourse")

		if pending {
			must(t, os.MkdirAll(filepath.Dir(f.stateOf(testSvcMgmt, "x")), 0o700))
			must(t, os.WriteFile(f.stateOf(testSvcMgmt, updatePendingFile), nil, 0o600))
		}

		code, got := runServices(t, f, servicesMgmtUpdateTier)
		wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesMissing)

		wantInOrder(t, got.finished(blocStepPreflight).Message, f.state, testSvcMgmt+"-jumpbox", "no manifest", "docs/deployment-records.md")

		if deploys := deploysOf(f.lines(t, "calls")); len(deploys) != 0 {
			t.Errorf("the refused update deployed %q", deploys)
		}

		if rec := f.mgmtRecorded(t); rec != nil {
			t.Errorf("the refused update recorded %q", rec)
		}
	}
}

// A tier that create has not finished is create's to go on with, whatever
// manifests the director holds.
func TestServicesUpdateRefusesATierItsCreateHasNotFinished(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.write(t, "deploy-vms-jumpbox", rows())

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, "jumpbox", blocenv.CodeServicesJumpboxFailed)

	f.finished(t, servicesMgmtNames...)
	must(t, os.Remove(filepath.Join(f.out, "calls")))

	code, got = runServices(t, f, servicesMgmtUpdateTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesMissing)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, verbServicesMgmtCreate+" goes on with it") {
		t.Errorf("the preflight said %q", msg)
	}

	if deploys := deploysOf(f.lines(t, "calls")); len(deploys) != 0 {
		t.Errorf("the refused update deployed %q", deploys)
	}
}

// An update that an earlier ocfp left partway goes on after the upgrade. The
// services it had not reached hold neither marker nor record.
func TestServicesUpdateFinishesWhatAnEarlierReleaseLeft(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	failMgmtUpdateAtPrometheus(t, f)
	f.before(t)
	f.finished(t, servicesMgmtNames...)

	code, got := runServices(t, f, servicesMgmtUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if deploys := deploysOf(f.lines(t, "calls")); len(deploys) != len(servicesMgmtNames)-1 {
		t.Errorf("deploys %q", deploys)
	}

	if rec := f.mgmtRecorded(t); !slices.Equal(rec, servicesMgmtNames) {
		t.Errorf("the update left records of %q", rec)
	}
}

// A service that the director lists and this host never recorded may be
// somebody else's and work, so create deploys nothing over it and changes no
// record.
func TestServicesCreateRefusesATierItNeverDeployed(t *testing.T) {
	t.Parallel()

	for name, listed := range map[string][]string{
		"the whole tier": servicesMgmtNames,
		"one service":    {"concourse"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := servicesFakeWith(t)
			f.list(t, prefixAll(testSvcMgmt+"-", listed)...)

			// The second run finds what the first left, and is refused too.
			for range 2 {
				code, got := runServices(t, f, servicesMgmtTier)
				wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesStateMissing)

				msg := got.finished(blocStepPreflight).Message
				wantInOrder(t, msg, f.state, testSvcMgmt+"-concourse", "no record of deploying", "docs/deployment-records.md")

				if whole := len(listed) == len(servicesMgmtNames); strings.Contains(msg, verbServicesMgmtUpdate) != whole {
					t.Errorf("the refusal %q names the update, want %v", msg, whole)
				}

				if strings.Contains(msg, envAdoptExisting) || strings.Contains(msg, ".started") {
					t.Errorf("the refusal %q says how to get past it", msg)
				}
			}

			for _, c := range f.lines(t, "calls") {
				if !strings.Contains(c, " bosh ") {
					t.Errorf("the refused create ran %q", c)
				}
			}

			if rec := f.mgmtRecorded(t); rec != nil {
				t.Errorf("the refused create recorded %q", rec)
			}
		})
	}
}

// The ocf tier is refused the same way, by the OCF director's list.
func TestServicesCreateRefusesAnOCFServiceItNeverDeployed(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)
	f.list(t, testBlocBloc+"-ocf-cf", testBlocBloc+"-ocf-autoscaler")

	code, got := runServices(t, f, servicesOCFTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesStateMissing)
	wantInOrder(t, got.finished(blocStepPreflight).Message, f.state, "the OCF director lists "+testBlocBloc+"-ocf-autoscaler, but", "no record of deploying it", "docs/deployment-records.md")
}

// The gate marker belongs to the tier that is there, so a refusal keeps it.
func TestServicesCreateRefusedForAMissingRecordKeepsTheGate(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.buildMgmt(t)
	f.before(t)
	must(t, os.Remove(f.stateOf(testSvcMgmt, "jumpbox.passed")))

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesStateMissing)

	if !exists(filepath.Dir(f.stateOf(testSvcMgmt, "x")), "gate-passed") {
		t.Error("the refused create removed the gate marker")
	}
}

// A record that names another deployment does not count, and the refusal
// says so.
func TestServicesCreateRefusesARecordOfAnotherDeployment(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.list(t, testSvcMgmt+"-shield")
	must(t, os.MkdirAll(filepath.Dir(f.stateOf(testSvcMgmt, "x")), 0o700))
	must(t, os.WriteFile(f.stateOf(testSvcMgmt, serviceRecord("shield")), []byte(`{"verb":"services.mgmt.create","deployment":"other-mgmt-shield"}`+"\n"), 0o600))

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesStateMissing)
	wantInOrder(t, got.finished(blocStepPreflight).Message, f.state, "does not count, since "+errOtherDeployment.Error())
}

// A request that adopts what stands there is this host's word for all of it,
// so a run that fails partway goes on without asking again.
func TestServicesCreateAdoptsATierTheRequestNames(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.list(t, prefixAll(testSvcMgmt+"-", servicesMgmtNames)...)
	f.write(t, "fail-shield-deploy", "")
	f.s.adopt = true

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, "shield", blocenv.CodeServicesShieldFailed)

	if rec := f.mgmtRecorded(t); !slices.Equal(rec, servicesMgmtNames) {
		t.Errorf("the adoption recorded %q", rec)
	}

	must(t, os.Remove(filepath.Join(f.out, "fail-shield-deploy")))
	f.s.adopt = false

	f.buildMgmt(t)
}

// An adoption that the preflight refuses has changed nothing and records
// nothing.
func TestServicesCreateRecordsNoAdoptionItRefuses(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.list(t, prefixAll(testSvcMgmt+"-", servicesMgmtNames)...)
	f.s.adopt = true
	f.refuseAfterTheListing(t, servicesMgmtTier)

	if rec := f.mgmtRecorded(t); rec != nil {
		t.Errorf("the refused adoption recorded %q", rec)
	}
}

// The state an earlier ocfp leaves is enough to go on: its markers, a
// service whose env file changed, and a preflight that failed in between.
func TestServicesCreateGoesOnAfterAnUpgradeAndAFailedPreflight(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.write(t, "fail-jumpbox-deploy", "")

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, "jumpbox", blocenv.CodeServicesJumpboxFailed)

	f.before(t)
	must(t, os.Remove(filepath.Join(f.out, "fail-jumpbox-deploy")))
	must(t, os.Remove(filepath.Join(f.repos, "doomsday", testSvcMgmt+".yml")))
	f.refuseAfterTheListing(t, servicesMgmtTier)

	f.buildMgmt(t)
}

//nolint:paralleltest // it sets the environment
func TestHostServicesDeployReadsTheAdoptRequest(t *testing.T) {
	for value, want := range map[string]bool{"true": true, "": false, "false": false, "1": false, "TRUE": false} {
		t.Setenv(envAdoptExisting, value)

		if got := hostServicesDeploy().adopt; got != want {
			t.Errorf("%s=%q adopts %v, want %v", envAdoptExisting, value, got, want)
		}
	}
}

// What bosh prints for a director that does not let the login read the
// deployment, and for one that has stopped answering.
const (
	askedHidden = `{"Lines":["Finding deployment 'x':\n Director responded with non-successful status code '401' response '{\"code\":600000,\"description\":\"Require one of the scopes: bosh.admin\"}\\n'"]}`
	askedNoCode = `{"Lines":["Finding deployment 'x':\n Director responded with non-successful status code '404' response 'Endpoint not found\n'"]}`
	askedDown   = `{"Lines":["Fetching info: Performing request GET '/info': connect: connection refused"]}`
)

// hold leaves the named services of the mgmt tier out of the director's list
// and has it answer what for each of them.
func (f *servicesFake) hold(t *testing.T, what string, services ...string) {
	t.Helper()

	hidden := prefixAll(testSvcMgmt+"-", services)
	for _, d := range hidden {
		f.write(t, "asked-"+d, what)
	}

	f.list(t, slices.DeleteFunc(f.lines(t, "listed"), func(d string) bool { return slices.Contains(hidden, d) })...)
}

// envFiles are the services of the mgmt tier whose env file is there.
func (f *servicesFake) envFiles() []string {
	return slices.DeleteFunc(slices.Clone(servicesMgmtNames), func(name string) bool {
		return !exists(filepath.Join(f.repos, name), testSvcMgmt+".yml")
	})
}

// A director leaves what the login may not read out of its list, so a service
// missing from the list may be there and work. The verbs go on only with the
// director's word that it is not, and a refusal has written nothing.
func TestServicesRefuseAServiceTheDirectorDoesNotSettle(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answer   string
		services []string
		code     string
		says     string
	}{
		"a login that sees nothing":           {askedHidden, servicesMgmtNames, blocenv.CodeServicesStateMissing, "may not read"},
		"a login with one team's scope":       {askedHidden, []string{"concourse"}, blocenv.CodeServicesStateMissing, "may not read"},
		"a director that has stopped":         {askedDown, []string{"concourse"}, blocenv.CodeServicesPreflightFailed, "genesis exited 1"},
		"a 404 that is not the director's":    {askedNoCode, []string{"concourse"}, blocenv.CodeServicesPreflightFailed, "genesis exited 1"},
		"genesis failing with nothing to say": {"", []string{"concourse"}, blocenv.CodeServicesPreflightFailed, "genesis exited 1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := servicesFakeWith(t)
			f.hold(t, tc.answer, tc.services...)

			code, got := runServices(t, f, servicesMgmtTier)
			wantRefused(t, code, got, blocStepPreflight, tc.code)
			wantInOrder(t, got.finished(blocStepPreflight).Message, f.state, "director does not list "+testSvcMgmt+"-", tc.says)

			if rec := f.mgmtRecorded(t); rec != nil {
				t.Errorf("the refused create recorded %q", rec)
			}

			if files := f.envFiles(); len(files) != 0 {
				t.Errorf("the refused create wrote the env files of %q", files)
			}

			for _, c := range f.lines(t, "calls") {
				if !strings.HasPrefix(c, "bosh bosh --self ") {
					t.Errorf("the refused create ran %q", c)
				}
			}
		})
	}
}

// A tier this host built keeps every record while the director leaves one of
// its services open, for either verb, and goes on once it lists it again. A
// service that the director says is gone keeps its record until every other
// one is settled.
func TestServicesKeepTheRecordsUntilTheDirectorSettlesThemAll(t *testing.T) {
	t.Parallel()

	for _, tier := range []servicesTier{servicesMgmtTier, servicesMgmtUpdateTier} {
		for name, tc := range map[string]struct{ answer, code string }{
			"hidden":             {askedHidden, blocenv.CodeServicesStateMissing},
			"no answer":          {askedDown, blocenv.CodeServicesPreflightFailed},
			"a 404 with no code": {askedNoCode, blocenv.CodeServicesPreflightFailed},
		} {
			t.Run(tier.verb+" "+name, func(t *testing.T) {
				t.Parallel()

				f := servicesFakeWith(t)
				f.buildMgmt(t)

				listed := f.lines(t, "listed")

				f.hold(t, tc.answer, "doomsday")
				f.list(t, slices.DeleteFunc(f.lines(t, "listed"), func(d string) bool { return d == testSvcMgmt+"-shield" })...)

				code, got := runServices(t, f, tier)
				wantRefused(t, code, got, blocStepPreflight, tc.code)

				if rec := f.mgmtRecorded(t); !slices.Equal(rec, servicesMgmtNames) {
					t.Errorf("the refused run left records of %q", rec)
				}

				f.list(t, listed...)

				code, got = runServices(t, f, servicesMgmtUpdateTier)
				if code != 0 {
					t.Errorf("the update of the tier it built ends with %d: %q", code, got.logs)
				}
			})
		}
	}
}

// A run stopped between two questions has dropped no record, not even that of
// the service the director already said is gone.
func TestServicesStoppedBetweenTwoQuestionsKeepEveryRecord(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.buildMgmt(t)
	f.write(t, "waits-"+testSvcMgmt+"-doomsday", "")
	f.list(t, testSvcMgmt+"-prometheus", testSvcMgmt+"-concourse", testSvcMgmt+"-jumpbox")

	j, buf := newTestJob(t)
	done := make(chan error, 1)

	go func() {
		_, err := f.s.create(t.Context(), servicesMgmtTier, servicesMgmtNames, j)
		done <- err
	}()

	deadline := time.Now().Add(20 * time.Second)
	for !exists(f.out, "asking") {
		select {
		case err := <-done:
			t.Fatalf("the create ended before its second question: %v; records %q", err, buf.String())
		case <-time.After(10 * time.Millisecond):
		}

		if time.Now().After(deadline) {
			t.Fatal("the create never asked its second question")
		}
	}

	j.cancel()

	err := <-done
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("create = %v, want a cancel", err)
	}

	if !slices.Contains(f.lines(t, "calls"), "bosh bosh --self --deployment="+testSvcMgmt+"-shield manifest --json") {
		t.Errorf("the create did not ask for the service that is gone first: %q", f.lines(t, "calls"))
	}

	if rec := f.mgmtRecorded(t); !slices.Equal(rec, servicesMgmtNames) {
		t.Errorf("the stopped create left records of %q", rec)
	}
}

// Taking over what the director lists is no word on what it hides.
func TestServicesCreateAdoptsNothingTheDirectorHides(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.list(t, prefixAll(testSvcMgmt+"-", servicesMgmtNames)...)
	f.hold(t, askedHidden, "jumpbox")
	f.s.adopt = true

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesStateMissing)

	if rec := f.mgmtRecorded(t); rec != nil {
		t.Errorf("the refused adoption recorded %q", rec)
	}
}

// A service that the director lists and this host never recorded is refused
// before its env file changes.
func TestServicesCreateRefusedForAMissingRecordWritesNoEnvFile(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.list(t, testSvcMgmt+"-concourse")

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesStateMissing)

	if files := f.envFiles(); len(files) != 0 {
		t.Errorf("the refused create wrote the env files of %q", files)
	}
}

// genesis reaches the director through the director's own env file, so a host
// without it is told which file that is.
func TestServicesRefuseADirectorWithNoEnvFile(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	must(t, os.Remove(filepath.Join(f.repos, mgmtRepo, testSvcMgmt+".yml")))

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesPreflightFailed)
	wantInOrder(t, got.finished(blocStepPreflight).Message, f.state, "no "+testSvcMgmt+".yml in the "+mgmtRepo+" repository")

	if calls := f.lines(t, "calls"); calls != nil {
		t.Errorf("the refused create ran %q", calls)
	}
}
