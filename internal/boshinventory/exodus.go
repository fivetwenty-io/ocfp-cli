package boshinventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The bounds of the exodus fields one deployment carries. A value is at
// most maxExodusValue bytes, and a deployment keeps at most
// maxExodusFields fields and maxExodusBytes bytes of names and values in
// all, so 256 deployments stay well inside one report.
const (
	maxExodusValue  = 256
	maxExodusFields = 24
	maxExodusBytes  = 1536
)

// ErrExodusUnread is returned when an environment's exodus cannot be read:
// Genesis could not run, failed, wrote too much, or wrote no object. It
// never carries what Genesis wrote, which holds the environment's
// credentials.
var ErrExodusUnread = errors.New("the environment's exodus could not be read")

// ExodusReader reads the whole exodus of a Genesis environment. A Reader
// that is also an ExodusReader gives each deployment an environment made
// the fields of its exodus that FilterExodus keeps.
type ExodusReader interface {
	// Exodus returns the exodus of env, in the repository at dir, as
	// Genesis keeps it, with numbers as json.Number.
	Exodus(ctx context.Context, dir, env string) (map[string]any, error)
}

// standardFields are the fields Genesis writes into every exodus that are
// kept by their exact name, in the order they are kept. Each says what
// built a deployment and when, and none holds a credential.
var standardFields = []string{
	"kit_name", "kit_version", "kit_is_dev", "features", "services",
	"dated", "completed", "deployer", "version", "bosh", "iaas", "scale",
	"is_director", "use_create_env", "manifest_sha1", "manifest_type",
}

// addressWords are the last words of an address field's name, such as
// api_url or system_domain.
var addressWords = []string{"url", "domain", "fqdn", "host", "hostname", "ip", "ips", "port", "address"}

// vetoWords are words that no kept address field's name may hold. They
// only narrow the address fields and never keep a field of their own.
var vetoWords = []string{
	"password", "passwd", "pass", "pwd", "secret", "token", "key", "cert", "ca",
	"credential", "cred", "creds", "private", "auth", "session", "cookie",
	"salt", "seed", "bearer", "apikey", "approle", "client",
}

// fieldName is the form of an address field's name: lower-case words of
// letters and digits joined by underscores.
var fieldName = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

// urlScheme finds where a URL starts in a value.
var urlScheme = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://`)

// isAddressField reports whether name is an address field: of the
// fieldName form, ending in an address word, and holding no veto word.
func isAddressField(name string) bool {
	if !fieldName.MatchString(name) {
		return false
	}

	words := strings.Split(name, "_")

	if !slices.Contains(addressWords, words[len(words)-1]) {
		return false
	}

	return !slices.ContainsFunc(words, func(w string) bool { return slices.Contains(vetoWords, w) })
}

// exodusText writes v as the text a kept field carries, and reports false
// for a value the filter drops. A string is kept as it is, a boolean as
// true or false, and a finite number in its shortest decimal form. Any
// other value, such as a list or an object, is dropped.
func exodusText(v any) (string, bool) {
	var s string

	switch x := v.(type) {
	case string:
		s = x
	case bool:
		s = strconv.FormatBool(x)
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			return "", false
		}

		s = strconv.FormatFloat(f, 'f', -1, 64)
	default:
		return "", false
	}

	return s, plainValue(s)
}

// plainValue reports whether s is a value the filter keeps: valid UTF-8 of
// at most maxExodusValue bytes on one line, with no control character, no
// private key block, and no "://" unless s is one URL with no user,
// query, or fragment.
func plainValue(s string) bool {
	if len(s) > maxExodusValue || !utf8.ValidString(s) || strings.Contains(s, "-----BEGIN") {
		return false
	}

	if strings.ContainsFunc(s, unicode.IsControl) {
		return false
	}

	if !strings.Contains(s, "://") {
		return true
	}

	return bareURL(s)
}

// bareURL reports whether s is exactly one URL, starting at its scheme,
// with a host and no user, password, query, or fragment, since a
// connection string or a signed link carries its credential in one of
// those parts.
func bareURL(s string) bool {
	loc := urlScheme.FindStringIndex(s)
	if loc == nil || loc[0] != 0 || strings.ContainsAny(s, " \t") {
		return false
	}

	u, err := url.Parse(s)
	if err != nil {
		return false
	}

	return u.Host != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.Contains(s, "#")
}

// FilterExodus keeps the fields of an environment's exodus that can be
// shown, and drops every other field. It keeps a field when its name is
// one of standardFields, or an address field by isAddressField, and its
// value passes exodusText. It keeps the standard fields first, then the
// address fields in name order, and it stops before a field that would
// take the deployment past maxExodusFields or maxExodusBytes. It returns
// nil when it keeps nothing.
func FilterExodus(raw map[string]any) map[string]string {
	if len(raw) == 0 {
		return nil
	}

	var addresses []string

	for name := range raw {
		if !slices.Contains(standardFields, name) && isAddressField(name) {
			addresses = append(addresses, name)
		}
	}

	slices.Sort(addresses)

	out := map[string]string{}
	size := 0

	for _, name := range slices.Concat(standardFields, addresses) {
		v, ok := raw[name]
		if !ok {
			continue
		}

		s, ok := exodusText(v)
		if !ok {
			continue
		}

		if len(out) == maxExodusFields || size+len(name)+len(s) > maxExodusBytes {
			break
		}

		out[name] = s
		size += len(name) + len(s)
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

// Exodus returns the exodus of env, as `genesis <env> lookup --exodus .`
// prints it in the environment's repository. The object is read from the
// first line that opens one, so a line Genesis writes ahead of it is
// passed over. Nothing Genesis wrote reaches an error.
func (g GenesisReader) Exodus(ctx context.Context, dir, env string) (map[string]any, error) {
	out, err := g.run(ctx, dir, env, "lookup", "--exodus", ".")
	if err != nil {
		return nil, ErrExodusUnread
	}

	start := 0

	for start < len(out) && out[start] != '{' {
		next := bytes.IndexByte(out[start:], '\n')
		if next < 0 {
			return nil, ErrExodusUnread
		}

		start += next + 1
	}

	dec := json.NewDecoder(bytes.NewReader(out[start:]))
	dec.UseNumber()

	var m map[string]any

	if dec.Decode(&m) != nil || m == nil {
		return nil, ErrExodusUnread
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrExodusUnread
	}

	return m, nil
}
