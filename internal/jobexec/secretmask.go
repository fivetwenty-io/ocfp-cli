package jobexec

import (
	"regexp"
	"strings"
)

// secretRules match the words after which genesis quotes a secret's value
// when a check of the secret fails: a random value with characters it may
// not hold, a UUID that is not one or is not the expected one, and an X.509
// value from CredHub that is not a certificate. Genesis wraps its messages,
// so any run of punctuation and space may stand between two words.
//
// Each rule has a word that its marker cannot match without, so that text
// without the word is not searched, and starts with a literal word, so that
// the search skips to the places where that word stands.
var secretRules = []struct {
	word   string
	marker *regexp.Regexp
}{
	{"invalid", regexp.MustCompile(`found\W+invalid\W+characters\W+in\b`)},
	{"namespace", regexp.MustCompile(`for\W+given\W+name\W+and\W+namespace\W+expected\b`)},
	{"invalid", regexp.MustCompile(`invalid\W+UUID\W+expecting\b`)},
	{"hash", regexp.MustCompile(`expecting\W+a\W+hash\W+got\W+a\b`)},
}

// secretSearches returns the markers that text could hold.
func secretSearches(text string) []*regexp.Regexp {
	var out []*regexp.Regexp

	for _, r := range secretRules {
		if strings.Contains(text, r.word) {
			out = append(out, r.marker)
		}
	}

	return out
}

// secretMarker returns where the first marker in text starts and ends, or
// nil when text holds none.
func secretMarker(text string) []int {
	var first []int

	for _, marker := range secretSearches(text) {
		loc := marker.FindStringIndex(text)
		if loc != nil && (first == nil || loc[0] < first[0]) {
			first = loc
		}
	}

	return first
}

// withoutEscapes returns text without its terminal escape sequences.
func withoutEscapes(text string) string {
	if strings.IndexByte(text, '\x1b') < 0 {
		return text
	}

	return infoEscape.ReplaceAllString(text, "")
}

// secretMessageEnd matches the lines that genesis starts after a check's
// message: the next secret's line, the count that ends the checks, and a
// FATAL, ERROR, or PREFLIGHT FAILED line.
var secretMessageEnd = regexp.MustCompile(`^\s*(?:` +
	`(?:-\s+)?\[\s*\d+/\s*\d+\]\s` +
	`|(?:-\s+)?(?:completed|failed|aborted)\b[^\[]*\[\d+ [a-z]+/` +
	`|\[(?:FATAL|ERROR)\]` +
	`|\[[^\]]{1,128}\]\s+PREFLIGHT FAILED)`)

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

	plain := withoutEscapes(raw)

	// The line break is a space, and the tail has none of its own to
	// double.
	before := m.tail
	if !strings.HasSuffix(before, " ") {
		before += " "
	}

	loc := secretMarker(before + plain)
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

	// The escapes are removed after the tail is joined on, so that one
	// which two writes split goes too.
	text := withoutEscapes(m.tail + string(p))
	if secretMarker(text) != nil {
		m.held = true

		return
	}

	m.keep(text)
}

// keep holds the end of text for the next search.
func (m *secretMask) keep(text string) {
	m.tail, _ = secretTail(text)
}

// secretTail returns the last secretTailMax bytes that text has once each
// run of its spaces is one space, and how many bytes of text it read to
// make them. It reads from the end, so a long line costs no more than a
// short one.
func secretTail(text string) (string, int) {
	var buf [secretTailMax]byte

	i, n, space := len(text), len(buf), false

	for i > 0 && n > 0 {
		i--

		c := text[i]

		switch c {
		case ' ', '\t', '\n', '\f', '\r':
			if space {
				continue
			}

			c, space = ' ', true
		default:
			space = false
		}

		n--
		buf[n] = c
	}

	return string(buf[n:]), len(text) - i
}
