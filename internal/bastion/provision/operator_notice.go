package provision

import (
	"strings"
	"unicode"
)

// operatorNoticeMarker starts a line that a script prints for the operator.
// Init shows the output of a script that succeeds only in the debug log, so
// a warning that someone has to act on is printed with this marker too, and
// init passes the rest of the line on.
//
// Such a line names deployments, kits, and blocs at most. It never holds a
// vault path, a URL, a secret value, or what a command printed.
const operatorNoticeMarker = "ocfp-operator: "

// operatorNoticeLimit is the most characters of one notice that init shows.
const operatorNoticeLimit = 600

// tellOperator is the shell command that prints text for the operator. The
// shell expands the variables in text, so any other character that is
// special between double quotes has to stay out of it.
func tellOperator(text string) string {
	return `echo "` + operatorNoticeMarker + text + `"`
}

// OperatorNotices splits what a script printed into its notices for the
// operator and the rest. A notice loses its control characters, because a
// directory on the bastion can have any name.
func OperatorNotices(out string) ([]string, string) {
	var notices, rest []string

	for line := range strings.SplitSeq(out, "\n") {
		text, ok := strings.CutPrefix(line, operatorNoticeMarker)
		if !ok {
			rest = append(rest, line)

			continue
		}

		text = strings.TrimSpace(strings.Map(func(r rune) rune {
			if !unicode.IsPrint(r) {
				return -1
			}

			return r
		}, text))

		if runes := []rune(text); len(runes) > operatorNoticeLimit {
			text = string(runes[:operatorNoticeLimit]) + "..."
		}

		if text != "" {
			notices = append(notices, text)
		}
	}

	return notices, strings.Join(rest, "\n")
}
