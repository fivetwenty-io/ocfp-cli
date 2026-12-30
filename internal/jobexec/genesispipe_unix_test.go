//go:build unix

package jobexec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// stallingJob is a job whose log takes stall to write its first line, as a
// log does whose reader stops reading for a while.
type stallingJob struct {
	Job

	// at is how the line that the job stalls at begins.
	at string

	once  sync.Once
	stall time.Duration
}

func (s *stallingJob) Log(stream, line string) error {
	if strings.HasPrefix(line, s.at) {
		s.once.Do(func() { time.Sleep(s.stall) })
	}

	return s.Job.Log(stream, line)
}

// killLeftover ends the process that the fake genesis left behind.
func killLeftover(t *testing.T, out string) {
	t.Helper()

	t.Cleanup(func() {
		b, err := os.ReadFile(filepath.Join(out, "leftover-pid")) //nolint:gosec // the test's own file
		if err != nil {
			return
		}

		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err == nil && pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}

// A job log that is slow as genesis exits loses no line, and nothing is
// blamed on a process left behind.
func TestGenesisRunWaitsForASlowJobLog(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "burst", map[string][]string{"ocf": {"burst"}})
	j, buf := newTestJob(t)

	code, err := f.r.run(t.Context(), &stallingJob{Job: j, stall: genesisPipeGrace + time.Second})
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	got := outputOf(t, buf)

	want := make([]string, 0, 8000)
	for i := 1; i <= 8000; i++ {
		want = append(want, strconv.Itoa(i))
	}

	if out := streamLines(got, "stdout"); !slices.Equal(out, want) {
		t.Errorf("%d stdout lines, want %d", len(out), len(want))
	}

	if errs := streamLines(got, "stderr"); len(errs) != 0 {
		t.Errorf("stderr lines %q, want none", errs)
	}
}

// A process left behind that holds the output open and says nothing is
// given the grace, and then the output is closed.
func TestGenesisRunClosesOutputThatALeftoverHolds(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "leftover", map[string][]string{"ocf": {"leftover"}})
	killLeftover(t, f.out)

	j, buf := newTestJob(t)
	start := time.Now()

	if code, err := f.r.run(t.Context(), j); err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	if took := time.Since(start); took < genesisPipeGrace {
		t.Errorf("the run took %s, want at least the grace", took)
	}

	got := outputOf(t, buf)
	if out := streamLines(got, "stdout"); !slices.Equal(out, []string{"said"}) {
		t.Errorf("stdout lines %q, want the one line", out)
	}

	want := []string{"a process that genesis left running held its output open, which was closed 2s after genesis exited"}
	if errs := streamLines(got, "stderr"); !slices.Equal(errs, want) {
		t.Errorf("stderr lines %q, want %q", errs, want)
	}
}

// A process left behind that never stops writing is cut off at a bound, and
// the log says that it does not hold the whole output.
func TestGenesisRunCutsOffALeftoverThatKeepsWriting(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "chatter", map[string][]string{"ocf": {"chatter"}})
	killLeftover(t, f.out)

	j, buf := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	want := []string{"a process that genesis left running kept writing to its output, which was closed after 4 MiB that came after genesis exited, so the log does not hold all of it"}
	if errs := streamLines(outputOf(t, buf), "stderr"); !slices.Equal(errs, want) {
		t.Errorf("stderr lines %q, want %q", errs, want)
	}
}

// slowJob is a job whose log takes each to write every line.
type slowJob struct {
	*jobRuntime

	each time.Duration
}

func (s slowJob) Log(stream, line string) error {
	time.Sleep(s.each)

	return s.jobRuntime.Log(stream, line)
}

// catchUpJob is a job that is canceled while its log is still catching up
// with a genesis that has exited.
type catchUpJob struct {
	*jobRuntime

	once    sync.Once
	catchUp func()
}

func (c *catchUpJob) Log(stream, line string) error {
	c.once.Do(c.catchUp)

	return c.jobRuntime.Log(stream, line)
}

// A cancel that comes once genesis has exited, while its lines are still
// being logged, changes nothing: genesis finished on its own.
func TestGenesisRunACancelAfterTheExitKeepsTheResult(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "wide", map[string][]string{"ocf": {"wide"}})
	j, buf := newTestJob(t)

	c := &catchUpJob{jobRuntime: j, catchUp: func() {
		f.waitForExit(t, "done")
		j.cancelWithin(f.r.budget)
		time.Sleep(300 * time.Millisecond)
	}}

	code, err := f.r.run(t.Context(), c)
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	got := outputOf(t, buf)
	wantWide(t, got)

	if errs := streamLines(got, "stderr"); len(errs) != 0 {
		t.Errorf("stderr lines %q, want none", errs)
	}

	if last := got[len(got)-1]; last != "step_finished genesis.deploy succeeded" {
		t.Errorf("last record %q, want a step that succeeded", last)
	}
}

const outputClosedByCancel = "the cancel closed genesis's output before its end, so the log may not hold all of it"

// A cancel that comes after the exit still ends the run within its budget,
// however much a process left behind goes on writing.
func TestGenesisRunALateCancelStaysWithinTheBudget(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "chatter", map[string][]string{"ocf": {"chatter"}})
	killLeftover(t, f.out)

	// The margin has to hold the write that is in hand at the cut.
	f.r.budget, f.r.margin = 8*time.Second, genesisStopMargin

	j, buf := newTestJob(t)
	canceled := make(chan time.Time, 1)

	go func() {
		f.waitForExit(t, "done")

		canceled <- time.Now()

		j.cancelWithin(f.r.budget)
	}()

	code, err := f.r.run(t.Context(), slowJob{jobRuntime: j, each: 20 * time.Millisecond})
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	took := time.Since(<-canceled)
	t.Logf("the run ended %s after the cancel", took)

	if took > f.r.budget {
		t.Errorf("the run took %s after the cancel, longer than the %s budget", took, f.r.budget)
	}

	// The leftover holds standard error too, and says nothing on it.
	want := []string{outputClosedByCancel, "a process that genesis left running held its output open, which was closed 2s after genesis exited"}
	if errs := streamLines(outputOf(t, buf), "stderr"); !slices.Equal(errs, want) {
		t.Errorf("stderr lines %q, want %q", errs, want)
	}
}

// A cancel that stops genesis closes the output by the clock, so that what
// the run says about the cancel is written inside the budget.
func TestGenesisRunACancelClosesOutputByTheClock(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "chatter-wait", map[string][]string{"ocf": {"chatter-wait"}})
	killLeftover(t, f.out)

	f.r.budget, f.r.margin = 8*time.Second, genesisStopMargin

	j, buf := newTestJob(t)
	canceled := make(chan time.Time, 1)

	go func() {
		f.waitFor(t, "started")
		time.Sleep(300 * time.Millisecond)

		canceled <- time.Now()

		j.cancelWithin(f.r.budget)
	}()

	_, err := f.r.run(t.Context(), slowJob{jobRuntime: j, each: 20 * time.Millisecond})
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("run = %v, want ErrCanceled", err)
	}

	if took := time.Since(<-canceled); took > f.r.budget-genesisStopMargin+genesisPipeGrace {
		t.Errorf("the run took %s after the cancel, past the margin of the %s budget", took, f.r.budget)
	}

	errs := streamLines(outputOf(t, buf), "stderr")
	if len(errs) != 2 || errs[0] != outputClosedByCancel || !strings.Contains(errs[1], "may still be running") {
		t.Errorf("stderr lines %q, want the closed output and then the cancel", errs)
	}
}

// bursts counts the stdout lines that a fake's burst wrote.
func bursts(t *testing.T, buf *bytes.Buffer) int {
	t.Helper()

	n := 0

	for _, line := range streamLines(outputOf(t, buf), "stdout") {
		if strings.HasPrefix(line, "zz") {
			n++
		}
	}

	return n
}

// A kit fetch that succeeded stays one when the job's log is slow to write.
func TestKitFetchWaitsForASlowJobLog(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.Remove(heldKit(f, "openbao")))
	f.write(t, "fetch-burst", "")

	j, buf := newTestJob(t)

	code, err := f.v.create(t.Context(), &stallingJob{Job: j, at: "zz", stall: genesisPipeGrace + time.Second})
	if err != nil || code != 0 {
		t.Errorf("create = %d, %v, want 0", code, err)
	}

	if n := bursts(t, buf); n != 5500 {
		t.Errorf("%d lines of the fetch, want 5500", n)
	}
}

// A kit fetch that succeeded stays one when a process that it left running
// holds its output open.
func TestKitFetchSucceedsBesideALeftover(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.Remove(heldKit(f, "openbao")))
	f.write(t, "fetch-leftover", "")
	killLeftover(t, f.out)

	j, buf := newTestJob(t)

	code, err := f.v.create(t.Context(), j)
	if err != nil || code != 0 {
		t.Errorf("create = %d, %v, want 0", code, err)
	}

	held := "a process that genesis left running held its output open, which was closed 2s after genesis exited"
	if errs := streamLines(outputOf(t, buf), "stderr"); !slices.Contains(errs, held) {
		t.Errorf("stderr lines %q, want %q among them", errs, held)
	}
}

// The end of ctx kills a kit fetch, and the run returns ctx's error.
func TestKitFetchReturnsTheErrorOfAnEndedContext(t *testing.T) {
	t.Parallel()

	f := vaultFakeWith(t)
	must(t, os.Remove(heldKit(f, "openbao")))
	f.write(t, "fetch-waits", "")

	j, _ := newTestJob(t)
	ctx, cancel := context.WithCancel(t.Context())

	defer cancel()

	go func() {
		defer cancel()

		for range 500 {
			if exists(f.out, "fetch-started") {
				return
			}

			time.Sleep(10 * time.Millisecond)
		}
	}()

	_, err := f.v.create(ctx, j)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("create = %v, want the context's error", err)
	}
}

// The smoke test's output is all logged, however slow the job's log is.
func TestCFSmokeWaitsForASlowJobLog(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.write(t, "push-burst", "")

	j, buf := newTestJob(t)

	code, err := f.c.create(t.Context(), &stallingJob{Job: j, at: "zz", stall: genesisPipeGrace + time.Second})
	if err != nil || code != 0 {
		t.Errorf("create = %d, %v, want 0", code, err)
	}

	if n := bursts(t, buf); n != 5500 {
		t.Errorf("%d lines of the push, want 5500", n)
	}
}

// With no budget left for it, a cancel that comes after the exit loses none
// of the lines that are logged inside genesisPipeGrace.
func TestGenesisRunASpentBudgetKeepsTheLines(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "wide", map[string][]string{"ocf": {"wide"}})
	f.r.budget, f.r.margin = time.Second, genesisStopMargin

	j, buf := newTestJob(t)

	c := &catchUpJob{jobRuntime: j, catchUp: func() {
		f.waitForExit(t, "done")
		j.cancelWithin(f.r.budget)
		time.Sleep(300 * time.Millisecond)
	}}

	code, err := f.r.run(t.Context(), c)
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v, want 0", code, err)
	}

	got := outputOf(t, buf)
	wantWide(t, got)

	if errs := streamLines(got, "stderr"); len(errs) != 0 {
		t.Errorf("stderr lines %q, want none", errs)
	}
}

// A budget that a cancel has all but spent still leaves the output as long as
// it has after any exit.
func TestOutputIsNeverCutBeforeItsGrace(t *testing.T) {
	t.Parallel()

	j, _ := newTestJob(t)
	j.cancelWithin(time.Second)

	cut, drained := make(chan struct{}), make(chan struct{})
	defer close(drained)

	go genesisRun{budget: time.Second, margin: time.Second}.cutOutput(t.Context(), j, false, cut, drained)

	select {
	case <-cut:
		t.Errorf("the output was cut before %s", genesisPipeGrace)
	case <-time.After(genesisPipeGrace / 2):
	}
}

// waitForExit waits until the fake that wrote its process id to name has
// exited and been waited for.
func (f genesisFake) waitForExit(t *testing.T, name string) {
	t.Helper()

	for range 1000 {
		b, err := os.ReadFile(filepath.Join(f.out, name)) //nolint:gosec // the test's own file
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err == nil && syscall.Kill(pid, 0) != nil {
				// The watch on genesis ends just after the wait for it.
				time.Sleep(100 * time.Millisecond)

				return
			}
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Errorf("genesis did not exit, by %s", name)
}

// wantWide checks that every line of the "wide" fake is there, and whole.
func wantWide(t *testing.T, records []string) {
	t.Helper()

	want := slices.Repeat([]string{strings.Repeat("w", 1023)}, 40)
	if got := streamLines(records, "stdout"); !slices.Equal(got, want) {
		t.Errorf("%d stdout lines, want %d whole ones", len(got), len(want))
	}
}

// A process that kept writing is named once, by the line that also says that
// the log is not whole.
func TestReportOutputNamesALeftoverOnce(t *testing.T) {
	t.Parallel()

	j, buf := newTestJob(t)
	must(t, reportOutput(j, "genesis", []outputEnd{outputBound, outputSilent}, false))

	errs := streamLines(outputOf(t, buf), "stderr")
	if len(errs) != 1 || !strings.Contains(errs[0], "kept writing") {
		t.Errorf("stderr lines %q, want the one for a process that kept writing", errs)
	}
}

// chunkReader gives its chunks to its reads and then ends, or gives the
// last one for ever when repeat is set.
type chunkReader struct {
	chunks []string
	repeat bool
	at     int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}

	if c.repeat && len(c.chunks) == 1 {
		return copy(p, c.chunks[0]), nil
	}

	rest := c.chunks[0][c.at:]
	n := copy(p, rest)
	c.at += n

	if n == len(rest) {
		c.chunks, c.at = c.chunks[1:], 0
	}

	return n, nil
}

func (c *chunkReader) Close() error { return nil }

// slowWriter takes each to take a write.
type slowWriter struct {
	bytes.Buffer

	each time.Duration
}

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.each)

	return w.Buffer.Write(p)
}

// closed is the channel of a command that has exited.
func closed() <-chan struct{} {
	c := make(chan struct{})
	close(c)

	return c
}

// The time that the writer takes is not time waited for output.
func TestRelayDoesNotCountTheWriter(t *testing.T) {
	t.Parallel()

	w := &slowWriter{each: 300 * time.Millisecond}
	src := &chunkReader{chunks: []string{"a", "b", "c", "d", "e"}}

	end := relayOutput(w, src, closed(), nil, time.Second, genesisPipeBound)
	if end != outputDone || w.String() != "abcde" {
		t.Errorf("relay = %d with %q, want done with every chunk", end, w.String())
	}
}

func TestRelayGivesUpOnSilentOutput(t *testing.T) {
	t.Parallel()

	r, w := io.Pipe()
	defer func() { _ = w.Close() }()

	go func() { _, _ = w.Write([]byte("said\n")) }()

	var got bytes.Buffer

	end := relayOutput(&got, r, closed(), nil, time.Second, genesisPipeBound)
	if end != outputSilent || got.String() != "said\n" {
		t.Errorf("relay = %d with %q, want silent after the one line", end, got.String())
	}
}

// Only what is read once the command has exited counts against the bound.
func TestRelayBoundsWhatComesAfterTheExit(t *testing.T) {
	t.Parallel()

	const bound = 10_000

	chunk := strings.Repeat("x", 1000)

	var got bytes.Buffer

	end := relayOutput(&got, &chunkReader{chunks: []string{chunk}, repeat: true}, closed(), nil, time.Second, bound)
	if end != outputBound || got.Len() != bound {
		t.Errorf("relay = %d after %d bytes, want the bound at %d", end, got.Len(), bound)
	}

	got.Reset()

	long := slices.Repeat([]string{chunk}, 20)

	end = relayOutput(&got, &chunkReader{chunks: long}, make(chan struct{}), nil, time.Second, bound)
	if end != outputDone || got.Len() != 20*len(chunk) {
		t.Errorf("relay = %d after %d bytes, want all of a running command's output", end, got.Len())
	}
}

// A secret's value stays out of the log however the reads split it, where a
// line is cut, in a line that never ends, and where the output is cut off.
func TestRelayedOutputStaysMasked(t *testing.T) {
	t.Parallel()

	const (
		marker = "found invalid characters in "
		secret = "zq9-made-up-value"
	)

	pad := func(short int) string { return strings.Repeat("x", maxGenesisLine-short) }

	for name, src := range map[string]*chunkReader{
		"across two reads":        {chunks: []string{marker + secret[:4], secret[4:] + "\n" + secret + "\n"}},
		"the value across a cut":  {chunks: []string{pad(len(marker)+4) + marker + secret + "\n" + secret + "\n"}},
		"the marker across a cut": {chunks: []string{pad(10) + marker + secret + "\n" + secret + "\n"}},
		"an unfinished last line": {chunks: []string{marker[:9], marker[9:] + secret}},
		"cut off at the bound":    {chunks: []string{marker, secret + " "}, repeat: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			j, buf := newTestJob(t)
			out := &genesisOutput{j: j, step: verbGenesisDeploy}

			relayOutput(out.stream("stdout"), src, closed(), nil, time.Second, 3*maxGenesisLine/2)
			out.flush()

			if len(streamLines(outputOf(t, buf), "stdout")) == 0 {
				t.Fatal("nothing was logged")
			}

			if strings.Contains(buf.String(), "zq9") || strings.Contains(buf.String(), "made-up") {
				t.Error("the log holds part of the value")
			}
		})
	}
}
