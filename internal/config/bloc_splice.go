package config

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// BlocEditRefusalError is an edit that cannot be spliced into the file safely.
// Its reason names keys and never a value, and errors.Is finds
// ErrBlocEditUnsafe in it.
type BlocEditRefusalError struct {
	Reason string
}

func (r *BlocEditRefusalError) Error() string { return r.Reason }

// Unwrap makes a refusal an ErrBlocEditUnsafe.
func (r *BlocEditRefusalError) Unwrap() error { return ErrBlocEditUnsafe }

func refused(format string, args ...any) error {
	return &BlocEditRefusalError{Reason: fmt.Sprintf(format, args...)}
}

const byteOrderMark = "\ufeff"

// defaultIndent is how much deeper a block goes in a file that shows none.
const defaultIndent = 2

// text is a config file as lines, each with the line break it had.
type text struct {
	lines []string
	eol   string
}

func newText(data []byte) *text {
	t := &text{lines: strings.SplitAfter(string(data), "\n"), eol: "\n"}
	if t.lines[len(t.lines)-1] == "" {
		t.lines = t.lines[:len(t.lines)-1]
	}

	if len(t.lines) > 0 && strings.HasSuffix(t.lines[0], "\r\n") {
		t.eol = "\r\n"
	}

	return t
}

func (t *text) bytes() []byte { return []byte(strings.Join(t.lines, "")) }

// cut splits line i into its content and its line break.
func (t *text) cut(i int) (string, string) {
	body := strings.TrimRight(t.lines[i], "\r\n")

	return body, t.lines[i][len(body):]
}

// significant is the first line from i on that is neither blank nor a
// comment, with its indent, or -1.
func (t *text) significant(i int) (int, int) {
	for ; i < len(t.lines); i++ {
		body, _ := t.cut(i)
		rest := strings.TrimLeft(body, " \t")

		if rest != "" && rest[0] != '#' {
			return i, len(body) - len(rest)
		}
	}

	return -1, 0
}

// insert puts lines, which have no line break, before line i. A file that
// ended without one still does.
func (t *text) insert(i int, lines []string) {
	open := i > 0 && i == len(t.lines) && !strings.HasSuffix(t.lines[i-1], "\n")

	if i > 0 && !strings.HasSuffix(t.lines[i-1], "\n") {
		t.lines[i-1] += t.eol
	}

	for n := range lines {
		lines[n] += t.eol
	}

	if open {
		lines[len(lines)-1] = strings.TrimSuffix(lines[len(lines)-1], t.eol)
	}

	t.lines = slices.Insert(t.lines, i, lines...)
}

// keyAt is where a key sits: its line, the byte where it starts, and the
// byte of its colon.
type keyAt struct {
	line, start, colon int
}

// locate finds in t the key that the parser put at tok.
func (t *text) locate(key yaml.MapKeyNode, name string) (keyAt, error) {
	tok := key.GetToken()
	// The name may be the file's own, so the refusal gives the place.
	lost := refused("the key at line %d, column %d cannot be found in the file's text",
		tok.Position.Line, tok.Position.Column)

	i := tok.Position.Line - 1
	if i < 0 || i >= len(t.lines) {
		return keyAt{}, lost
	}

	body, _ := t.cut(i)

	start := 0
	if i == 0 && strings.HasPrefix(body, byteOrderMark) {
		start = len(byteOrderMark)
	}

	for col := 1; col < tok.Position.Column && start < len(body); col++ {
		_, n := utf8.DecodeRuneInString(body[start:])
		start += n
	}

	end := start

	switch {
	case strings.HasPrefix(body[start:], name):
		end += len(name)
	case strings.HasPrefix(body[start:], `"`+name+`"`), strings.HasPrefix(body[start:], "'"+name+"'"):
		end += len(name) + 2
	default:
		return keyAt{}, lost
	}

	colon := end + len(body[end:]) - len(strings.TrimLeft(body[end:], " \t"))
	if colon >= len(body) || body[colon] != ':' {
		return keyAt{}, lost
	}

	return keyAt{line: i, start: start, colon: colon}, nil
}

// inline is a value written on one line: the bytes [from, to) of it, and the
// quote it is written in, 0 for none. kind is 'p' plain or quoted, or '['.
type inline struct {
	from, to    int
	kind, quote byte
}

// scanInline reads the value that starts at from in body. A value that does
// not end on its line, and one that is not a scalar or a flow list, is
// refused.
func scanInline(body string, from int, name string) (inline, error) {
	v := inline{from: from, to: from, kind: 'p', quote: 0}
	long := tooLong(name)

	err := notPlain(body[from], name)
	if err != nil {
		return v, err
	}

	switch body[from] {
	case '"', '\'':
		end := closingQuote(body, from)
		if end < 0 {
			return v, long
		}

		v.to, v.quote = end+1, body[from]
	case '[':
		return scanList(body, v, name)
	default:
		end := len(body)

		for i := from + 1; i < len(body); i++ {
			if body[i] == '#' && (body[i-1] == ' ' || body[i-1] == '\t') {
				end = i

				break
			}
		}

		v.to = from + len(strings.TrimRight(body[from:end], " \t"))

		return v, nil
	}

	rest := strings.TrimLeft(body[v.to:], " \t")
	if rest != "" && rest[0] != '#' {
		return v, long
	}

	return v, nil
}

// tooLong refuses a value that does not end on its line.
func tooLong(name string) error {
	return refused("%s is written on more than one line, or as a block of text", name)
}

// notPlain refuses a value that starts with c when c opens something other
// than a scalar or a flow list.
func notPlain(c byte, name string) error {
	switch c {
	case '&':
		return refused("%s has an anchor, which other parts of the file can refer to", name)
	case '*':
		return refused("%s is an alias of a value elsewhere in the file", name)
	case '!':
		return refused("%s carries a YAML tag", name)
	case '{':
		return refused("%s is a flow map ({...})", name)
	case '|', '>':
		return tooLong(name)
	}

	return nil
}

// scanList reads the flow list that starts at v.from in body.
func scanList(body string, v inline, name string) (inline, error) {
	for i := v.from + 1; i < len(body); i++ {
		switch body[i] {
		case '"', '\'':
			i = closingQuote(body, i)
			if i < 0 {
				return v, tooLong(name)
			}
		case '[', '{', '&', '*', '!':
			return v, refused("%s is a list that holds more than plain entries", name)
		case ']':
			v.to, v.kind = i+1, '['

			rest := strings.TrimLeft(body[v.to:], " \t")
			if rest != "" && rest[0] != '#' {
				return v, tooLong(name)
			}

			return v, nil
		}
	}

	return v, tooLong(name)
}

// closingQuote is the index of the quote that closes the one at i, or -1.
func closingQuote(body string, i int) int {
	q := body[i]

	for j := i + 1; j < len(body); j++ {
		switch {
		case q == '"' && body[j] == '\\':
			j++
		case body[j] != q:
		case q == '\'' && j+1 < len(body) && body[j+1] == '\'':
			j++
		default:
			return j
		}
	}

	return -1
}

// written is how v reads in the file, in the quote that the value it
// replaces was in when v is a string.
func written(v any, quote byte, flow bool, name string) (string, error) {
	if list, ok := v.([]string); ok {
		entries := make([]string, len(list))

		for i, s := range list {
			e, err := written(s, 0, true, name)
			if err != nil {
				return "", err
			}

			entries[i] = e
		}

		return "[" + strings.Join(entries, ", ") + "]", nil
	}

	s, isString := v.(string)
	if isString {
		switch {
		case strings.ContainsAny(s, "\r\n"):
			return "", refused("the new value of %s holds a line break", name)
		case quote == '\'':
			return "'" + strings.ReplaceAll(s, "'", "''") + "'", nil
		case quote == '"':
			return strconv.Quote(s), nil
		}
	}

	node, err := yaml.ValueToNode(v)
	if err != nil {
		return "", refused("the new value of %s cannot be written as YAML", name)
	}

	out := node.String()
	if isString && flow && strings.ContainsAny(out, ",[]{}") && out[0] != '"' && out[0] != '\'' {
		out = strconv.Quote(s)
	}

	return out, nil
}

// step is one mapping on the way to an edited key.
type step struct {
	m *yaml.MappingNode

	// header is where the key that holds m sits, and nil at the root.
	header *keyAt

	// unit is how much deeper the file writes a block than its key.
	unit int
}

// parseFault says why the file could not be read, in words of our own.
func parseFault(err error) string {
	var fault *yaml.Error
	if errors.As(err, &fault) && fault.Kind == yaml.KindDuplicateKey {
		return "the file names a key twice"
	}

	return "the file does not parse as YAML"
}

// spliceEdit applies one edit to data.
func spliceEdit(data []byte, bloc, source string, e BlocEdit) ([]byte, error) {
	name := strings.Join(e.Path, ".")

	for _, p := range e.Path {
		if !blocYAMLName.MatchString(p) {
			return nil, refused("%s is not a key this edit can write", name)
		}
	}

	// The parser counts a CR LF as two lines, so it reads a copy without
	// the CRs, whose lines and columns are the file's own.
	file, err := yaml.ParseBytes(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), yaml.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", source, refused("%s", parseFault(err)))
	}

	root, err := blocYAMLPath(file, bloc, source)
	if err != nil {
		return nil, err
	}

	if len(file.Docs) != 1 {
		return nil, refused("the file holds more than one YAML document")
	}

	path := e.Path
	above := 0

	if root != "$" {
		path = append([]string{"blocs", bloc}, e.Path...)
		above = 2
	}

	t := newText(data)
	at := step{header: nil, unit: defaultIndent}

	at.m, err = asMapping(file.Docs[0].Body, "the file", name)
	if err != nil {
		return nil, err
	}

	for i, part := range path {
		kv, err := at.find(part)
		if err != nil {
			return nil, err
		}

		last := i == len(path)-1

		if kv == nil {
			if e.Remove {
				return data, nil
			}

			return t.add(at, path[i:], e.Value)
		}

		key, err := t.locate(kv.Key, part)
		if err != nil {
			return nil, err
		}

		if last {
			return t.change(kv, key, name, e)
		}

		if kv.Value.Type() == yaml.NullType {
			if e.Remove {
				return data, nil
			}

			// The bloc's own entry, and what is above it, is never filled in.
			return t.fill(at, key, path[i:], e.Value, name, i < above)
		}

		at, err = t.enter(at, kv, key, part, name)
		if err != nil {
			return nil, err
		}
	}

	return nil, refused("%s names nothing to edit", name)
}

// fill adds the rest of the path under the empty block that path starts at.
// A key with nothing after it is such a block, and any other null is not.
func (t *text) fill(s step, key keyAt, path []string, v any, name string, fixed bool) ([]byte, error) {
	body, _ := t.cut(key.line)
	rest := strings.TrimLeft(body[key.colon+1:], " \t")

	if !fixed && (rest == "" || rest[0] == '#') {
		return t.add(step{m: nil, header: &key, unit: s.unit}, path[1:], v)
	}

	return nil, refused("%s is not a block in the file, so %s cannot be added under it", path[0], name)
}

// enter is the step into the block that kv holds under key.
func (t *text) enter(s step, kv *yaml.MappingValueNode, key keyAt, part, name string) (step, error) {
	m, err := asMapping(kv.Value, part, name)
	if err != nil {
		return s, err
	}

	if len(m.Values) > 0 {
		first, err := t.locate(m.Values[0].Key, strings.Trim(m.Values[0].Key.GetToken().Value, `"'`))
		if err == nil && first.start > key.start {
			s.unit = first.start - key.start
		}
	}

	s.m, s.header = m, &key

	return s, nil
}

// asMapping is node as a block mapping.
func asMapping(node yaml.Node, part, name string) (*yaml.MappingNode, error) {
	switch m := node.(type) {
	case *yaml.MappingNode:
		if m.IsFlowStyle {
			return nil, refused("%s is a flow map ({...}), so %s cannot be changed alone", part, name)
		}

		return m, nil
	case *yaml.AnchorNode:
		return nil, refused("%s has an anchor, which other parts of the file can refer to", part)
	case *yaml.AliasNode:
		return nil, refused("%s is an alias of a block elsewhere in the file", part)
	case *yaml.TagNode:
		return nil, refused("%s carries a YAML tag", part)
	default:
		return nil, refused("%s is not a block in the file", part)
	}
}

// find is the entry of name in the step's mapping, or nil. A mapping that
// merges another one in, or that names the key twice, is refused.
func (s step) find(name string) (*yaml.MappingValueNode, error) {
	var found *yaml.MappingValueNode

	for _, v := range s.m.Values {
		if v.Key.IsMergeKey() {
			return nil, refused("the block that would hold %s merges in an alias (<<)", name)
		}

		if strings.Trim(v.Key.GetToken().Value, `"'`) != name {
			continue
		}

		if found != nil {
			return nil, refused("the file names %s twice in one block", name)
		}

		found = v
	}

	return found, nil
}

// add puts the keys of path and v as the first lines of the step's block,
// under the block's own key, each key one step deeper than the one before.
func (t *text) add(s step, path []string, v any) ([]byte, error) {
	value, err := written(v, 0, false, strings.Join(path, "."))
	if err != nil {
		return nil, err
	}

	// The root of a flat file runs to its end.
	line, indent, unit := len(t.lines), 0, s.unit

	if s.header != nil {
		line, indent = s.header.line+1, s.header.start+unit

		if s.m != nil {
			first, err := t.locate(s.m.Values[0].Key, strings.Trim(s.m.Values[0].Key.GetToken().Value, `"'`))
			if err != nil {
				return nil, err
			}

			indent, unit = first.start, first.start-s.header.start
		}
	}

	lines := make([]string, len(path))

	for i, name := range path {
		lines[i] = strings.Repeat(" ", indent+i*unit) + name + ":"
	}

	lines[len(lines)-1] += " " + value

	t.insert(line, lines)

	return t.bytes(), nil
}

// change replaces or removes the value of the key at key.
func (t *text) change(kv *yaml.MappingValueNode, key keyAt, name string, e BlocEdit) ([]byte, error) {
	err := unchangeable(kv.Value, name)
	if err != nil {
		return nil, err
	}

	body, end := t.cut(key.line)
	from := len(body) - len(strings.TrimLeft(body[key.colon+1:], " \t"))
	empty := from == len(body) || body[from] == '#'

	next, indent := t.significant(key.line + 1)
	below := next >= 0 && indent > key.start

	if e.Remove {
		if below || (empty && kv.Value.Type() == yaml.SequenceType) {
			return nil, refused("%s runs over more than one line, so it cannot be removed alone", name)
		}

		t.lines = slices.Delete(t.lines, key.line, key.line+1)

		return t.bytes(), nil
	}

	list, isList := e.Value.([]string)

	if empty {
		return t.changeEmpty(kv, key, list, isList, below, name, e.Value)
	}

	held, err := scanInline(body, from, name)
	if err != nil {
		return nil, err
	}

	if below {
		return nil, refused("%s is written on more than one line, or as a block of text", name)
	}

	if held.kind == '[' && !isList {
		return nil, refused("%s holds a list", name)
	}

	value, err := written(e.Value, held.quote, false, name)
	if err != nil {
		return nil, err
	}

	t.lines[key.line] = body[:held.from] + value + body[held.to:] + end

	return t.bytes(), nil
}

// unchangeable refuses a value that is not a scalar or a list on its own.
func unchangeable(value yaml.Node, name string) error {
	switch v := value.(type) {
	case *yaml.AnchorNode:
		return refused("%s has an anchor, which other parts of the file can refer to", name)
	case *yaml.AliasNode:
		return refused("%s is an alias of a value elsewhere in the file", name)
	case *yaml.TagNode:
		return refused("%s carries a YAML tag", name)
	case *yaml.MappingNode:
		if v.IsFlowStyle {
			return refused("%s is a flow map ({...})", name)
		}

		return refused("%s holds a block of keys", name)
	case *yaml.MappingValueNode:
		return refused("%s holds a block of keys", name)
	case *yaml.LiteralNode:
		return tooLong(name)
	}

	return nil
}

// changeEmpty writes a key that has no value on its own line, which holds
// either nothing or a block list on the lines below it.
func (t *text) changeEmpty(
	kv *yaml.MappingValueNode, key keyAt, list []string, isList, below bool, name string, v any,
) ([]byte, error) {
	if seq, ok := kv.Value.(*yaml.SequenceNode); ok && !seq.IsFlowStyle {
		if !isList {
			return nil, refused("%s holds a list", name)
		}

		return t.changeList(key, list, name)
	}

	if kv.Value.Type() != yaml.NullType || below {
		return nil, tooLong(name)
	}

	value, err := written(v, 0, false, name)
	if err != nil {
		return nil, err
	}

	body, end := t.cut(key.line)
	t.lines[key.line] = body[:key.colon+1] + " " + value + body[key.colon+1:] + end

	return t.bytes(), nil
}

// entry is one entry of a block list: the lines of comment above it, its own
// line, and what it says.
type entry struct {
	above []string
	line  string
	value string
	quote byte
}

// entries reads the block list that starts at line first with indent. It
// answers each entry, what the first one has before its value, and the last
// entry's line.
func (t *text) entries(first, indent int, name string) ([]entry, string, int, error) {
	var (
		held  []entry
		above []string
		last  = first
		dash  string
	)

	for i := first; i < len(t.lines); i++ {
		body, _ := t.cut(i)
		rest := strings.TrimLeft(body, " \t")
		at := len(body) - len(rest)

		if rest == "" || rest[0] == '#' {
			above = append(above, t.lines[i])

			continue
		}

		isEntry := rest == "-" || strings.HasPrefix(rest, "- ")

		if at > indent {
			return nil, "", 0, refused("an entry of the list %s runs over more than one line", name)
		}

		if at < indent || !isEntry {
			break
		}

		from := len(body) - len(strings.TrimLeft(rest[1:], " \t"))
		if from >= len(body) {
			return nil, "", 0, refused("an entry of the list %s is not a plain value", name)
		}

		v, err := scanInline(body, from, "an entry of the list "+name)
		if err != nil {
			return nil, "", 0, err
		}

		var value string

		if v.kind != 'p' || (v.quote == 0 && strings.Contains(body[v.from:v.to], ": ")) ||
			yaml.Unmarshal([]byte(body[v.from:v.to]), &value) != nil {
			return nil, "", 0, refused("an entry of the list %s is not a plain value", name)
		}

		if len(held) == 0 {
			dash = body[:from]
		}

		held = append(held, entry{above: above, line: t.lines[i], value: value, quote: v.quote})
		above, last = nil, i
	}

	return held, dash, last, nil
}

// changeList makes the block list under key hold want. An entry that stays
// keeps its own line and the comments above it.
func (t *text) changeList(key keyAt, want []string, name string) ([]byte, error) {
	first, indent := t.significant(key.line + 1)
	if first < 0 || indent < key.start {
		return nil, refused("the list of %s cannot be found in the file's text", name)
	}

	held, dash, last, err := t.entries(first, indent, name)
	if err != nil {
		return nil, err
	}

	if len(held) == 0 {
		return nil, refused("the list of %s cannot be found in the file's text", name)
	}

	broken := strings.HasSuffix(t.lines[last], "\n")

	var lines []string

	used := make([]bool, len(held))

	for _, w := range want {
		n := -1

		for i, h := range held {
			if !used[i] && h.value == w {
				n = i

				break
			}
		}

		if n >= 0 {
			used[n] = true

			line := held[n].line
			if !strings.HasSuffix(line, "\n") {
				line += t.eol
			}

			lines = append(append(lines, held[n].above...), line)

			continue
		}

		value, err := written(w, held[0].quote, false, name)
		if err != nil {
			return nil, err
		}

		lines = append(lines, dash+value+t.eol)
	}

	if !broken && len(lines) > 0 {
		lines[len(lines)-1] = strings.TrimRight(lines[len(lines)-1], "\r\n")
	}

	t.lines = slices.Replace(t.lines, first, last+1, lines...)

	if len(want) == 0 {
		body, end := t.cut(key.line)
		if end == "" {
			end = t.eol
		}

		t.lines[key.line] = body[:key.colon+1] + " []" + body[key.colon+1:] + end
	}

	return t.bytes(), nil
}
