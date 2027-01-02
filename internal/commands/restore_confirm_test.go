package commands

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// runRestoreAsked runs the restore command with answer on its input. The
// restore itself is a fake, so nothing is downloaded or written. It returns
// how often the fake ran and what the command wrote to its output.
func runRestoreAsked(t *testing.T, answer string, rf *restoreFlags) (int, string, error) {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", home)

	ran := 0
	out := &bytes.Buffer{}
	err := rf.restore([]string{"backup-1"}, restoreDeps{
		in:  strings.NewReader(answer),
		out: out,
		loadConfig: func() (*config.Config, error) {
			return &config.Config{Name: scaleTestBloc}, nil //nolint:exhaustruct // the question reads the name
		},
		execute: func(context.Context, *config.Config, *RestoreOperation, RestoreMode) error {
			ran++

			return nil
		},
	})

	return ran, out.String(), err
}

func TestRestoreStopsWhenItsQuestionIsNotAnsweredYes(t *testing.T) {
	answers := map[string]string{
		"no":                  "n\n",
		"an empty line":       "\n",
		"the end of input":    "",
		"another word":        "nope\n",
		"a word with a y":     "yesterday\n",
		"a no and then a yes": "n\ny\n",
	}

	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			ran, out, err := runRestoreAsked(t, answer, &restoreFlags{}) //nolint:exhaustruct // every flag off

			if !errors.Is(err, ErrRestoreCanceled) {
				t.Errorf("error = %v, want %v", err, ErrRestoreCanceled)
			}

			if ran != 0 {
				t.Errorf("the restore ran %d times, want none", ran)
			}

			if !strings.Contains(out, "restore this-lab from backup backup-1. Continue? [y/N]") {
				t.Errorf("the output holds no question: %q", out)
			}
		})
	}
}

func TestRestoreGoesOnAfterAYesOrWithoutAQuestion(t *testing.T) {
	cases := map[string]struct {
		answer string
		flags  restoreFlags
		ran    int
	}{
		"y":                      {answer: "y\n", ran: 1},
		"yes in capitals":        {answer: "YES\n", ran: 1},
		"--force asks nothing":   {flags: restoreFlags{force: true}, ran: 1}, //nolint:exhaustruct // one flag on
		"--dry-run asks nothing": {flags: restoreFlags{dryRun: true}},        //nolint:exhaustruct // one flag on
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ran, _, err := runRestoreAsked(t, tc.answer, &tc.flags)
			if err != nil {
				t.Errorf("error = %v", err)
			}

			if ran != tc.ran {
				t.Errorf("the restore ran %d times, want %d", ran, tc.ran)
			}
		})
	}
}
