package vault

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestCompareTreesSortsEveryKeyIntoMatchedMissingOrDiffering(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{
		"secret/a":   {"same": "v", "gone": "w", "other": "x"},
		"secret/b/c": {"k": map[string]any{"n": 1}},
		"secret/d":   {"k": "only here"},
	})
	dst := newMemKV(map[string]map[string]any{
		"secret/a":   {"same": "v", "other": "changed"},
		"secret/b/c": {"k": map[string]any{"n": 1}},
	})

	visits := 0

	got, err := CompareTrees(t.Context(), src, dst, "secret", func() error {
		visits++

		return nil
	})
	must(t, err)

	if got.Matched != 2 || !slices.Equal(got.Missing, []string{"secret/a:gone", "secret/d:k"}) ||
		!slices.Equal(got.Differing, []string{"secret/a:other"}) {
		t.Errorf("CompareTrees = %+v", got)
	}

	if got.Clean() || visits != 3 {
		t.Errorf("clean = %v after %d visits", got.Clean(), visits)
	}

	if len(src.sets) != 0 || len(dst.sets) != 0 {
		t.Errorf("a compare wrote: %v %v", src.sets, dst.sets)
	}
}

func TestCompareTreesIsCleanWhenTheDestinationHoldsEveryKey(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}})
	dst := newMemKV(map[string]map[string]any{"secret/a": {"k": []byte("v"), "extra": "e"}, "secret/z": {"k": "z"}})

	got, err := CompareTrees(t.Context(), src, dst, "secret", nil)
	must(t, err)

	if !got.Clean() || got.Matched != 1 {
		t.Errorf("CompareTrees = %+v", got)
	}
}

func TestCompareTreesNamesAPathTheDestinationCannotRead(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "hidden-value"}})
	dst := newMemKV(map[string]map[string]any{"secret/a": {"k": "hidden-value"}})
	dst.readErr["secret/a"] = true

	_, err := CompareTrees(t.Context(), src, dst, "secret", nil)

	var unread *DestinationReadError
	if !errors.As(err, &unread) || unread.Path != "secret/a" {
		t.Fatalf("CompareTrees = %v", err)
	}

	if strings.Contains(err.Error(), "hidden-value") {
		t.Errorf("the error names a value: %v", err)
	}
}

func TestCompareTreesStopsWhenEachFails(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}, "secret/b": {"k": "v"}})
	dst := newMemKV(map[string]map[string]any{})
	stop := errors.New("stop")

	_, err := CompareTrees(t.Context(), src, dst, "secret", func() error { return stop })
	if !errors.Is(err, stop) {
		t.Errorf("CompareTrees = %v", err)
	}
}

func TestSameDigestComparesValuesUnderAKey(t *testing.T) {
	t.Parallel()

	key := []byte("0123456789abcdef0123456789abcdef")

	if !SameDigest(key, "v", []byte("v")) || SameDigest(key, "v", "w") || SameDigest(key, make(chan int), "v") {
		t.Error("SameDigest compares wrongly")
	}
}

func TestNameListCapsTheNamesItShows(t *testing.T) {
	t.Parallel()

	if got := NameList(nil, 3); got != "none" {
		t.Errorf("NameList(nil) = %q", got)
	}

	if got := NameList([]string{"a", "b"}, 3); got != "a, b" {
		t.Errorf("NameList = %q", got)
	}

	if got := NameList([]string{"a", "b", "c", "d", "e"}, 3); got != "a, b, c, and 2 more" {
		t.Errorf("NameList = %q", got)
	}
}
