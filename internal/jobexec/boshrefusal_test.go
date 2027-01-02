//go:build unix

package jobexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// boshFakeAnswers names the directory that holds what the stand-in for
// genesis says to each bosh command, and how it exits.
const boshFakeAnswers = "GENESIS_FAKE_BOSH"

// answerBOSH makes the stand-in for genesis answer each bosh command named,
// as its output and, in the second string, its exit code.
func answerBOSH(t *testing.T, answers map[string][2]string) {
	t.Helper()

	dir := t.TempDir()
	t.Setenv(boshFakeAnswers, dir)

	for command, a := range answers {
		must(t, os.WriteFile(filepath.Join(dir, command), []byte(a[0]), 0o600))
		must(t, os.WriteFile(filepath.Join(dir, command+".exit"), []byte(a[1]), 0o600))
	}
}

// taskFailed is what bosh prints for task 42 that ended in an error.
const taskFailed = "Using environment 'https://10.0.0.6:25555'\n\nTask 42\n\nTask 42 | 20:00:00 | Error: it did not work\n\nExpected task '42' to succeed but state is 'error'\n\nExit code 1\n"

// taskEvents are the events of a task that failed with code and message.
func taskEvents(code, message string) string {
	return "Using environment 'https://10.0.0.6:25555'\r\n{\"time\":1,\"stage\":\"Preparing\",\"state\":\"started\"}\r\n" +
		`{"time":2,"error":{"code":` + code + `,"message":"` + message + `"}}` + "\r\n"
}

func TestABOSHRefusalHasItsCode(t *testing.T) {
	t.Setenv(envBloc, "lab")

	repos := map[string][]string{"bosh": {"lab-mgmt"}, "cf": {"lab-mgmt"}}
	env := map[string]string{envGenesisEnv: "lab-mgmt", envBOSHDeployment: "lab-mgmt-cf", envBOSHInstance: "router/0b6c1f3e"}

	for _, c := range []struct{ name, said, events, want string }{
		{"the lock is held", taskFailed, taskEvents("100", "Failed to acquire lock for lock:deployment:lab-mgmt-cf uid: 9. Locking task id is 41"), codeBOSHBusy},
		{"someone canceled the task", taskFailed, taskEvents("10001", "Task 42 cancelled"), codeBOSHTaskCanceled},
		{"the agent is silent", taskFailed, taskEvents("450002", "Timed out sending 'get_state'"), codeBOSHAgentSilent},
		{"the instance is ignored", taskFailed, taskEvents("140021", "You are trying to change"), codeBOSHInstanceIgnored},
		{"the one instance is ignored", taskFailed, taskEvents("190020", "You are trying to change"), codeBOSHInstanceIgnored},
		{"the director has no such instance", "Director responded with non-successful status code '404' response '{\"code\":70001,\"description\":\"no\"}'\n", "", codeBOSHInstanceNotFound},
		{"an error with no code of its own", taskFailed, taskEvents("100", "Something else"), ""},
		{"a task whose events cannot be read", taskFailed, "nothing here\n", ""},
		{"no task at all", "could not reach the director\n", "", ""},
	} {
		answerBOSH(t, map[string][2]string{"recreate": {c.said, "1"}, "task": {c.events, "1"}})

		g := startGenesisVerb(t, "bosh.recreate", env, repos)

		code, lines := g.wait(t)
		if code != 1 {
			t.Errorf("%s: the verb exited %d, want 1", c.name, code)
		}

		var found []string

		for _, l := range lines {
			if s, ok := strings.CutPrefix(l, "stderr: BOSH_"); ok {
				name, _, _ := strings.Cut(s, ":")
				found = append(found, "BOSH_"+name)
			}
		}

		if want := slices.DeleteFunc([]string{c.want}, func(s string) bool { return s == "" }); !slices.Equal(found, want) {
			t.Errorf("%s: the verb refused with %q, want %q:\n%q", c.name, found, want, lines)
		}
	}
}

// A refusal is the job's failure, so the record that ends the step has to
// carry it, and a run that worked asks nothing.
func TestAGenesisRunGivesItsRefusalInTheLastRecord(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, "bosh.start", []string{"bosh"}, "broken", map[string][]string{"ocf": {"broken"}})
	f.r.explain = func(_ context.Context, code int, _ genesisAsk) error {
		return mgmtenv.Refuse("BOSH_TEST", "genesis exited %d", code)
	}

	j, buf := newTestJob(t)

	code, err := f.r.run(t.Context(), j)
	if err != nil || code != 1 {
		t.Fatalf("the run ended with %d, %v, want 1", code, err)
	}

	finished := `"message":"BOSH_TEST: genesis exited 3","outcome":"failed"`
	if !strings.Contains(buf.String(), finished) {
		t.Errorf("no record holds %s:\n%s", finished, buf.String())
	}
}

// A failed run keeps its exit code when the reason for it can't be read, and
// a cancel during that read still ends the run.
func TestAGenesisRunKeepsItsExitCodeWithNoReason(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name string
		err  error
		want error
		code int
	}{
		{"a read that failed", errors.New("no such command"), nil, 3},
		{"a cancel", fmt.Errorf("read the task: %w", ErrCanceled), ErrCanceled, 0},
	} {
		f := genesisRunWith(t, "bosh.start", []string{"bosh"}, "broken", map[string][]string{"ocf": {"broken"}})
		f.r.explain = func(context.Context, int, genesisAsk) error { return c.err }

		j, buf := newTestJob(t)

		code, err := f.r.run(t.Context(), j)
		if !errors.Is(err, c.want) || code != c.code {
			t.Errorf("%s: the run ended with %d, %v, want %d, %v", c.name, code, err, c.code, c.want)
		}

		if said := strings.Contains(buf.String(), "what BOSH refused could not be read"); said != (c.want == nil) {
			t.Errorf("%s: the log says that the reason could not be read: %t\n%s", c.name, said, buf.String())
		}
	}
}

func TestACheckThatRefusesKeepsGenesisFromRunning(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, "bosh.start", []string{"bosh"}, "lab-a", map[string][]string{"ocf": {"lab-a"}})
	f.r.check = func(context.Context, genesisAsk) error { return mgmtenv.Refuse("BOSH_TEST", "no") }

	j, _ := newTestJob(t)

	code, err := f.r.run(t.Context(), j)
	if err != nil || code != 1 || f.ran(t) {
		t.Errorf("the run ended with %d, %v, and genesis ran: %t", code, err, f.ran(t))
	}
}

// An error that is no refusal, such as a cancel, ends the run as it is.
func TestACheckThatFailsEndsTheRun(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, "bosh.start", []string{"bosh"}, "lab-a", map[string][]string{"ocf": {"lab-a"}})
	f.r.check = func(ctx context.Context, ask genesisAsk) error {
		buf, code, err := ask(ctx, io.Discard, "info")
		if err != nil || code != 0 || !strings.Contains(buf.String(), "lab-a info in ocf") {
			t.Errorf("the check read %q, %d, %v", buf, code, err)
		}

		return ErrCanceled
	}

	j, _ := newTestJob(t)

	_, err := f.r.run(t.Context(), j)
	if !errors.Is(err, ErrCanceled) {
		t.Errorf("the run ended with %v, want %v", err, ErrCanceled)
	}
}
