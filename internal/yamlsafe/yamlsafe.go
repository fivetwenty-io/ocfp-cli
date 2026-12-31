// Package yamlsafe reads and writes YAML so that no error it returns carries
// text from the document. The parser underneath quotes the lines around a
// fault, and its bare messages repeat names and values, and the files ocfp
// reads can hold secrets. An error from here says where the fault is, as a
// line and a column, and which kind it is. The caller adds the file's name.
//
// Every use of the parser goes through this package.
package yamlsafe

import (
	"errors"
	"fmt"
	"io"
	"strings"

	goyaml "github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	goparser "github.com/goccy/go-yaml/parser"
)

// Kind is what is wrong with a document.
type Kind int

// The kinds of fault.
const (
	KindInvalid Kind = iota
	KindSyntax
	KindType
	KindOverflow
	KindDuplicateKey
	KindUnknownField
	KindUnknownAlias
	KindEncode
)

// String names the kind without anything from the document.
func (k Kind) String() string {
	switch k {
	case KindSyntax:
		return "syntax error"
	case KindType:
		return "wrong type"
	case KindOverflow:
		return "number out of range"
	case KindDuplicateKey:
		return "duplicate key"
	case KindUnknownField:
		return "unknown field"
	case KindUnknownAlias:
		return "unknown alias"
	case KindEncode:
		return "a value that cannot be written as YAML"
	case KindInvalid:
		return "YAML that cannot be read"
	default:
		return "YAML that cannot be read"
	}
}

// Error is a fault in a document. It holds only positions, the kind, and
// names that come from our own types, and it wraps nothing.
type Error struct {
	Kind Kind
	// Line and Column count from 1, and are 0 when the parser gave none.
	Line, Column int
	// Field is the Go struct field of ours that could not be filled.
	Field string
	// Want is the Go type that was wanted.
	Want string
	// Block names the part of the document that Line and Column count from,
	// and is empty when they count from its start.
	Block string
}

// Error describes the fault.
func (e *Error) Error() string {
	var b strings.Builder

	if e.Block != "" {
		b.WriteString(e.Block + ": ")
	}

	if e.Line > 0 {
		fmt.Fprintf(&b, "line %d, column %d", e.Line, e.Column)

		if e.Block != "" {
			b.WriteString(" of that block")
		}

		b.WriteString(": ")
	}

	b.WriteString(e.Kind.String())

	if e.Field != "" {
		b.WriteString(" for " + e.Field)
	}

	if e.Want != "" {
		b.WriteString(", want " + e.Want)
	}

	return b.String()
}

// constant is a string that only a constant can be passed as from outside
// this package.
type constant string

// SentinelError is an error of ours with a fixed text, which an UnmarshalYAML
// method can return and have shown as it is.
type SentinelError struct {
	text  string
	block string
	root  *SentinelError
}

// NewSentinel makes a sentinel from a constant text.
func NewSentinel(text constant) *SentinelError {
	return &SentinelError{text: string(text), block: "", root: nil}
}

// Error is the fixed text, after the block when there is one.
func (s *SentinelError) Error() string {
	if s.block != "" {
		return s.block + ": " + s.text
	}

	return s.text
}

// Is matches the sentinel that this one was placed in a block from.
func (s *SentinelError) Is(target error) bool { return s.root != nil && target == error(s.root) }

// In places err, met while reading block, in that block. A sentinel of ours
// keeps its text, a fault in the block keeps its position there, and any
// other error is replaced, since its text may repeat the document. A block
// that is already named is the nearer one, so it stays.
func In(block constant, err error) error {
	if err == nil {
		return nil
	}

	var sentinel *SentinelError
	if errors.As(err, &sentinel) {
		if sentinel.block != "" {
			return sentinel
		}

		return &SentinelError{text: sentinel.text, block: string(block), root: sentinel}
	}

	placed := Error{Kind: KindInvalid, Line: 0, Column: 0, Field: "", Want: "", Block: ""}

	var fault *Error
	if errors.As(clean(err), &fault) {
		placed = *fault
	}

	// The line counts from the start of the nearer block.
	if placed.Block == "" {
		placed.Block = string(block)
	}

	return &placed
}

// clean is err with nothing from the document in it.
func clean(err error) error {
	if err == nil {
		return nil
	}

	// The end of a stream is how a decoder says it has no more documents.
	if errors.Is(err, io.EOF) {
		return io.EOF
	}

	var sentinel *SentinelError
	if errors.As(err, &sentinel) {
		return sentinel
	}

	var own *Error
	if errors.As(err, &own) {
		return own
	}

	fault := &Error{Kind: KindInvalid, Line: 0, Column: 0, Field: "", Want: "", Block: ""}

	var parsed goyaml.Error
	if !errors.As(err, &parsed) {
		// The one fault the parser reports as a plain error.
		if strings.HasPrefix(err.Error(), "cannot find anchor by alias name") {
			fault.Kind = KindUnknownAlias
		}

		return fault
	}

	if tok := parsed.GetToken(); tok != nil && tok.Position != nil {
		fault.Line, fault.Column = tok.Position.Line, tok.Position.Column
	}

	describe(fault, parsed)

	return fault
}

// describe sets the kind of a parsed fault, and the names of ours that go
// with it.
func describe(fault *Error, parsed goyaml.Error) {
	switch e := parsed.(type) { //nolint:errorlint // the parser error that errors.As found
	case *goyaml.TypeError:
		fault.Kind = KindType

		if e.StructFieldName != nil {
			fault.Field = *e.StructFieldName
		}

		if e.DstType != nil {
			fault.Want = e.DstType.String()
		}
	case *goyaml.UnexpectedNodeTypeError:
		fault.Kind = KindType
		fault.Want = e.Expected.String()
	case *goyaml.OverflowError:
		fault.Kind = KindOverflow

		if e.DstType != nil {
			fault.Want = e.DstType.String()
		}
	case *goyaml.DuplicateKeyError:
		fault.Kind = KindDuplicateKey
	case *goyaml.UnknownFieldError:
		fault.Kind = KindUnknownField
	case *goyaml.SyntaxError:
		fault.Kind = syntaxKind(e.Message)
	}
}

// syntaxKind tells apart the faults that the parser reports as syntax errors.
// Only the kind leaves here, never the message.
func syntaxKind(message string) Kind {
	switch {
	case strings.HasPrefix(message, "could not find alias"):
		return KindUnknownAlias
	case strings.HasPrefix(message, "mapping key ") && strings.Contains(message, " already defined at "):
		return KindDuplicateKey
	default:
		return KindSyntax
	}
}

// encoded is err from writing a document, with nothing from the values in it.
func encoded(err error) error {
	if err == nil {
		return nil
	}

	return &Error{Kind: KindEncode, Line: 0, Column: 0, Field: "", Want: "", Block: ""}
}

// The types that callers pass through to the parser.
type (
	// MapSlice is a mapping that keeps the order of its keys.
	MapSlice = goyaml.MapSlice
	// MapItem is one key of a MapSlice and its value.
	MapItem = goyaml.MapItem
	// EncodeOption changes how a document is written.
	EncodeOption = goyaml.EncodeOption
	// DecodeOption changes how a document is read.
	DecodeOption = goyaml.DecodeOption

	// File is a parsed stream of documents.
	File = ast.File
	// Node is one node of a parsed document.
	Node = ast.Node
	// MappingNode is a mapping.
	MappingNode = ast.MappingNode
	// MappingValueNode is one key of a mapping and its value.
	MappingValueNode = ast.MappingValueNode
	// MapKeyNode is a key of a mapping.
	MapKeyNode = ast.MapKeyNode
	// SequenceNode is a list.
	SequenceNode = ast.SequenceNode
	// LiteralNode is a block scalar.
	LiteralNode = ast.LiteralNode
	// AnchorNode is a node with an anchor.
	AnchorNode = ast.AnchorNode
	// AliasNode is a reference to an anchor.
	AliasNode = ast.AliasNode
	// TagNode is a node with a tag.
	TagNode = ast.TagNode
)

// The node types that callers tell apart.
const (
	NullType     = ast.NullType
	SequenceType = ast.SequenceType
)

// ParseComments keeps the comments of a parsed file.
const ParseComments = goparser.ParseComments

// Indent sets the number of spaces of each level.
func Indent(spaces int) EncodeOption { return goyaml.Indent(spaces) }

// IndentSequence indents the entries of a list under their key.
func IndentSequence(indent bool) EncodeOption { return goyaml.IndentSequence(indent) }

// UseOrderedMap reads each mapping as a MapSlice.
func UseOrderedMap() DecodeOption { return goyaml.UseOrderedMap() }

// Unmarshal reads the document data into v.
func Unmarshal(data []byte, v any) error { return clean(goyaml.Unmarshal(data, v)) }

// Marshal writes v as a document.
func Marshal(v any) ([]byte, error) {
	out, err := goyaml.Marshal(v)

	return out, encoded(err)
}

// MarshalWithOptions writes v as a document in the form that opts ask for.
func MarshalWithOptions(v any, opts ...EncodeOption) ([]byte, error) {
	out, err := goyaml.MarshalWithOptions(v, opts...)

	return out, encoded(err)
}

// ValueToNode is v as a node of a parsed file.
func ValueToNode(v any) (ast.Node, error) {
	node, err := goyaml.ValueToNode(v)

	return node, encoded(err)
}

// ParseBytes parses the document data into its nodes.
func ParseBytes(data []byte, mode goparser.Mode) (*ast.File, error) {
	file, err := goparser.ParseBytes(data, mode)

	return file, clean(err)
}

// watched is a reader that keeps the error it gave, so that a failure to
// read reaches the caller as it is.
type watched struct {
	r   io.Reader
	err error
}

// Read reads from the watched reader.
func (w *watched) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		w.err = err
	}

	return n, err //nolint:wrapcheck // the reader's own error
}

// Decoder reads the documents of a stream one at a time.
type Decoder struct {
	source *watched
	dec    *goyaml.Decoder
}

// NewDecoder makes a decoder of the documents that r holds.
func NewDecoder(r io.Reader, opts ...DecodeOption) *Decoder {
	source := &watched{r: r, err: nil}

	return &Decoder{source: source, dec: goyaml.NewDecoder(source, opts...)}
}

// Decode reads the next document into v. It returns io.EOF when there is
// none left.
func (d *Decoder) Decode(v any) error {
	err := d.dec.Decode(v)
	if err != nil && d.source.err != nil {
		return d.source.err
	}

	return clean(err)
}

// watchedSink is a writer that keeps the error it gave, so that a failure
// to write reaches the caller as it is.
type watchedSink struct {
	w   io.Writer
	err error
}

// Write writes to the watched writer.
func (w *watchedSink) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if err != nil {
		w.err = err
	}

	return n, err //nolint:wrapcheck // the writer's own error
}

// Encoder writes documents to a stream.
type Encoder struct {
	sink *watchedSink
	enc  *goyaml.Encoder
}

// NewEncoder makes an encoder that writes to w.
func NewEncoder(w io.Writer) *Encoder {
	sink := &watchedSink{w: w, err: nil}

	return &Encoder{sink: sink, enc: goyaml.NewEncoder(sink)}
}

// Encode writes v as the next document. The library drops a failure to
// write, so it is taken from the writer here.
func (e *Encoder) Encode(v any) error {
	err := e.enc.Encode(v)
	if e.sink.err != nil {
		return e.sink.err
	}

	return encoded(err)
}

// Path addresses a node of a parsed file.
type Path struct{ path *goyaml.Path }

// PathString makes a path from its text form, such as "$.blocs.dev".
func PathString(s string) (*Path, error) {
	path, err := goyaml.PathString(s)
	if err != nil {
		return nil, clean(err)
	}

	return &Path{path: path}, nil
}

// FilterFile is the node of file that the path addresses.
func (p *Path) FilterFile(file *ast.File) (ast.Node, error) {
	node, err := p.path.FilterFile(file)

	return node, clean(err)
}
