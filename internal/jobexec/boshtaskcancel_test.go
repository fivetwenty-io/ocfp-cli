//go:build unix

package jobexec

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestBOSHTaskCancelRefusesWhatIsNoTask(t *testing.T) {
	t.Parallel()

	for _, task := range []string{"", "0", "042", "-1", "--all", "4 2", "42;x", "4.2", strings.Repeat("4", 19)} {
		args, err := boshTaskCancelArgs(func(key string) string {
			if key != envBOSHTask {
				t.Errorf("the verb reads %s", key)
			}

			return task
		})

		if err == nil {
			t.Errorf("%q runs %q, want a refusal", task, args)
		} else if task != "" && strings.Contains(err.Error(), task) {
			t.Errorf("%q is written out by its refusal", task)
		}
	}
}

// runTaskCancel runs the verb on task 42 of lab-ocf's director, which lists
// its tasks as listed and answers the cancel with said and exit. It returns
// how the verb ended, its lines, and whether it asked for the cancel.
func runTaskCancel(t *testing.T, stateHome, listed, said, exit string) (int, []string, bool) {
	t.Helper()

	answerBOSH(t, map[string][2]string{"tasks": {listed, "0"}, "cancel-task": {said, exit}})

	g := startGenesisVerbAt(t, stateHome, verbBOSHTaskCancel, map[string]string{envGenesisEnv: "lab-ocf", envBOSHTask: "42"}, blocRepos())

	code, lines := g.wait(t)

	asked := g.recorded(t, "asked")
	if !slices.Contains(asked, "lab-ocf bosh --self tasks --all --json") {
		t.Errorf("the verb asked %q, want the director's tasks", asked)
	}

	return code, lines, slices.Contains(asked, "lab-ocf bosh --self cancel-task -n 42")
}

// taskRows is the list of a director that runs task 41 on a deployment and
// task 42 as given.
func taskRows(state, deployment, description string) string {
	return fmt.Sprintf(`{"Tables":[{"Rows":[{"id":"41","state":"processing","deployment":"lab-ocf-cf","description":"create deployment"},`+
		`{"id":"42","state":%q,"deployment":%q,"description":%q}]}]}`+"\n", state, deployment, description)
}

// A cancel reaches only a task that the director still holds and that works
// on no director's own deployment.
func TestBOSHTaskCancelOnlyReachesATaskThatMayStop(t *testing.T) {
	t.Setenv(envBloc, "lab")

	const (
		deploy = "create deployment"
		ended  = "Director responded with non-successful status code '400' response 'Cannot cancel task 42: invalid state (done)'\n"
	)

	for _, c := range []struct {
		name, listed, said, exit string
		want                     string
		asks                     bool
	}{
		{"a running deploy", taskRows("processing", "lab-ocf-cf", deploy), "", "0", "", true},
		{"a queued deploy", taskRows("queued", "lab-ocf-cf", deploy), "", "0", "", true},
		{"a task being canceled", taskRows("cancelling", "lab-ocf-cf", deploy), "", "0", "", false},
		{"an upload", taskRows("processing", "", "create release"), "", "0", "", true},
		{"a release delete", taskRows("processing", "", "delete release: cf/1.10"), "", "0", "", true},
		{"a director's deploy", taskRows("processing", "lab-ocf-bosh", deploy), "", "0", codeBOSHTaskBuildsDirector, false},
		{"a director's cloud check", taskRows("queued", "lab-ocf-bosh", "scan and fix"), "", "0", codeBOSHTaskBuildsDirector, false},
		{"a director's deploy being canceled", taskRows("cancelling", "lab-ocf-bosh", deploy), "", "0", codeBOSHTaskBuildsDirector, false},
		{"a deploy of no named deployment", taskRows("processing", "", deploy), "", "0", codeBOSHTaskBuildsDirector, false},
		{"the delete of a VM", taskRows("processing", "", "delete vm vm-1"), "", "0", codeBOSHTaskBuildsDirector, false},
		{"a task that is not listed", `{"Tables":[{"Rows":[{"id":"421","state":"processing","deployment":"lab-ocf-cf"}]}]}` + "\n", "", "0", codeBOSHTaskNotRunning, false},
		{"no task at all", `{"Tables":[{"Rows":[]}]}` + "\n", "", "0", codeBOSHTaskNotRunning, false},
		{"a list that cannot be read", "nothing\n", "", "0", codeBOSHNotRead, false},
		{"a task that ended canceled", taskRows("cancelled", "lab-ocf-cf", deploy), "", "0", codeBOSHTaskNotRunning, false},
		{"a director's deploy that ended canceled", taskRows("cancelled", "lab-ocf-bosh", deploy), "", "0", codeBOSHTaskNotRunning, false},
		{"a task that ended well", taskRows("done", "lab-ocf-cf", deploy), "", "0", codeBOSHTaskNotRunning, false},
		{"a task that ended meanwhile", taskRows("processing", "lab-ocf-cf", deploy), ended, "1", codeBOSHTaskNotRunning, true},
	} {
		code, lines, asked := runTaskCancel(t, t.TempDir(), c.listed, c.said, c.exit)

		var found []string

		for _, l := range lines {
			if s, ok := strings.CutPrefix(l, "stderr: BOSH_"); ok {
				name, _, _ := strings.Cut(s, ":")
				found = append(found, "BOSH_"+name)
			}
		}

		want := slices.DeleteFunc([]string{c.want}, func(s string) bool { return s == "" })
		if (code == 0) != (c.want == "") || !slices.Equal(found, want) {
			t.Errorf("%s: the verb exited %d and refused with %q, want %q:\n%q", c.name, code, found, want, lines)
		}

		if asked != c.asks {
			t.Errorf("%s: the director was asked to cancel the task: %t, want %t", c.name, asked, c.asks)
		}
	}
}

// The deploy that a cancel stops holds the environment's lock, so the cancel
// runs beside it.
func TestBOSHTaskCancelRunsBesideADeploy(t *testing.T) {
	t.Setenv(envBloc, "lab")

	h := lockHost{locks: envLocks{stateHome: t.TempDir()}}
	h.holdLock(t, "ocf", "lab-ocf")

	code, lines, asked := runTaskCancel(t, h.locks.stateHome, taskRows("processing", "lab-ocf-cf", "create deployment"), "", "0")
	if code != 0 || !asked {
		t.Errorf("the verb exited %d beside a deploy, and asked for the cancel: %t\n%q", code, asked, lines)
	}
}
