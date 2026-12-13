package jobexec

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/version"
)

// The test verb that takes an input line, and the fake value it is sent.
const (
	testInputVerb  = "test.input"
	testInputCode  = progress.Code("TEST_INPUT_INVALID")
	testInputValue = "fake-input-Hq4Vn8Rz2Lw6"
	testInputMax   = 64
)

// inputSeen is what the test verb was handed.
type inputSeen struct {
	mu    sync.Mutex
	got   []string
	calls int
}

func (s *inputSeen) seen() ([]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.got...), s.calls
}

// inputVerb is a verb that takes an input line, records what it was
// handed, and logs only its length.
func inputVerb(seen *inputSeen) verb {
	return verb{
		name:         testInputVerb,
		cancelBudget: time.Second,
		input:        verbInput{max: testInputMax, code: testInputCode},
		run: func(_ context.Context, j Job, _ func() (string, error)) (int, error) {
			in := jobInput(j)

			seen.mu.Lock()
			seen.got = append(seen.got, string(in))
			seen.calls++
			seen.mu.Unlock()

			return 0, j.Log("stdout", "the input line holds "+strconv.Itoa(len(in))+" bytes")
		},
	}
}

// inputRun is a run of the test verb with stdin as its standard input.
func inputRun(t *testing.T, root string, seen *inputSeen, stdin io.Reader) *runCase {
	t.Helper()

	req := goodRequest()
	req.Verb = testInputVerb

	rc := newRun(t, storeWith(t, liveRecord()), root, signedRequest(t, req))
	rc.opts.Stdin = stdin
	rc.opts.verbs = map[string]verb{testInputVerb: inputVerb(seen)}

	return rc
}

// requestThen is the signed request's line for the test verb, followed by
// rest.
func requestThen(t *testing.T, rest string) *bytes.Reader {
	t.Helper()

	req := goodRequest()
	req.Verb = testInputVerb

	return bytes.NewReader(append(append(mustMarshal(t, signedRequest(t, req)), '\n'), rest...))
}

// wantNoValue fails when any file under dir, or out, holds value.
func wantNoValue(t *testing.T, value string, out []byte, dir string) {
	t.Helper()

	if bytes.Contains(out, []byte(value)) {
		t.Errorf("the stream holds the input value:\n%s", out)
	}

	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		b, err := os.ReadFile(p) //nolint:gosec // the test's own spool
		if err != nil {
			return err
		}

		if bytes.Contains(b, []byte(value)) {
			t.Errorf("%s holds the input value", p)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRunHandsItsVerbTheInputLine(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, rest string
	}{
		{"a line that ends in a newline", testInputValue + "\nwhat follows is never read\n"},
		{"a line that ends in CRLF", testInputValue + "\r\n"},
		{"a line that ends at the end of stdin", testInputValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := spoolRoot(t)
			seen := &inputSeen{}
			rc := inputRun(t, root, seen, requestThen(t, tc.rest))

			err := rc.run(t)
			if err != nil {
				t.Fatalf("Run = %v\n%s", err, rc.stdout)
			}

			if got, _ := seen.seen(); len(got) != 1 || got[0] != testInputValue {
				t.Errorf("the verb was handed %d lines, want the one input line", len(got))
			}

			recs := records(t, rc.stdout.Bytes())
			if r := bodyOf[progress.ResultBody](t, recs[len(recs)-1]); r.ExitCode != 0 {
				t.Errorf("result exit code = %d", r.ExitCode)
			}

			wantNoValue(t, testInputValue, rc.stdout.Bytes(), root)
		})
	}
}

func TestRunRefusesAMissingEmptyOrLongInputLine(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, rest string
	}{
		{"no line", ""},
		{"an empty line", "\n"},
		{"an empty CRLF line", "\r\n"},
		{"a line one byte too long", strings.Repeat("x", testInputMax) + "y\n"},
		{"a line far too long", testInputValue + strings.Repeat("z", 10*testInputMax)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := spoolRoot(t)
			seen := &inputSeen{}
			rc := inputRun(t, root, seen, requestThen(t, tc.rest))

			err := rc.run(t)
			r := wantRefusal(t, err, testInputCode)

			wantRefusalStream(t, rc.stdout.Bytes(), testInputCode, "job-0001")
			wantNoPath(t, filepath.Join(root, "job-0001"))

			if _, calls := seen.seen(); calls != 0 {
				t.Error("the verb ran")
			}

			if strings.Contains(r.Message, strings.Repeat("x", 8)) || strings.Contains(r.Message, testInputValue) {
				t.Errorf("the refusal quotes the input: %q", r.Message)
			}

			wantNoValue(t, testInputValue, rc.stdout.Bytes(), root)
		})
	}
}

func TestRunRefusesAnInputLineThatNeverArrives(t *testing.T) {
	t.Parallel()

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })

	go func() {
		req := goodRequest()
		req.Verb = testInputVerb

		_, _ = pw.Write(append(mustMarshal(t, signedRequest(t, req)), '\n'))
	}()

	root := spoolRoot(t)
	seen := &inputSeen{}
	rc := inputRun(t, root, seen, pr)
	rc.opts.inputWait = 50 * time.Millisecond

	wantRefusal(t, rc.run(t), testInputCode)
	wantRefusalStream(t, rc.stdout.Bytes(), testInputCode, "job-0001")
	wantNoPath(t, filepath.Join(root, "job-0001"))
}

func TestRunReadsNoInputForAVerbThatTakesNone(t *testing.T) {
	t.Parallel()

	req := fixtureRequest()
	rc := newRun(t, storeWith(t, liveRecord()), spoolRoot(t), signedRequest(t, req))
	rest := strings.NewReader("left for whoever reads next\n")
	rc.opts.Stdin = io.MultiReader(bytes.NewReader(append(mustMarshal(t, signedRequest(t, req)), '\n')), rest)

	err := rc.run(t)
	if err != nil {
		t.Fatalf("Run = %v", err)
	}

	if rest.Len() != len("left for whoever reads next\n") {
		t.Errorf("a verb that takes no input had %d bytes read after its request", len("left for whoever reads next\n")-rest.Len())
	}
}

func TestServeVerbRefusesAStartLineThatDisagreesOnInput(t *testing.T) {
	t.Parallel()

	seen := &inputSeen{}
	in := inputVerb(seen)
	plain := verb{name: "test.plain", cancelBudget: time.Second, run: func(context.Context, Job, func() (string, error)) (int, error) { return 0, nil }}
	cfg := verbConfig{version: version.Get().Version, verbs: map[string]verb{in.name: in, plain.name: plain}}

	for _, tc := range []struct {
		name  string
		verb  string
		input bool
	}{
		{"a verb that takes input started without it", in.name, false},
		{"a verb that takes none started with it", plain.name, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			line := mustMarshal(t, control{Type: controlStart, Protocol: verbProtocol, Version: cfg.version, JobID: "job-0001", Verb: tc.verb, CancelBudgetMs: 1000, Input: tc.input})
			stdin := strings.NewReader(string(line) + "\n" + testInputValue + "\n")

			var stdout, stderr bytes.Buffer

			if code := serveVerb(t.Context(), cfg, stdin, &stdout, &stderr); code != exitVerbFailed {
				t.Errorf("serveVerb = %d, want %d", code, exitVerbFailed)
			}

			if _, calls := seen.seen(); calls != 0 {
				t.Error("the verb ran")
			}

			if strings.Contains(stderr.String(), testInputValue) || strings.Contains(stdout.String(), testInputValue) {
				t.Error("the refusal holds the input value")
			}
		})
	}
}

func TestServeVerbHandsTheInputLineToTheVerb(t *testing.T) {
	t.Parallel()

	seen := &inputSeen{}
	in := inputVerb(seen)
	cfg := verbConfig{version: version.Get().Version, verbs: map[string]verb{in.name: in}}

	pr, pw := io.Pipe()

	go func() {
		w := bufio.NewWriter(pw)
		_, _ = w.Write(mustMarshal(t, control{Type: controlStart, Protocol: verbProtocol, Version: cfg.version, JobID: "job-0001", Verb: in.name, CancelBudgetMs: 1000, Input: true}))
		_, _ = w.WriteString("\n" + testInputValue + "\n")
		_ = w.Flush()
	}()

	t.Cleanup(func() { _ = pw.Close() })

	var stdout, stderr bytes.Buffer

	if code := serveVerb(t.Context(), cfg, pr, &stdout, &stderr); code != 0 {
		t.Fatalf("serveVerb = %d: %s", code, stderr.String())
	}

	if got, _ := seen.seen(); len(got) != 1 || got[0] != testInputValue {
		t.Error("the verb was not handed the input line")
	}

	if strings.Contains(stdout.String(), testInputValue) || strings.Contains(stderr.String(), testInputValue) {
		t.Error("the verb's output holds the input value")
	}
}

func TestRegisterVerbRefusesABadInput(t *testing.T) {
	t.Parallel()

	run := func(context.Context, Job, func() (string, error)) (int, error) { return 0, nil }

	for _, tc := range []struct {
		name string
		in   verbInput
	}{
		{"a bound with no code", verbInput{max: 8}},
		{"a code with no bound", verbInput{code: testInputCode}},
		{"a negative bound", verbInput{max: -1, code: testInputCode}},
		{"a bound over the cap", verbInput{max: maxVerbInput + 1, code: testInputCode}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			table := map[string]verb{}

			var errs []error

			registerVerb(table, &errs, verb{name: "test.bad", cancelBudget: time.Second, run: run, input: tc.in})

			if len(errs) != 1 || len(table) != 0 {
				t.Errorf("registration kept %d verbs with %v", len(table), errs)
			}
		})
	}
}

func TestRunAttachesToAnInputJobWithoutItsLine(t *testing.T) {
	t.Parallel()

	root := spoolRoot(t)
	seen := &inputSeen{}

	first := inputRun(t, root, seen, requestThen(t, testInputValue+"\n"))

	err := first.run(t)
	if err != nil {
		t.Fatal(err)
	}

	// The relaunch sends the request alone and leaves stdin open, as a
	// requester that reconnects to the job does.
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })

	go func() {
		_, _ = pw.Write(append(mustMarshal(t, signedRequest(t, func() Request {
			req := goodRequest()
			req.Verb = testInputVerb

			return req
		}())), '\n'))
	}()

	second := inputRun(t, root, seen, pr)
	second.clock.now = testNow.Add(3 * time.Minute)
	second.opts.inputWait = time.Hour

	done := make(chan error, 1)

	go func() { done <- second.run(t) }()

	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the attach waited for an input line")
	}

	if err != nil {
		t.Fatalf("relaunch = %v", err)
	}

	if !bytes.Equal(second.stdout.Bytes(), first.stdout.Bytes()) {
		t.Errorf("the attach's stream differs from the run's")
	}

	if _, calls := seen.seen(); calls != 1 {
		t.Errorf("the verb ran %d times, want once", calls)
	}
}
