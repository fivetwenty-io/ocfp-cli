package jobexec

import (
	"bytes"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// withheldLineMax bounds the part of a line that a withheld stream keeps
// while it waits for the line's end. A longer line is counted and dropped.
const withheldLineMax = 4 << 10

// withheldTaskMax bounds how many BOSH task numbers a withheld stream keeps.
const withheldTaskMax = 32

// withheldTask finds the number of a BOSH task that a line of the bosh
// CLI's output names at its start, after any terminal color codes.
var withheldTask = regexp.MustCompile(`^(?:\x1b\[[0-9;]*m)*Task ([0-9]{1,12})\b`)

// withheld takes output that a job must never relay, because a vault's kit
// prints the vault's unseal shares and root token on it. It keeps none of
// the output. It counts its lines and notes the numbers of the BOSH tasks
// that lines name at their start, so a summary made of nothing but counts
// and task numbers can say what ran.
//
// A stream with relay set also keeps Genesis's own error lines, which
// relayedErrors shows only when Genesis halted its preflight before it
// began the deploy, and never a line that is credential-shaped.
type withheld struct {
	mu      sync.Mutex
	mask    secretMask
	lines   int
	tasks   []int
	partial []byte
	over    bool

	relay     bool
	errs      []string
	halt      []string
	left      int
	block     bool
	tainted   bool
	inHalt    bool
	halted    bool
	deploying bool
}

// Write takes p and keeps none of it.
func (w *withheld) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	n := len(p)

	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.hold(p)

			break
		}

		w.hold(p[:i])
		w.endLine()

		p = p[i+1:]
	}

	return n, nil
}

// hold keeps p as part of the line in progress, up to withheldLineMax.
func (w *withheld) hold(p []byte) {
	if w.over {
		return
	}

	if len(w.partial)+len(p) > withheldLineMax {
		w.over = true
		clear(w.partial)
		w.partial = w.partial[:0]

		return
	}

	w.partial = append(w.partial, p...)
}

// endLine counts the line in progress, notes the task it names, and wipes
// it.
func (w *withheld) endLine() {
	w.lines++

	if !w.over {
		if m := withheldTask.FindSubmatch(w.partial); m != nil {
			// A BOSH task means the deploy began, so no line after it is
			// relayed.
			w.deploying = true

			if id, err := strconv.Atoi(string(m[1])); err == nil && len(w.tasks) < withheldTaskMax && !slices.Contains(w.tasks, id) {
				w.tasks = append(w.tasks, id)
			}
		}
	}

	// Once the deploy began, a relaying stream stops reading its lines at
	// all, so the kit's post-deploy output is never so much as copied.
	switch {
	case !w.relay || w.deploying:
	case w.over:
		if w.block {
			w.taint()
		}
	default:
		w.relayScan(string(w.partial))
	}

	clear(w.partial)
	w.partial, w.over = w.partial[:0], false
}

// close counts a last line that had no end, and wipes it.
func (w *withheld) close() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.partial) > 0 || w.over {
		w.endLine()
	}
}

// namedTasks returns the BOSH task numbers the streams noted, each once.
func namedTasks(streams ...*withheld) []int {
	var tasks []int

	for _, w := range streams {
		w.close()

		w.mu.Lock()
		for _, id := range w.tasks {
			if !slices.Contains(tasks, id) {
				tasks = append(tasks, id)
			}
		}
		w.mu.Unlock()
	}

	return tasks
}

// withheldSummary is the one line that a step logs in place of genesis's
// withheld output. It is made of nothing but counts and BOSH task numbers.
func withheldSummary(args string, streams ...*withheld) string {
	var (
		lines int
		tasks []int
	)

	for _, w := range streams {
		w.close()

		w.mu.Lock()
		lines += w.lines

		for _, id := range w.tasks {
			if !slices.Contains(tasks, id) {
				tasks = append(tasks, id)
			}
		}
		w.mu.Unlock()
	}

	unit := " lines"
	if lines == 1 {
		unit = " line"
	}

	msg := "`genesis " + args + "` wrote " + strconv.Itoa(lines) + unit + " of output, which the job's log leaves out, " +
		"because the vault's kit prints the vault's unseal shares and root token there"

	if len(tasks) == 0 {
		return msg
	}

	ids := make([]string, len(tasks))
	for i, id := range tasks {
		ids[i] = strconv.Itoa(id)
	}

	return msg + "; the BOSH tasks it named are " + strings.Join(ids, ", ")
}
