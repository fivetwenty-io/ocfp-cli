package jobexec

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// relayLineMax bounds how many of Genesis's error lines a deploy relays.
const relayLineMax = 24

// relayCharMax bounds the characters of one relayed line.
const relayCharMax = 240

// relayHaltMax bounds the characters of the halt a refusal names.
const relayHaltMax = 400

// relayColumns is the width a relaying run of genesis wraps its messages
// at. It is wide enough that genesis never breaks a value across lines, so
// the credential checks below always see a value whole, and narrower than
// withheldLineMax, so the stream keeps each line.
const relayColumns = 4000

// relayAnsi matches a terminal control sequence.
var relayAnsi = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// relayMarker matches a line that Genesis's logger starts with its FATAL or
// ERROR label, in the pointer, plain, or fun style, and captures the label
// and the message.
var relayMarker = regexp.MustCompile(`^\s*\[?[^\sA-Za-z0-9\[\]]{0,8}(FATAL|ERROR)\]?\s+(?:[^\sA-Za-z0-9]{1,4}\s+)?(\S.*)$`)

// relayPreflight matches the line that `genesis check` ends a failed
// preflight with.
var relayPreflight = regexp.MustCompile(`^\s*\[[^\]]{1,128}\]\s+PREFLIGHT FAILED\s*$`)

// relayHalts are the starts of the FATAL messages that Genesis's deploy
// command halts with when a preflight check fails. Genesis exits at each
// of them before it begins the deploy, so a run that ended at one never
// reached the kit's post-deploy hook, which initializes and unseals a
// vault and prints its shares and root token.
var relayHalts = []string{
	"Preflight checks failed",
	"Stemcell check failed:",
	"Failed to fix stemcells:",
	"Failed to fix secrets:",
}

// relayDeployBegins is the notice Genesis prints as it leaves its checks
// for the deploy itself. No line after it is relayed.
const relayDeployBegins = "initiating BOSH deploy"

// relayWords matches words that name a credential.
var relayWords = regexp.MustCompile(`(?i)unseal|root[ _-]?token|\btokens?\b|secret[ _-]?id|passw(or)?d|private[ _-]?key|\bshares?\b|\bcredentials?\b`)

// relayRun matches a run of the characters that keys, shares, and tokens
// are made of.
var relayRun = regexp.MustCompile(`[A-Za-z0-9+/=_.\-]{20,}`)

// credentialShaped reports whether line names a credential or carries a
// long run that mixes digits and letters, or upper and lower case, as
// shares, keys, and tokens do. It errs toward leaving a line out.
func credentialShaped(line string) bool {
	if relayWords.MatchString(line) {
		return true
	}

	for _, run := range relayRun.FindAllString(line, -1) {
		var digit, letter, upper, lower bool

		for _, r := range run {
			switch {
			case unicode.IsDigit(r):
				digit = true
			case unicode.IsUpper(r):
				letter, upper = true, true
			case unicode.IsLower(r):
				letter, lower = true, true
			}
		}

		if (digit && letter) || (upper && lower) {
			return true
		}
	}

	return false
}

// plainLine is line with its control sequences taken out and only the
// text after its last carriage return, as a terminal would show it.
func plainLine(line string) string {
	line = relayAnsi.ReplaceAllString(line, "")
	if i := strings.LastIndexByte(line, '\r'); i >= 0 {
		line = line[i+1:]
	}

	return strings.TrimRightFunc(line, unicode.IsSpace)
}

// clip cuts s to limit characters, marking the cut.
func clip(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}

	r := []rune(s)

	return string(r[:limit-1]) + "…"
}

// isHalt reports whether msg is a FATAL message that Genesis's deploy
// command halts its preflight with.
func isHalt(msg string) bool {
	for _, h := range relayHalts {
		if strings.HasPrefix(msg, h) {
			return true
		}
	}

	return false
}

// relayClass returns the form of text a relaying stream keeps, whether it
// starts a block of error lines, and whether it is the halt of a
// preflight. It reports false for a line that is neither a marker nor,
// inside a block, an indented line under one.
func relayClass(text string, block bool) (kept string, start, halt, ok bool) {
	if m := relayMarker.FindStringSubmatch(text); m != nil {
		return m[1] + ": " + m[2], true, m[1] == "FATAL" && isHalt(m[2]), true
	}

	if relayPreflight.MatchString(text) {
		return strings.TrimSpace(text), true, true, true
	}

	if block && text != "" && (text[0] == ' ' || text[0] == '\t') {
		return "  " + strings.TrimSpace(text), false, false, true
	}

	return "", false, false, false
}

// relayScan looks at one whole line of a relaying stream. It keeps a line
// that carries Genesis's FATAL or ERROR label, or its PREFLIGHT FAILED
// line, and the indented lines directly under it, unless the line or one
// before it in its block is credential-shaped. It keeps the halt's own
// block apart, for the refusal to name. Lines past relayLineMax are
// counted and left out.
func (w *withheld) relayScan(raw string) {
	text := plainLine(raw)

	if strings.Contains(text, relayDeployBegins) {
		w.deploying = true
		w.endBlock()

		return
	}

	// After the check above, so that a withheld line still ends the relay.
	text, ok := w.mask.line(text)
	if !ok {
		return
	}

	kept, start, halt, ok := relayClass(text, w.block)
	if !ok {
		w.endBlock()

		return
	}

	if start {
		w.block, w.tainted, w.inHalt = true, false, false
		w.halted = w.halted || halt
	}

	if w.tainted || credentialShaped(kept) {
		w.taint()

		return
	}

	switch {
	case start && halt && w.halt == nil:
		w.halt, w.inHalt = []string{strings.TrimPrefix(kept, "FATAL: ")}, true
	case !start && w.inHalt:
		w.halt = append(w.halt, strings.TrimSpace(kept))
	}

	if len(w.errs) >= relayLineMax {
		w.left++

		return
	}

	w.errs = append(w.errs, clip(kept, relayCharMax))
}

// taint leaves the line out, and every line after it in its block.
func (w *withheld) taint() {
	w.tainted, w.inHalt = true, false
	w.left++
}

// endBlock ends the block of error lines in progress.
func (w *withheld) endBlock() {
	w.block, w.tainted, w.inHalt = false, false, false
}

// relayReport is what a relaying run of genesis may show of its output.
type relayReport struct {
	lines []string
	halt  string
	left  int
}

// relayedErrors returns the error lines the streams kept, and the halt
// Genesis stopped at, when, and only when, a stream saw Genesis halt its
// preflight and none saw it begin the deploy. Otherwise it returns
// nothing, and the output stays withheld whole.
func relayedErrors(streams ...*withheld) relayReport {
	var (
		r        relayReport
		halted   bool
		deployed bool
	)

	for _, w := range streams {
		w.close()

		w.mu.Lock()
		halted = halted || (w.relay && w.halted)
		deployed = deployed || w.deploying || len(w.tasks) > 0
		w.mu.Unlock()
	}

	if !halted || deployed {
		return relayReport{}
	}

	for _, w := range streams {
		w.mu.Lock()

		if w.relay {
			r.left += w.left

			for _, l := range w.errs {
				if len(r.lines) >= relayLineMax {
					r.left++

					continue
				}

				r.lines = append(r.lines, l)
			}

			if r.halt == "" && w.halt != nil {
				r.halt = clip(strings.Join(w.halt, " "), relayHaltMax)
			}
		}

		w.mu.Unlock()
	}

	return r
}
