package yamlsafe

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	goyaml "github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// madeUp are the made-up secrets the documents here hold. None is a real one.
var madeUp = []string{"MADEUPBEFORE", "MADEUPON", "MADEUPAFTER", "918273645"} //nolint:gochecknoglobals // test data

type fields struct {
	Before string `yaml:"before"`
	Flag   *bool  `yaml:"flag"`
	Small  int8   `yaml:"small"`
	After  string `yaml:"after"`
}

// chain is err and every error that Unwrap reaches from it.
func chain(err error) []error {
	if err == nil {
		return nil
	}

	all := []error{err}

	switch e := err.(type) { //nolint:errorlint // walking the chain itself
	case interface{ Unwrap() error }:
		all = append(all, chain(e.Unwrap())...)
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			all = append(all, chain(inner)...)
		}
	}

	return all
}

// assertNoSecret checks every way of printing err and what it wraps.
func assertNoSecret(t *testing.T, err error) {
	t.Helper()

	for _, e := range chain(err) {
		for _, text := range []string{e.Error(), fmt.Sprintf("%v", e), fmt.Sprintf("%+v", e), fmt.Sprintf("%#v", e)} {
			for _, secret := range madeUp {
				assert.NotContains(t, text, secret)
			}
		}

		var parsed goyaml.Error
		assert.False(t, errors.As(e, &parsed), "the parser's own error is reachable")
	}
}

// faulty is a document whose second line holds the fault, with a made-up
// secret before it, on it, and after it.
func faulty(line string) string {
	return "before: MADEUPBEFORE\n" + line + "\nafter: MADEUPAFTER\n"
}

func TestFaultsNeverCarryTheDocument(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		doc  string
		kind Kind
	}{
		{"wrong type", faulty(`flag: "MADEUPON"`), KindType},
		{"syntax fault", faulty(`flag: "MADEUPON`), KindSyntax},
		{"duplicate key", faulty("before: MADEUPON"), KindDuplicateKey},
		{"overflow", faulty("small: 918273645"), KindOverflow},
		{"unknown alias", faulty("flag: *MADEUPON"), KindUnknownAlias},
		{"block header", faulty("flag: |MADEUPON"), KindSyntax},
		{"YAML version", "# MADEUPBEFORE\n%YAML MADEUPON\n---\nafter: MADEUPAFTER\n", KindSyntax},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var v fields

			unmarshalErr := Unmarshal([]byte(tc.doc), &v)
			decodeErr := NewDecoder(strings.NewReader(tc.doc)).Decode(&v)

			for _, err := range []error{unmarshalErr, decodeErr} {
				require.Error(t, err)
				assertNoSecret(t, err)
				assertNoSecret(t, fmt.Errorf("parse config.yml: %w", err))

				var fault *Error
				require.ErrorAs(t, err, &fault)
				assert.Equal(t, tc.kind, fault.Kind, err.Error())
				assert.Equal(t, 2, fault.Line, err.Error())
				assert.Positive(t, fault.Column, err.Error())
				assert.Contains(t, err.Error(), "line 2, column ")
				assert.Contains(t, err.Error(), tc.kind.String())
			}
		})
	}
}

func TestParseBytesNeverCarriesTheDocument(t *testing.T) {
	t.Parallel()

	for _, doc := range []string{faulty(`flag: "MADEUPON`), faulty("before: MADEUPON"), faulty("flag: |MADEUPON")} {
		_, err := ParseBytes([]byte(doc), ParseComments)
		require.Error(t, err)
		assertNoSecret(t, err)
		assert.Contains(t, err.Error(), "line 2, column ")
	}
}

func TestUnknownFieldAndPlainAliasErrorAreNotNamed(t *testing.T) {
	t.Parallel()

	var v fields

	err := clean(goyaml.UnmarshalWithOptions([]byte(faulty("MADEUPON: 1")), &v, goyaml.DisallowUnknownField()))

	var fault *Error
	require.ErrorAs(t, err, &fault)
	assert.Equal(t, KindUnknownField, fault.Kind)
	assert.Equal(t, 2, fault.Line)
	assertNoSecret(t, err)

	err = clean(errors.New("cannot find anchor by alias name MADEUPON"))
	require.ErrorAs(t, err, &fault)
	assert.Equal(t, KindUnknownAlias, fault.Kind)
	assertNoSecret(t, err)

	err = clean(errors.New("some new fault about MADEUPON"))
	require.ErrorAs(t, err, &fault)
	assert.Equal(t, KindInvalid, fault.Kind)
	assertNoSecret(t, err)
}

var errRemoved error = NewSentinel("the key is removed") //nolint:gochecknoglobals // a sentinel

// echoes has an UnmarshalYAML that repeats what it was given.
type echoes struct{}

func (*echoes) UnmarshalYAML(data []byte) error { return fmt.Errorf("cannot use %s", data) }

// refuses has an UnmarshalYAML that wraps a sentinel of ours in text that
// repeats what it was given.
type refuses struct{}

func (*refuses) UnmarshalYAML(data []byte) error { return fmt.Errorf("got %s: %w", data, errRemoved) }

// block has an UnmarshalYAML that reads its own part of the document.
type block struct{}

func (*block) UnmarshalYAML(data []byte) error {
	var v fields

	return In("inner", Unmarshal(data, &v))
}

// placed has an UnmarshalYAML that places a sentinel of ours.
type placed struct{}

func (*placed) UnmarshalYAML([]byte) error { return In("inner", errRemoved) }

func TestOurUnmarshalersNeverCarryTheDocument(t *testing.T) {
	t.Parallel()

	doc := []byte("before: MADEUPBEFORE\nit:\n  before: MADEUPBEFORE\n  flag: \"MADEUPON\"\n  after: MADEUPAFTER\nafter: MADEUPAFTER\n")

	t.Run("an error of any other text is replaced", func(t *testing.T) {
		t.Parallel()

		var v struct {
			It echoes `yaml:"it"`
		}

		err := Unmarshal(doc, &v)
		require.Error(t, err)
		assertNoSecret(t, err)
		assert.Equal(t, "YAML that cannot be read", err.Error())
	})

	t.Run("a sentinel keeps its text and loses its wrapper", func(t *testing.T) {
		t.Parallel()

		var v struct {
			It refuses `yaml:"it"`
		}

		err := Unmarshal(doc, &v)
		require.ErrorIs(t, err, errRemoved)
		assertNoSecret(t, err)
		assert.Equal(t, "the key is removed", err.Error())
	})

	t.Run("a sentinel in a block names the block", func(t *testing.T) {
		t.Parallel()

		var v struct {
			It placed `yaml:"it"`
		}

		err := Unmarshal(doc, &v)
		require.ErrorIs(t, err, errRemoved)
		assert.Equal(t, "inner: the key is removed", err.Error())
	})

	t.Run("a fault in a block names the block and the line there", func(t *testing.T) {
		t.Parallel()

		var v struct {
			It block `yaml:"it"`
		}

		err := Unmarshal(doc, &v)
		require.Error(t, err)
		assertNoSecret(t, err)
		assert.Contains(t, err.Error(), "inner: line 2, column ")
		assert.Contains(t, err.Error(), " of that block: wrong type")
	})

	t.Run("the nearer block stays named", func(t *testing.T) {
		t.Parallel()

		err := In("outer", In("inner", errRemoved))
		require.ErrorIs(t, err, errRemoved)
		assert.Equal(t, "inner: the key is removed", err.Error())

		err = In("outer", In("inner", Unmarshal([]byte(faulty(`flag: "MADEUPON"`)), &fields{})))
		assert.Contains(t, err.Error(), "inner: line 2, column ")
	})

	require.NoError(t, In("inner", nil))
}

func TestDecoderKeepsTheEndAndTheReadError(t *testing.T) {
	t.Parallel()

	var v fields

	dec := NewDecoder(strings.NewReader("flag: true\n"))
	require.NoError(t, dec.Decode(&v))
	assert.Equal(t, io.EOF, dec.Decode(&v)) //nolint:testifylint // callers may compare it directly

	broken := errors.New("the disk is gone")
	err := NewDecoder(iotest.ErrReader(broken)).Decode(&v)
	require.ErrorIs(t, err, broken)
}

func TestPathAndEncode(t *testing.T) {
	t.Parallel()

	file, err := ParseBytes([]byte("blocs:\n  dev:\n    name: dev\n"), ParseComments)
	require.NoError(t, err)

	path, err := PathString("$.blocs.dev.name")
	require.NoError(t, err)

	node, err := path.FilterFile(file)
	require.NoError(t, err)
	assert.Equal(t, "dev", node.String())

	out, err := MarshalWithOptions(MapSlice{{Key: "a", Value: []int{1}}}, Indent(2), IndentSequence(true))
	require.NoError(t, err)
	assert.Equal(t, "a:\n  - 1\n", string(out))

	_, err = Marshal(map[string]any{"MADEUPON": make(chan int)})
	require.Error(t, err)
	assertNoSecret(t, err)
}

// failingWriter refuses every write.
type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestEncoderKeepsTheWriteError(t *testing.T) {
	t.Parallel()

	var out strings.Builder
	require.NoError(t, NewEncoder(&out).Encode(map[string]int{"a": 1}))
	assert.Equal(t, "a: 1\n", out.String())

	full := errors.New("the disk is full")
	require.ErrorIs(t, NewEncoder(failingWriter{full}).Encode(map[string]int{"a": 1}), full)
}
