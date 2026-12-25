package jobexec

import "regexp"

// secretMarkers match the words after which genesis quotes a secret's value
// when a check of the secret fails: a random value with characters it may
// not hold, a UUID that is not one or is not the expected one, and an X.509
// value from CredHub that is not a certificate. Genesis wraps its messages,
// so any run of punctuation and space may stand between two words.
var secretMarkers = regexp.MustCompile(`found\W+invalid\W+characters\W+in\b` +
	`|for\W+given\W+name\W+and\W+namespace\W+expected\b` +
	`|invalid\W+UUID\W+expecting\b` +
	`|expecting\W+a\W+hash\W+got\W+a\b`)

// secretMessageEnd matches the lines that genesis starts after a check's
// message: the next secret's line, the count that ends the checks, and a
// FATAL, ERROR, or PREFLIGHT FAILED line.
var secretMessageEnd = regexp.MustCompile(`^\s*(?:` +
	`(?:-\s+)?\[\s*\d+/\s*\d+\]\s` +
	`|(?:-\s+)?(?:completed|failed|aborted)\b[^\[]*\[\d+ [a-z]+/` +
	`|\[(?:FATAL|ERROR)\]` +
	`|\[[^\]]{1,128}\]\s+PREFLIGHT FAILED)`)

var secretSpace = regexp.MustCompile(`\s+`)

// secretTailMax bounds the text kept to find a marker that wraps. It is far
// longer than any marker once its spaces are run together.
const secretTailMax = 200

// secretMask withholds, from one stream of genesis's output, the values
// that genesis quotes when a secret fails its check. A value can hold
// anything, newlines included, and genesis does not always close its quote,
// so from a marker on, everything is withheld until a line that genesis
// starts after the message. Its zero value is ready to use.
type secretMask struct {
	// tail is the end of the text seen so far, for a marker that wraps or
	// that two writes split.
	tail string

	// held is set from a marker until the message ends.
	held bool
}

// line returns what the job may keep of the next line, and false when it
// keeps nothing of it.
func (m *secretMask) line(raw string) (string, bool) {
	if m.held {
		if !secretMessageEnd.MatchString(plainLine(raw)) {
			return "", false
		}

		m.held, m.tail = false, ""
	}

	plain := infoEscape.ReplaceAllString(raw, "")
	before := secretSpace.ReplaceAllString(m.tail+"\n", " ")

	loc := secretMarkers.FindStringIndex(before + plain)
	if loc == nil {
		m.keep(before + plain)

		return raw, true
	}

	m.held = true

	kept := plain[:max(loc[1]-len(before), 0)]
	if kept == "" {
		return infoWithheld, true
	}

	return kept + " " + infoWithheld, true
}

// dropped looks for a marker in p, a part of the last line that the job
// drops unread, so that the lines its value runs on to are withheld too.
func (m *secretMask) dropped(p []byte) {
	if m.held {
		return
	}

	text := m.tail + infoEscape.ReplaceAllString(string(p), "")
	if secretMarkers.MatchString(text) {
		m.held = true

		return
	}

	m.keep(text)
}

// keep holds the end of text for the next search.
func (m *secretMask) keep(text string) {
	text = secretSpace.ReplaceAllString(text, " ")
	m.tail = text[max(len(text)-secretTailMax, 0):]
}
