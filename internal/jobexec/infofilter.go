package jobexec

import (
	"regexp"
	"strconv"
	"strings"
)

// infoWithheld stands in for a value that genesis info printed and the job
// does not keep.
const infoWithheld = "[withheld]"

// maxInfoFatal bounds a FATAL line that the job keeps.
const maxInfoFatal = 300

var (
	// infoEscape is a terminal color or cursor sequence.
	infoEscape = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

	// infoKeyLine is a line that names a key, with its indent, its key,
	// and its value, which may be empty. A key holds letters and a little
	// punctuation, and never a digit, so a token never reads as a key.
	infoKeyLine = regexp.MustCompile(`^(\s*)([A-Za-z][A-Za-z _./()-]{0,47}):(?:\s+(.*))?$`)

	// infoWord is a word of prose: letters, joined by a hyphen or an
	// apostrophe, or a short number.
	infoWord = regexp.MustCompile(`^(?:[A-Za-z]+(?:['-][A-Za-z]+)*|[0-9]{1,4})$`)
)

// infoSafeKeys are the keys whose values the job keeps, as infoKey writes
// them. Every other key keeps its name and loses its value, whatever it is
// called, because a kit can print a credential under any name.
//
//nolint:gochecknoglobals // a fixed table
var infoSafeKeys = map[string]bool{
	"api": true, "api url": true, "apps domain": true, "cpi": true,
	"deployment": true, "director": true, "domain": true, "env": true,
	"environment": true, "kit": true, "kit version": true, "name": true,
	"organization": true, "space": true, "status": true, "stemcell": true,
	"system domain": true, "uaa url": true, "upstream version": true,
	"url": true, "uuid": true, "version": true,
}

// infoFilter turns the lines that genesis info writes into the lines a
// job's log may keep. The job's log is a log file, and a kit's info hook
// prints credentials, so the filter keeps only what it can tell is not
// one: a blank or rule line, plain prose, a FATAL line, and a key line,
// whose value it keeps only for a key in infoSafeKeys. It withholds every
// other line, and counts the lines it withheld in a row.
type infoFilter struct {
	withheld int
}

// line returns the line the job keeps for raw, and false when the filter
// withholds all of it.
func (f *infoFilter) line(raw string) (string, bool) {
	line := strings.TrimRight(infoEscape.ReplaceAllString(raw, ""), " \t\r")
	trimmed := strings.TrimSpace(line)

	switch {
	case trimmed == "" || strings.Trim(trimmed, "=-_*~#.─ ") == "":
		return line, true
	case strings.HasPrefix(trimmed, "[FATAL]"):
		if len(line) > maxInfoFatal {
			line = line[:maxInfoFatal] + "..."
		}

		return line, true
	}

	if m := infoKeyLine.FindStringSubmatch(line); m != nil {
		indent, key, value := m[1], strings.TrimSpace(m[2]), strings.TrimSpace(m[3])

		switch {
		case value == "":
			return indent + key + ":", true
		case infoSafeKeys[infoKey(key)] && infoSafeValue(value):
			return indent + key + ": " + value, true
		default:
			return indent + key + ": " + infoWithheld, true
		}
	}

	if infoProse(trimmed) {
		return line, true
	}

	f.withheld++

	return "", false
}

// pending returns the line that counts the lines withheld since the last
// line the filter kept, and starts the count again. It returns "" when it
// withheld none.
func (f *infoFilter) pending() string {
	n := f.withheld
	f.withheld = 0

	switch n {
	case 0:
		return ""
	case 1:
		return "[1 line withheld]"
	default:
		return "[" + strconv.Itoa(n) + " lines withheld]"
	}
}

// infoKey is key in lower case, with its underscores and hyphens read as
// spaces and its spaces run together.
func infoKey(key string) string {
	key = strings.NewReplacer("_", " ", "-", " ").Replace(strings.ToLower(key))

	return strings.Join(strings.Fields(key), " ")
}

// infoSafeValue reports whether the job may keep value under a key in
// infoSafeKeys. A URL that carries a user or a query is withheld, since
// either can hold a credential.
func infoSafeValue(value string) bool {
	if len(value) > 200 || strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return false
	}

	_, rest, isURL := strings.Cut(value, "://")
	if !isURL {
		return true
	}

	authority, _, _ := strings.Cut(rest, "/")

	return !strings.Contains(authority, "@") && !strings.ContainsAny(rest, "?#")
}

// infoProse reports whether line is plain prose: at least three words,
// each of letters or a short number once its punctuation is set aside. A
// generated credential mixes letters and digits, or runs longer than a
// word, so it never reads as prose.
func infoProse(line string) bool {
	words := strings.Fields(line)
	if len(words) < 3 {
		return false
	}

	for _, w := range words {
		w = strings.Trim(w, `()[]{}.,:;!?'"*•>`)
		if w == "" {
			continue
		}

		if len(w) > 20 || !infoWord.MatchString(w) {
			return false
		}
	}

	return true
}
