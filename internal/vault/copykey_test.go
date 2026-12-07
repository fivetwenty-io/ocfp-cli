package vault

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
)

// memKV is a vault in memory, whose paths each hold a map of keys. A path
// in listErr fails to list, and one in readErr fails to read. It counts the
// writes made to it.
type memKV struct {
	data    map[string]map[string]any
	listErr map[string]bool
	readErr map[string]bool
	sets    []string

	// drop, when set, makes a write keep a value other than the one given.
	drop bool
}

func newMemKV(paths map[string]map[string]any) *memKV {
	return &memKV{data: paths, listErr: map[string]bool{}, readErr: map[string]bool{}}
}

func (m *memKV) GetAll(p string) (map[string]any, error) {
	if m.readErr[p] {
		return nil, errors.New("permission denied")
	}

	d, ok := m.data[p]
	if !ok {
		return nil, ErrNoSecretFoundAtPath(p)
	}

	out := make(map[string]any, len(d))
	for k, v := range d {
		out[k] = v
	}

	return out, nil
}

func (m *memKV) List(p string) ([]string, error) {
	if m.listErr[p] {
		return nil, errors.New("permission denied")
	}

	seen := map[string]bool{}

	for k := range m.data {
		rest, ok := strings.CutPrefix(k, p+"/")
		if !ok {
			continue
		}

		head, tail, deeper := strings.Cut(rest, "/")
		if deeper && tail != "" {
			head += "/"
		}

		seen[head] = true
	}

	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}

	sort.Strings(out)

	return out, nil
}

func (m *memKV) Set(p, key string, value any) error {
	m.sets = append(m.sets, p+":"+key)

	if m.data[p] == nil {
		m.data[p] = map[string]any{}
	}

	if m.drop {
		value = "something else"
	}

	m.data[p][key] = value

	return nil
}

func TestCopyKeyWritesAMissingKeyAndKeepsTheOthers(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v1", "j": "w"}})
	dst := newMemKV(map[string]map[string]any{"secret/a": {"other": "x"}})

	got, err := CopyKey(src, dst, "secret/a", "k", false)
	if err != nil || got != CopyWritten {
		t.Fatalf("CopyKey = %v, %v", got, err)
	}

	if dst.data["secret/a"]["k"] != "v1" || dst.data["secret/a"]["other"] != "x" {
		t.Errorf("dst holds %v", dst.data["secret/a"])
	}

	if len(src.sets) != 0 {
		t.Errorf("the source was written: %v", src.sets)
	}
}

func TestCopyKeyWritesAPathTheDestinationLacks(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v1"}})
	dst := newMemKV(map[string]map[string]any{})

	got, err := CopyKey(src, dst, "secret/a", "k", false)
	if err != nil || got != CopyWritten {
		t.Fatalf("CopyKey = %v, %v", got, err)
	}
}

func TestCopyKeyLeavesAnEqualKeyUnwritten(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": map[string]any{"x": 1}}})
	dst := newMemKV(map[string]map[string]any{"secret/a": {"k": map[string]any{"x": 1}}})

	got, err := CopyKey(src, dst, "secret/a", "k", true)
	if err != nil || got != CopySame {
		t.Fatalf("CopyKey = %v, %v", got, err)
	}

	if len(dst.sets) != 0 {
		t.Errorf("an equal key was written: %v", dst.sets)
	}
}

func TestCopyKeyOverwritesADifferentKeyOnlyWhenAllowed(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "new"}})
	dst := newMemKV(map[string]map[string]any{"secret/a": {"k": "old"}})

	got, err := CopyKey(src, dst, "secret/a", "k", false)
	if err != nil || got != CopyConflict || dst.data["secret/a"]["k"] != "old" || len(dst.sets) != 0 {
		t.Fatalf("without overwrite, CopyKey = %v, %v, and dst holds %v", got, err, dst.data["secret/a"])
	}

	got, err = CopyKey(src, dst, "secret/a", "k", true)
	if err != nil || got != CopyUpdated || dst.data["secret/a"]["k"] != "new" {
		t.Fatalf("with overwrite, CopyKey = %v, %v, and dst holds %v", got, err, dst.data["secret/a"])
	}
}

func TestCopyKeyFailsAWriteThatDoesNotReadBack(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v1"}})
	dst := newMemKV(map[string]map[string]any{})
	dst.drop = true

	_, err := CopyKey(src, dst, "secret/a", "k", false)
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("CopyKey = %v", err)
	}

	if strings.Contains(err.Error(), "v1") || strings.Contains(err.Error(), "something else") {
		t.Errorf("the error names a value: %v", err)
	}
}

func TestCopyKeyFailsAnUnreadableDestination(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v1"}})
	dst := newMemKV(map[string]map[string]any{})
	dst.readErr["secret/a"] = true

	_, err := CopyKey(src, dst, "secret/a", "k", true)
	if err == nil || len(dst.sets) != 0 {
		t.Fatalf("CopyKey = %v with writes %v", err, dst.sets)
	}
}

func TestCopyKeyFailsAKeyTheSourceLacks(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v1"}})
	dst := newMemKV(map[string]map[string]any{})

	_, err := CopyKey(src, dst, "secret/a", "gone", true)
	if !errors.Is(err, ErrKeyMissingFromSource) {
		t.Fatalf("CopyKey = %v", err)
	}
}

func TestSameValueComparesStringsBytesAndJSON(t *testing.T) {
	t.Parallel()

	cases := []struct {
		a, b any
		same bool
	}{
		{"x", "x", true},
		{"x", []byte("x"), true},
		{"x", "y", false},
		{map[string]any{"a": 1, "b": 2}, map[string]any{"b": 2, "a": 1}, true},
		{[]any{"a"}, []any{"b"}, false},
		{nil, "", false},
		{make(chan int), make(chan int), false},
	}

	for i, c := range cases {
		if got := SameValue(c.a, c.b); got != c.same {
			t.Errorf("case %d: SameValue = %v", i, got)
		}
	}
}

func TestKeyedDigestDependsOnTheKeyAndTheValue(t *testing.T) {
	t.Parallel()

	a, err := KeyedDigest([]byte("k1"), "v")
	must(t, err)

	b, err := KeyedDigest([]byte("k1"), []byte("v"))
	must(t, err)

	c, err := KeyedDigest([]byte("k2"), "v")
	must(t, err)

	d, err := KeyedDigest([]byte("k1"), "w")
	must(t, err)

	if string(a) != string(b) || string(a) == string(c) || string(a) == string(d) || len(a) != 32 {
		t.Errorf("digests: %x %x %x %x", a, b, c, d)
	}

	_, err = KeyedDigest([]byte("k"), make(chan int))
	if err == nil {
		t.Error("a value that cannot be encoded has a digest")
	}
}

func must(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func TestWalkKeysVisitsEveryPathWithKeysInOrder(t *testing.T) {
	t.Parallel()

	kv := newMemKV(map[string]map[string]any{
		"secret/b":       {"k": "1"},
		"secret/a":       {"k": "2"},
		"secret/a/deep":  {"x": "3"},
		"secret/c/d/e":   {"y": "4"},
		"secret/deleted": {"data": nil, "metadata": map[string]any{"version": 2}},
		"other/z":        {"no": "5"},
	})

	var got []string

	err := WalkKeys(t.Context(), kv, "/secret/", func(p string, data map[string]any) error {
		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}

		sort.Strings(keys)
		got = append(got, p+":"+strings.Join(keys, ","))

		return nil
	})
	must(t, err)

	want := []string{"secret/a:k", "secret/a/deep:x", "secret/b:k", "secret/c/d/e:y"}
	if !slices.Equal(got, want) {
		t.Errorf("walked %v, want %v", got, want)
	}
}

func TestWalkKeysFailsAPathItCannotListOrRead(t *testing.T) {
	t.Parallel()

	for _, broken := range []string{"list", "read"} {
		kv := newMemKV(map[string]map[string]any{"secret/a/b": {"k": "1"}, "secret/c": {"k": "2"}})
		if broken == "list" {
			kv.listErr["secret/a"] = true
		} else {
			kv.readErr["secret/c"] = true
		}

		err := WalkKeys(t.Context(), kv, "secret", func(string, map[string]any) error { return nil })
		if err == nil {
			t.Errorf("a path it cannot %s passed", broken)
		}
	}
}

func TestWalkKeysStopsWhenFnFailsOrTheContextEnds(t *testing.T) {
	t.Parallel()

	kv := newMemKV(map[string]map[string]any{"secret/a": {"k": "1"}, "secret/b": {"k": "2"}})
	stop := errors.New("stop")
	n := 0

	err := WalkKeys(t.Context(), kv, "secret", func(string, map[string]any) error {
		n++

		return stop
	})
	if !errors.Is(err, stop) || n != 1 {
		t.Errorf("WalkKeys = %v after %d calls", err, n)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = WalkKeys(ctx, kv, "secret", func(string, map[string]any) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("WalkKeys after a cancel = %v", err)
	}
}

func ExampleCopyKey() {
	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}})
	dst := newMemKV(map[string]map[string]any{})

	first, _ := CopyKey(src, dst, "secret/a", "k", false)
	again, _ := CopyKey(src, dst, "secret/a", "k", false)

	fmt.Println(first == CopyWritten, again == CopySame)
	// Output: true true
}
