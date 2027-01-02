package commands

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

const scaleTestBloc = "this-lab"

var errScaleProviderOpened = errors.New("the provider was opened")

// runScaleAsked runs the scale command with answer on its input, and counts
// how often it opened the provider. The opening always fails, so a run that
// gets that far stops there.
func runScaleAsked(t *testing.T, answer string, opts *scaleOptions) (int, error) {
	t.Helper()

	t.Setenv("OCFP_HOME", t.TempDir())

	opened := 0
	err := runScaleCommand([]string{"routers", "0"}, opts, scaleDeps{
		in:  strings.NewReader(answer),
		out: io.Discard,
		loadConfig: func() (*config.Config, error) {
			return &config.Config{Name: scaleTestBloc}, nil //nolint:exhaustruct // only the name is read before the provider opens
		},
		openProvider: func(context.Context, *config.Config) (cpi.Provider, error) {
			opened++

			return nil, errScaleProviderOpened
		},
	})

	return opened, err
}

func TestScaleStopsWhenItsQuestionIsNotAnsweredYes(t *testing.T) {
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
			opened, err := runScaleAsked(t, answer, &scaleOptions{}) //nolint:exhaustruct // every flag off

			if !errors.Is(err, ErrScaleCanceled) {
				t.Errorf("error = %v, want %v", err, ErrScaleCanceled)
			}

			if opened != 0 {
				t.Errorf("the provider was opened %d times, want none", opened)
			}
		})
	}
}

func TestScaleGoesOnAfterAYesOrWithoutAQuestion(t *testing.T) {
	cases := map[string]struct {
		answer string
		opts   scaleOptions
	}{
		"y":                      {answer: "y\n"},
		"yes in capitals":        {answer: "YES\n"},
		"y with no newline":      {answer: "y"},
		"--force asks nothing":   {opts: scaleOptions{force: true}},  //nolint:exhaustruct // one flag on
		"--dry-run asks nothing": {opts: scaleOptions{dryRun: true}}, //nolint:exhaustruct // one flag on
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			opened, err := runScaleAsked(t, tc.answer, &tc.opts)

			if !errors.Is(err, errScaleProviderOpened) {
				t.Errorf("error = %v, want the provider's", err)
			}

			if opened != 1 {
				t.Errorf("the provider was opened %d times, want once", opened)
			}
		})
	}
}
