package jobexec

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// verb is one entry in the verb table.
type verb struct {
	// name is what a request's verb field must hold.
	name string

	// cancelBudget is how long the verb has to stop once a cancel arrives.
	// It must be more than zero, and the header reports it.
	cancelBudget time.Duration

	// createEnv reports whether a job of the verb with this env runs bosh
	// create-env or delete-env, which takes no cancel. Nil means none does.
	createEnv func(env map[string]string) bool

	// run runs the verb against j. It returns the job's exit code, and an
	// error that matches ErrCanceled when it stopped at a safe point after a
	// cancel. It writes no header and no result.
	run func(ctx context.Context, j Job, hostname func() (string, error)) (exitCode int, err error)

	// input is the one line the verb reads from the job's stdin after the
	// request line. Its zero value takes no line.
	input verbInput
}

// maxVerbInput bounds the input line any verb may take, save the one that
// inputLimit names.
const maxVerbInput = 4 << 10

// inputLimit is the longest input line the verb name may take. A saved
// environment file is the one input longer than maxVerbInput.
func inputLimit(name string) int {
	if name == verbEnvFilesCommit {
		return envInputMax
	}

	return maxVerbInput
}

// verbInput is the one line a verb takes from the job's stdin, after the
// request line, for a value that must never sit in the signed request,
// its env, or argv. The wrapper reads the line, hands it to the verb
// process on its control pipe, and never writes it to the stream, the
// spool, or an error.
type verbInput struct {
	// max bounds the line's bytes, without its line ending. Zero means
	// the verb takes no line.
	max int

	// code is what a line that is missing, empty, or longer than max is
	// refused with.
	code progress.Code
}

// takes reports whether the verb takes an input line.
func (in verbInput) takes() bool { return in.max > 0 }

// verbs is the table of verbs this host runs, filed by name. It starts
// empty, and each verb's own file fills it with one package-level variable
// that calls registerVerb, so nothing but those registrations builds it.
// Go initializes the table before any variable that registers into it, and
// every registration before any function runs.
var verbs = map[string]verb{}

// verbErrs holds what was wrong with each registration the table refused.
// While it holds anything, this host runs no verb.
var verbErrs []error

// registerVerb files v in table under its name and returns the name. A verb
// with no name, no run function, or no cancel budget, one whose input line
// lacks its bound or its code, and one whose name the table already holds,
// is refused: the table keeps what it held, and the reason is added to
// errs.
func registerVerb(table map[string]verb, errs *[]error, v verb) string {
	var err error

	switch _, held := table[v.name]; {
	case v.name == "":
		err = errors.New("a verb registers with no name")
	case v.run == nil:
		err = fmt.Errorf("verb %s registers with no run function", quote(v.name))
	case v.cancelBudget <= 0:
		err = fmt.Errorf("verb %s registers with the cancel budget %s, want more than zero", quote(v.name), v.cancelBudget)
	case v.input.max < 0 || v.input.max > inputLimit(v.name):
		err = fmt.Errorf("verb %s registers an input line of %d bytes, want 0 to %d", quote(v.name), v.input.max, inputLimit(v.name))
	case v.input.takes() != (v.input.code != ""):
		err = fmt.Errorf("verb %s registers an input line without both a bound and a refusal code", quote(v.name))
	case held:
		err = fmt.Errorf("verb %s is registered twice", quote(v.name))
	}

	if err != nil {
		*errs = append(*errs, err)

		return v.name
	}

	table[v.name] = v

	return v.name
}

// verbTableErr is the error of a table whose registrations errs refused, and
// nil when it refused none.
func verbTableErr(errs []error) error {
	err := errors.Join(errs...)
	if err != nil {
		return fmt.Errorf("the verb table refused a registration: %w", err)
	}

	return nil
}

// verbList quotes the table's verb names in order, for a message.
func verbList() string {
	names := slices.Sorted(maps.Keys(verbs))
	for i, n := range names {
		names[i] = fmt.Sprintf("%q", n)
	}

	return strings.Join(names, ", ")
}
