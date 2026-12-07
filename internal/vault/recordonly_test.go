package vault

import (
	"errors"
	"strings"
	"testing"
)

func TestRecordOnlyRecordsAfterAClean(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}, "secret/b": {"j": "w"}})
	dst := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}, "secret/b": {"j": "w"}})

	var recorded []string

	got, err := RecordOnly(t.Context(), src, dst, "lab", false, func(b string) error {
		recorded = append(recorded, b)

		return nil
	})
	must(t, err)

	if got.Matched != 2 || len(recorded) != 1 || recorded[0] != "lab" {
		t.Errorf("RecordOnly = %+v and recorded %v", got, recorded)
	}

	if len(src.sets) != 0 || len(dst.sets) != 0 {
		t.Errorf("RecordOnly wrote: %v %v", src.sets, dst.sets)
	}
}

func TestRecordOnlyRefusesAnyDifferenceAndRecordsNothing(t *testing.T) {
	t.Parallel()

	for name, dst := range map[string]map[string]map[string]any{
		"missing":   {"secret/a": {"k": "v"}},
		"differing": {"secret/a": {"k": "v"}, "secret/b": {"j": "secret-new"}},
	} {
		src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}, "secret/b": {"j": "secret-old"}})
		recorded := false

		_, err := RecordOnly(t.Context(), src, newMemKV(dst), "lab", false, func(string) error {
			recorded = true

			return nil
		})
		if !errors.Is(err, ErrMigrationIncomplete) || recorded {
			t.Errorf("%s: RecordOnly = %v, recorded %v", name, err, recorded)

			continue
		}

		if !strings.Contains(err.Error(), "secret/b:j") || strings.Contains(err.Error(), "secret-old") || strings.Contains(err.Error(), "secret-new") {
			t.Errorf("%s: the refusal does not name only the key: %v", name, err)
		}
	}
}

func TestRecordOnlyRefusesAnEmptySourceAnUnreadableVaultAndNoBloc(t *testing.T) {
	t.Parallel()

	never := func(string) error {
		t.Error("recorded")

		return nil
	}

	_, err := RecordOnly(t.Context(), newMemKV(map[string]map[string]any{}), newMemKV(map[string]map[string]any{}), "lab", false, never)
	if !errors.Is(err, ErrZeroKeysMigrated) {
		t.Errorf("an empty source: %v", err)
	}

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}})
	dst := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}})
	dst.readErr["secret/a"] = true

	_, err = RecordOnly(t.Context(), src, dst, "lab", false, never)

	var unread *DestinationReadError
	if !errors.As(err, &unread) {
		t.Errorf("an unreadable destination: %v", err)
	}

	_, err = RecordOnly(t.Context(), src, newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}}), "", false, never)
	if !errors.Is(err, ErrRecordNeedsBloc) {
		t.Errorf("no bloc: %v", err)
	}
}

func TestRecordOnlyDryRunComparesAndRecordsNothing(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}})
	dst := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}})

	got, err := RecordOnly(t.Context(), src, dst, "lab", true, func(string) error {
		t.Error("a dry run recorded")

		return nil
	})
	if err != nil || got.Matched != 1 {
		t.Errorf("RecordOnly = %+v, %v", got, err)
	}
}

func TestRecordOnlyFailsWhenTheRecordFails(t *testing.T) {
	t.Parallel()

	src := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}})
	dst := newMemKV(map[string]map[string]any{"secret/a": {"k": "v"}})
	broken := errors.New("disk full")

	_, err := RecordOnly(t.Context(), src, dst, "lab", false, func(string) error { return broken })
	if !errors.Is(err, broken) {
		t.Errorf("RecordOnly = %v", err)
	}
}
