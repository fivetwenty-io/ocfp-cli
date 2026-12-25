package jobexec

import (
	"regexp"
	"strings"
	"testing"
)

// longOutput is a line as long as the job keeps, of words that genesis and
// the tools it runs write.
var longOutput = strings.Repeat("checking the secrets of this environment: valid ", maxGenesisLine/48)

// Go's regexps read about 100 ms of a line this long, and far longer with
// the race detector, which outlasts the time a job has to drain genesis's
// output. So ordinary text must run none of them.
func TestSecretMaskSearchesNothingInOrdinaryText(t *testing.T) {
	t.Parallel()

	if got := secretSearches(longOutput); len(got) != 0 {
		t.Errorf("ordinary text is searched for %d markers, want none", len(got))
	}
}

// A rule runs only on text that holds its word, and then skips to each
// place its first word stands.
func TestSecretMaskRulesAreCheapToRuleOut(t *testing.T) {
	t.Parallel()

	for _, r := range secretRules {
		if prefix, _ := r.marker.LiteralPrefix(); len(prefix) < 3 {
			t.Errorf("%s: literal prefix %q, want a word", r.marker, prefix)
		}

		if !strings.Contains(r.marker.String(), r.word) {
			t.Errorf("%s does not hold its word %q", r.marker, r.word)
		}
	}
}

func TestSecretTailReadsOnlyTheEndOfALine(t *testing.T) {
	t.Parallel()

	if _, read := secretTail(longOutput); read > 2*secretTailMax {
		t.Errorf("read %d bytes of a %d byte line, want at most %d", read, len(longOutput), 2*secretTailMax)
	}
}

func TestSecretTailRunsSpacesTogether(t *testing.T) {
	t.Parallel()

	spaces := regexp.MustCompile(`\s+`)

	for _, text := range []string{
		"", " ", "a", "  a  b  ", "a\n\tb\r\nc\f",
		strings.Repeat("ab \n ", 500),
		strings.Repeat("a", secretTailMax) + "  b",
		"b" + strings.Repeat(" ", 3*secretTailMax),
		"b  " + strings.Repeat("a", secretTailMax-1),
		"naïve " + strings.Repeat("é", secretTailMax),
	} {
		want := spaces.ReplaceAllString(text, " ")
		want = want[max(len(want)-secretTailMax, 0):]

		if got, _ := secretTail(text); got != want {
			t.Errorf("secretTail(%.40q) = %.40q (%d bytes), want %.40q (%d bytes)", text, got, len(got), want, len(want))
		}
	}
}

// A color code that two writes split, in the part of a line that the job
// drops, does not hide a marker.
func TestSecretMaskDroppedJoinsASplitEscape(t *testing.T) {
	t.Parallel()

	var m secretMask

	m.dropped([]byte("found \x1b[3"))
	m.dropped([]byte("3minvalid characters in planted"))

	if !m.held {
		t.Error("the marker was missed")
	}
}

func BenchmarkSecretMaskLine(b *testing.B) {
	b.SetBytes(int64(len(longOutput)))

	for range b.N {
		var m secretMask

		_, _ = m.line(longOutput)
	}
}

func BenchmarkSecretMaskDropped(b *testing.B) {
	p := []byte(longOutput)
	b.SetBytes(int64(len(p)))

	for range b.N {
		var m secretMask

		m.dropped(p)
	}
}
