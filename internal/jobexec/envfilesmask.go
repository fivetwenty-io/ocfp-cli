package jobexec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// envMarker stands in place of every value that a read masks.
const envMarker = "[redacted]"

// envMinSecret is the shortest literal that is also masked wherever else the
// file repeats it.
const envMinSecret = 4

// The key words and adjacent pairs that name a secret, the list the director
// redaction uses.
var (
	envSecretWords = []string{
		"password", "passwd", "pass", "pwd", "secret", "secrets", "token", "tokens", "credential",
		"credentials", "creds", "cred", "passphrase", "apikey", "bearer", "salt", "seed", "cookie", "session",
	}
	envSecretPairs = [][2]string{
		{"private", "key"}, {"api", "key"}, {"secret", "key"}, {"access", "key"}, {"signing", "key"},
		{"encryption", "key"}, {"client", "secret"}, {"auth", "key"},
	}
	// envPlaceWords end a key that names where a secret is kept, such as
	// genesis.secrets_path, and not the secret.
	envPlaceWords = []string{"path", "mount", "slug", "prefix", "provider"}
)

var (
	envCamel   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	envNonWord = regexp.MustCompile(`[^A-Za-z0-9]+`)

	envKeyLine  = regexp.MustCompile(`^(\s*(?:-\s+)*)("(?:[^"\\]|\\.)*"|'(?:[^']|'')*'|[^\s#'"{\[][^#]*?)\s*:(\s+|$)(.*)$`)
	envItemLine = regexp.MustCompile(`^(\s*(?:-\s+)+)(.*)$`)

	envPEMBegin    = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	envPEMEnd      = regexp.MustCompile(`-----END [A-Z ]*PRIVATE KEY-----`)
	envURLPassword = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s/:@"']+:)([^\s/@"']+)@`)
	envAssignment  = regexp.MustCompile(`([A-Za-z0-9_.-]+)(\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s"']+)`)

	// The values a secret key may show, because each only refers to a
	// secret that is kept elsewhere.
	envAllowed = []*regexp.Regexp{
		regexp.MustCompile(`^\(\(\s*vault\s+[^|()]+\)\)$`),
		regexp.MustCompile(`^\(\(\s*grab\s+[A-Za-z_][A-Za-z0-9_.\[\]-]*(\s*\|\|\s*(nil|~|[A-Za-z_][A-Za-z0-9_-]*\.[A-Za-z0-9_.\[\]-]+))*\s*\)\)$`),
		regexp.MustCompile(`^\(\(\s*param\s+"[^"]*"\s*\)\)$`),
		regexp.MustCompile(`^\(\([^()\s"']+\)\)$`),
	}
)

// envMasked is a file with its literal secrets masked. secrets holds the
// literals by their YAML path, for comparing two versions, and never leaves
// the host.
type envMasked struct {
	text     string
	count    int
	withheld bool
	secrets  map[string]string
	// lines are the lines of text, and orig holds for each one the lines of
	// the file that it stands for, so a save can put them back.
	lines []string
	orig  []string
}

// envSecretKey reports whether key names a secret.
func envSecretKey(key string) bool {
	words := strings.Fields(strings.ToLower(envNonWord.ReplaceAllString(envCamel.ReplaceAllString(key, "$1 $2"), " ")))
	if len(words) == 0 || slices.Contains(envPlaceWords, words[len(words)-1]) {
		return false
	}

	for i, w := range words {
		if slices.Contains(envSecretWords, w) {
			return true
		}

		for _, p := range envSecretPairs {
			if w == p[0] && i+1 < len(words) && words[i+1] == p[1] {
				return true
			}
		}
	}

	return false
}

// envShown reports whether v may be shown under a secret key.
func envShown(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || v == envMarker || v == "~" || v == "null" {
		return true
	}

	return slices.ContainsFunc(envAllowed, func(r *regexp.Regexp) bool { return r.MatchString(v) })
}

// splitComment splits a line at the comment that ends it, if one does.
func splitComment(line string) (string, string) {
	var quote rune

	prev := ' '

	for i, c := range line {
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case (c == '"' || c == '\'') && strings.ContainsRune(" \t:[{,-", prev):
			quote = c
		case c == '#' && (prev == ' ' || prev == '\t'):
			return line[:i], line[i:]
		}

		prev = c
	}

	return line, ""
}

// assignsSecret reports whether text holds "name: value" or "name=value"
// with a secret name and a literal value.
func assignsSecret(text string) bool {
	for _, m := range envAssignment.FindAllStringSubmatch(text, -1) {
		if envSecretKey(m[1]) && !strings.HasPrefix(m[3], "((") {
			return true
		}
	}

	return false
}

// maskLine masks one line of prose, such as a commit subject.
func maskLine(s string) string {
	if assignsSecret(s) || envPEMBegin.MatchString(s) {
		return envMarker
	}

	return envURLPassword.ReplaceAllString(s, "${1}"+envMarker+"@")
}

func indentOf(s string) int { return len(s) - len(strings.TrimLeft(s, " \t")) }

// lineMasker holds what one file's masking carries from line to line.
type lineMasker struct {
	out   []string
	orig  []string
	count int
	// under is the column of the secret key whose nested lines are being
	// masked, or -1.
	under int
	inPEM bool
}

func (l *lineMasker) quoted(prefix string) string {
	l.count++

	return prefix + `"` + envMarker + `"`
}

// comment splits line, masking a comment that assigns a secret.
func (l *lineMasker) comment(line string) (string, string) {
	body, comment := splitComment(line)
	if comment != "" && assignsSecret(comment) {
		comment = "# " + envMarker
		l.count++
	}

	return body, comment
}

// startsPEM masks a private key block that is no key's own line. A block
// inside a secret value is dropped with the rest of that value.
func (l *lineMasker) startsPEM(line, body string, inside bool) bool {
	if inside || !envPEMBegin.MatchString(line) || envKeyLine.MatchString(body) {
		return false
	}

	l.inPEM = !envPEMEnd.MatchString(line)
	l.count++
	l.out = append(l.out, line[:indentOf(line)]+envMarker)

	return true
}

// line masks one line and appends what is kept of it.
func (l *lineMasker) line(line string) {
	if l.inPEM {
		l.inPEM = !envPEMEnd.MatchString(line)

		return
	}

	body, comment := l.comment(line)
	trimmed := strings.TrimSpace(body)
	ind := indentOf(line)

	// A list may sit in the column of its own key.
	if l.under >= 0 && trimmed != "" && (ind < l.under || ind == l.under && !strings.HasPrefix(trimmed, "-")) {
		l.under = -1
	}

	inside := l.under >= 0 && trimmed != ""

	if l.startsPEM(line, body, inside) {
		return
	}

	switch m := envKeyLine.FindStringSubmatch(strings.TrimRight(body, " \t\r")); {
	case trimmed == "":
		if l.under >= 0 && comment != "" {
			comment = "# " + envMarker
		}

		body += comment
	case m != nil:
		body = l.keyLine(body+comment, comment, m, inside)
	case inside:
		kept, ok := l.itemLine(body)
		if !ok {
			return
		}

		body = kept
	case assignsSecret(trimmed):
		body = l.quoted(line[:ind])
	default:
		body += comment
	}

	replaced := envURLPassword.ReplaceAllString(body, "${1}"+envMarker+"@")
	if replaced != body {
		l.count++
	}

	l.out = append(l.out, replaced)
}

// itemLine masks a list item under a secret key. A line that is no item is
// a continuation or a block scalar of a masked value, and is dropped.
func (l *lineMasker) itemLine(body string) (string, bool) {
	item := envItemLine.FindStringSubmatch(body)

	switch {
	case item == nil:
		return "", false
	case !envShown(item[2]):
		return l.quoted(item[1]), true
	}

	return body, true
}

// keyLine returns what is kept of a line that sets a key. whole is the line
// with its comment as it is to be shown.
func (l *lineMasker) keyLine(whole, comment string, m []string, inside bool) string {
	prefix, key, value := m[1], strings.Trim(m[2], `"'`), strings.TrimSpace(m[4])
	secret := inside || envSecretKey(key)

	switch {
	case secret && value == "":
		if l.under < 0 {
			l.under = len(prefix)
		}
	case secret && !envShown(value):
		if l.under < 0 {
			l.under = len(prefix)
		}

		return l.quoted(prefix + m[2] + ": ")
	case !secret && assignsSecret(value):
		return l.quoted(prefix + m[2] + ": ")
	}

	// body still holds the comment as the file had it, so put the masked one
	// in its place.
	code, _ := splitComment(whole)

	return code + comment
}

// take masks one line, and records which line of the output stands for it.
// A dropped line belongs to the last line kept, and so do the blank lines
// between them.
func (l *lineMasker) take(line string) {
	n := len(l.out)
	l.line(line)

	switch {
	case len(l.out) > n:
		l.orig = append(l.orig, line)
	case n > 0:
		for n > 1 && strings.TrimSpace(l.out[n-1]) == "" {
			l.orig[n-2] += "\n" + l.orig[n-1]
			l.out, l.orig = l.out[:n-1], l.orig[:n-1]
			n--
		}

		l.orig[n-1] += "\n" + line
	}
}

// maskLines masks a file line by line, so its comments and layout are kept.
// A secret key masks its own value and every value nested under it. The
// second result holds the lines that each line of the first stands for.
func maskLines(text string) (string, []string, int) {
	l := &lineMasker{under: -1}
	for _, line := range strings.Split(text, "\n") {
		l.take(line)
	}

	return strings.Join(l.out, "\n"), l.orig, l.count
}

// envDocuments decodes every YAML document of body.
func envDocuments(body []byte) ([]any, error) {
	var docs []any

	dec := yaml.NewDecoder(bytes.NewReader(body), yaml.UseOrderedMap())

	for {
		var v any

		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}

		if err != nil {
			return nil, fmt.Errorf("decode: %w", err)
		}

		docs = append(docs, v)
	}
}

// envLiterals collects, by YAML path, every value that must not be shown.
func envLiterals(v any, at string, secret bool, out map[string]string) {
	switch t := v.(type) {
	case yaml.MapSlice:
		for _, item := range t {
			k := fmt.Sprint(item.Key)
			envLiterals(item.Value, at+"."+k, secret || envSecretKey(k), out)
		}
	case []any:
		for i, e := range t {
			envLiterals(e, fmt.Sprintf("%s.%d", at, i), secret, out)
		}
	case nil, bool:
	case string:
		if secret && !envShown(t) ||
			envPEMBegin.MatchString(t) ||
			slices.ContainsFunc(envURLPassword.FindAllStringSubmatch(t, -1), func(m []string) bool { return m[2] != envMarker }) {
			out[at] = t
		}
	default:
		if secret {
			out[at] = fmt.Sprint(t)
		}
	}
}

// maskEnvFile masks the literal secrets of one file. It fails closed: a file
// that does not parse, or whose masked text still holds a literal, is
// withheld whole.
func maskEnvFile(body []byte) envMasked {
	withheld := envMasked{withheld: true, secrets: map[string]string{}}

	docs, err := envDocuments(body)
	if err != nil {
		return withheld
	}

	secrets := map[string]string{}
	for i, d := range docs {
		envLiterals(d, strconv.Itoa(i), false, secrets)
	}

	text, orig, count := maskLines(string(body))

	// An anchor or a copy can repeat a literal under a key that names no
	// secret.
	var parts []string

	for _, value := range secrets {
		for _, part := range strings.Split(value, "\n") {
			part = strings.TrimSpace(part)
			if len(part) >= envMinSecret {
				parts = append(parts, part)
			}
		}
	}

	slices.SortFunc(parts, func(a, b string) int { return len(b) - len(a) })

	for _, part := range parts {
		if n := strings.Count(text, part); n > 0 && !strings.Contains(envMarker, part) {
			text = strings.ReplaceAll(text, part, envMarker)
			count += n
		}
	}

	after, err := envDocuments([]byte(text))
	if err != nil {
		return withheld
	}

	left := map[string]string{}
	for i, d := range after {
		envLiterals(d, strconv.Itoa(i), false, left)
	}

	for _, v := range left {
		// A replaced anchor reads back as a list that holds "redacted".
		if v != "redacted" {
			return withheld
		}
	}

	return envMasked{text: text, count: count, secrets: secrets, lines: strings.Split(text, "\n"), orig: orig}
}
