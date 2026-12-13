package jobexec

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	// cfCredentialCommand finds a cf command whose arguments carry a
	// credential: its verb ends the match, and its arguments follow. A cf
	// that ends a longer word, such as mycf, is not cf.
	cfCredentialCommand = regexp.MustCompile(`(?:^|[^\w./-])(?:[\w./-]*/)?cf[ \t]+(create-service-broker|update-service-broker|auth|login)(?:[ \t]|$)`)

	// cmdPlaceholder is a word that stands for a value, such as <password>.
	cmdPlaceholder = regexp.MustCompile(`^<[A-Za-z_ -]+>$`)

	// cmdParameter is a shell parameter, such as $1 or ${@}, which names a
	// value and does not hold one.
	cmdParameter = regexp.MustCompile(`^\$(?:[0-9@*#]|\{[^}]*\}|[A-Za-z_][A-Za-z0-9_]*)$`)
)

// cmdCredentialFlags are the cf flags whose values are credentials.
//
//nolint:gochecknoglobals // a fixed table
var cmdCredentialFlags = map[string]bool{
	"-u": true, "-p": true, "--username": true, "--password": true, "--sso-passcode": true,
}

// cmdValueFlags are the cf auth and cf login flags that take the next word
// as their value, which the job keeps.
//
//nolint:gochecknoglobals // a fixed table
var cmdValueFlags = map[string]bool{
	"-a": true, "-o": true, "-s": true, "--origin": true,
}

// cmdWord is one word of a command line: where it starts and ends in the
// line, and its value with the quoting removed.
type cmdWord struct {
	start, end int
	value      string
}

// withholdCommandCredentials returns line with the credentials that a cf
// command written on it carries replaced by [withheld]. A job's log is a
// log file, and a kit's hook can print the command it runs, so the line
// that names `cf create-service-broker` or `cf update-service-broker`
// loses the broker's user and password, and the line that names `cf auth`
// or `cf login` loses the user and the password it logs in with. The
// broker's name, a URL that carries no user, other flags, placeholders such
// as <password>, and shell parameters such as "$2" stay. A line that names
// none of these commands comes back as it was, and one that does loses its
// terminal colors.
func withholdCommandCredentials(line string) string {
	if !strings.Contains(line, "cf") {
		return line
	}

	plain := infoEscape.ReplaceAllString(line, "")

	var spans [][2]int

	for pos := 0; pos < len(plain); {
		m := cfCredentialCommand.FindStringSubmatchIndex(plain[pos:])
		if m == nil {
			break
		}

		verb := plain[pos+m[2] : pos+m[3]]
		words, end := cmdWords(plain, pos+m[3])
		spans = append(spans, cmdCredentialSpans(plain, verb, words)...)
		pos = max(end, pos+m[3])
	}

	if len(spans) == 0 {
		return line
	}

	var b strings.Builder

	last := 0
	for _, s := range spans {
		b.WriteString(plain[last:s[0]])
		b.WriteString(infoWithheld)

		last = s[1]
	}

	b.WriteString(plain[last:])

	return b.String()
}

// cmdCredentialSpans returns the parts of the line that hold the
// credentials of the cf command verb, whose words are words, in order.
func cmdCredentialSpans(line, verb string, words []cmdWord) [][2]int {
	broker := verb == "create-service-broker" || verb == "update-service-broker"

	var spans [][2]int

	positional := 0

	for i := 0; i < len(words); i++ {
		w := words[i]

		if strings.HasPrefix(w.value, "-") {
			name, _, joined := strings.Cut(w.value, "=")

			switch {
			case joined && cmdCredentialFlags[name]:
				spans = append(spans, joinedValueSpan(line, w, name))
			case !joined && !broker && cmdCredentialFlags[name] && i+1 < len(words):
				i++
				spans = append(spans, cmdSpan(words[i]))
			case !joined && !broker && cmdValueFlags[name]:
				i++
			}

			continue
		}

		keep := cmdPlaceholder.MatchString(w.value) || cmdParameter.MatchString(w.value)
		if broker {
			// A broker's name is not a credential, and neither is its URL
			// when it carries no user.
			keep = keep || positional == 0 || plainURL(w.value)
		}

		positional++

		if !keep {
			spans = append(spans, cmdSpan(w))
		}
	}

	return spans
}

// cmdSpan returns the part of the line that w takes.
func cmdSpan(w cmdWord) [2]int {
	return [2]int{w.start, w.end}
}

// joinedValueSpan returns the part of the line that holds the value of the
// flag name, written joined to it as in -p=value: the value alone when the
// word starts with the flag as written, and the whole word otherwise.
func joinedValueSpan(line string, w cmdWord, name string) [2]int {
	if strings.HasPrefix(line[w.start:w.end], name+"=") {
		return [2]int{w.start + len(name) + 1, w.end}
	}

	return cmdSpan(w)
}

// plainURL reports whether s is an http or https URL that carries no user
// and no query, so it holds no credential.
func plainURL(s string) bool {
	u, err := url.Parse(s)

	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil && u.RawQuery == ""
}

// cmdEnds holds the characters that end a command when no quote holds them.
const cmdEnds = ";&|)}`"

// cmdWords splits the line into shell words from i, the way a shell reads
// them, until the command ends. A command ends at the line's end or at an
// unquoted ;, &, |, ), }, or backquote, and cmdWords returns where it
// ended. A quote that is never closed runs to the line's end.
func cmdWords(line string, i int) ([]cmdWord, int) {
	var words []cmdWord

	for {
		for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
			i++
		}

		if i >= len(line) || strings.IndexByte(cmdEnds, line[i]) >= 0 {
			return words, i
		}

		w := cmdWordAt(line, i)
		words = append(words, w)
		i = w.end
	}
}

// cmdWordAt reads the shell word that starts at i, which is neither a blank
// nor the end of a command.
func cmdWordAt(line string, i int) cmdWord {
	w := cmdWord{start: i}

	var v strings.Builder

	for i < len(line) {
		c := line[i]
		if c == ' ' || c == '\t' || strings.IndexByte(cmdEnds, c) >= 0 {
			break
		}

		switch {
		case c == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				end = len(line) - i - 1
			}

			v.WriteString(line[i+1 : i+1+end])
			i += end + 2
		case c == '"':
			i = cmdDoubleQuoted(line, i+1, &v) + 1
		case c == '\\' && i+1 < len(line):
			v.WriteByte(line[i+1])

			i += 2
		default:
			v.WriteByte(c)

			i++
		}
	}

	w.end = min(i, len(line))
	w.value = v.String()

	return w
}

// cmdDoubleQuoted writes to v what the double quote that opens before i
// holds, with its backslash escapes undone, and returns where it closes,
// or the line's end when it never does.
func cmdDoubleQuoted(line string, i int, v *strings.Builder) int {
	for i < len(line) && line[i] != '"' {
		if line[i] == '\\' && i+1 < len(line) {
			i++
		}

		v.WriteByte(line[i])

		i++
	}

	return i
}
