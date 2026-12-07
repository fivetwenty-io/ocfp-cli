package vault

import (
	"context"
	"errors"
	"fmt"
)

// recordOnlyRoot is the mount whose keys a record-only migration compares.
const recordOnlyRoot = "secret"

// recordOnlyNames is the most keys a refusal names.
const recordOnlyNames = 50

var (
	// ErrMigrationIncomplete says the mgmt vault lacks a key of the
	// inception vault or holds it with another value.
	ErrMigrationIncomplete = errors.New("the mgmt vault does not hold every secret of the inception vault")

	// ErrRecordNeedsBloc says a record-only migration was asked for with
	// no bloc, whose marker it would record.
	ErrRecordNeedsBloc = errors.New("a record-only migration needs a bloc")
)

// RecordOnly records that a bloc's secrets live in its mgmt vault without
// copying anything. It first compares every key under secret/ in the
// inception vault src with the mgmt vault dst, by keyed digest, and it
// refuses on any key that dst lacks or holds with another value, naming
// the keys and never a value. It also refuses an empty src, since an empty
// compare proves nothing. Only then does it call record with the bloc.
// A dry run compares and records nothing. It never writes to either vault.
func RecordOnly(ctx context.Context, src, dst KV, bloc string, dryRun bool, record func(string) error) (Comparison, error) {
	if bloc == "" {
		return Comparison{}, ErrRecordNeedsBloc
	}

	r, err := CompareTrees(ctx, src, dst, recordOnlyRoot, nil)
	if err != nil {
		return r, fmt.Errorf("compare the vaults: %w", err)
	}

	if !r.Clean() {
		return r, fmt.Errorf("%w: of its keys, %d match, %d are missing (%s), and %d differ (%s)", ErrMigrationIncomplete,
			r.Matched, len(r.Missing), NameList(r.Missing, recordOnlyNames), len(r.Differing), NameList(r.Differing, recordOnlyNames))
	}

	if r.Matched == 0 {
		return r, fmt.Errorf("%w: the inception vault holds no key under %s/", ErrZeroKeysMigrated, recordOnlyRoot)
	}

	if dryRun {
		return r, nil
	}

	err = record(bloc)
	if err != nil {
		return r, fmt.Errorf("all %d keys match, but the record failed: %w", r.Matched, err)
	}

	return r, nil
}
