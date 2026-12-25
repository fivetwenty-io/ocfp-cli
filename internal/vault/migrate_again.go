package vault

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/output"
)

// ErrMgmtVaultDiffers is returned when a bloc has no record of a migration
// and its management vault holds other values than its inception vault.
var ErrMgmtVaultDiffers = errors.New("the management vault holds other values than the inception vault")

// differNames is how many of the keys that differ an error names. The whole
// list goes to the operator on stderr.
const differNames = 20

// The statuses of the structured output of a second migration.
const (
	statusCopied  = "copied"
	statusPresent = "ok"
	statusKept    = "kept"
)

// recorded reports whether a migration of the manager's bloc is recorded,
// which makes the management vault the owner of the bloc's secrets. A record
// that cannot be read stops the migration, since a first migration would
// write the inception vault's values over newer ones.
func (m *Manager) recorded() (bool, error) {
	if m.blocName == "" {
		return false, nil
	}

	return ReadBlocVaultMigrated(m.blocName)
}

// migrateStepCompare stops a migration that has no record of an earlier one
// when the management vault already holds other values than the inception
// vault. Such a value may be the newer one, as in a bloc that was migrated
// before ocfp kept the record, so no key is copied until the two vaults
// agree on it. A dry run makes the same compare, and names the keys that
// differ when a migration is recorded too.
func (m *Manager) migrateStepCompare(opts *MigrateOptions, inceptionName, productionName string) error {
	recorded, err := m.recorded()
	if err != nil {
		return err
	}

	if recorded && !opts.DryRun {
		return nil
	}

	r, err := m.compareTargets(inceptionName, productionName)

	switch {
	case err != nil && opts.DryRun:
		m.tell(fmt.Sprintf("[DRY RUN] The two vaults could not be compared, so a real run may stop: %v", err))

		return nil
	case err != nil:
		return fmt.Errorf("compare the vaults: %w", err)
	case len(r.Differing) == 0:
		return nil
	case recorded:
		m.tell(fmt.Sprintf("\n[DRY RUN] The management vault holds another value for these %d keys, and a real run would keep it:\n  %s",
			len(r.Differing), strings.Join(r.Differing, "\n  ")))

		return nil
	}

	m.tell(fmt.Sprintf(`
Nothing was copied. The management vault holds another value than the inception
vault for these %d keys:
  %s
This bloc has no record of an earlier migration, so ocfp cannot tell which value
is the newer one. Decide which value each key should have, set it in both vaults,
and run the command again.`, len(r.Differing), strings.Join(r.Differing, "\n  ")))

	return fmt.Errorf("%w for %d keys: %s", ErrMgmtVaultDiffers, len(r.Differing), NameList(r.Differing, differNames))
}

// compareTargets compares every key of the inception vault with the
// management vault, but for that vault's own plain unseal shares. It writes
// to neither.
func (m *Manager) compareTargets(inceptionName, productionName string) (Comparison, error) {
	inceptionClient, err := m.createClientForTarget(inceptionName)
	if err != nil {
		return Comparison{}, fmt.Errorf("failed to create inception client: %w", err)
	}

	defer func() { _ = inceptionClient.Close() }()

	productionClient, err := m.createClientForTarget(productionName)
	if err != nil {
		return Comparison{}, fmt.Errorf("failed to create production client: %w", err)
	}

	defer func() { _ = productionClient.Close() }()

	src := WithoutPlainShares(NewSafe(inceptionClient), m.mgmtSecretsBase())

	return CompareTrees(context.Background(), src, NewSafe(productionClient), recordOnlyRoot, nil)
}

// migrateStepCopy copies the inception vault's secrets into the management
// vault, and returns how many keys it handled. Once a migration is recorded
// the management vault owns the secrets, so a later run writes only the
// keys that vault lacks.
func (m *Manager) migrateStepCopy(opts *MigrateOptions, inceptionName, productionName, snapshotPath string) (int, error) {
	recorded, err := m.recorded()
	if err != nil {
		return 0, err
	}

	if opts.DryRun || !recorded {
		return m.migrateStepStreamingMigration(opts.DryRun, inceptionName, productionName, snapshotPath, opts.OutputMode)
	}

	count, err := m.copyMissingKeys(inceptionName, productionName, opts.OutputMode)
	if err != nil {
		return 0, copyStopped(err, snapshotPath)
	}

	if count == 0 {
		return 0, fmt.Errorf("CRITICAL: %w (snapshot saved at: %s)", ErrZeroKeysMigrated, snapshotPath)
	}

	return count, nil
}

// copyMissingKeys copies each key of the inception vault that the
// management vault lacks. A key that both hold with different values was
// changed since the migration, so the management vault's value stays and the
// key is named, never either value. A path that cannot be read or written
// stops the copy.
func (m *Manager) copyMissingKeys(inceptionName, productionName string, mode output.Mode) (int, error) {
	inceptionClient, err := m.createClientForTarget(inceptionName)
	if err != nil {
		return 0, fmt.Errorf("failed to create inception client: %w", err)
	}

	defer func() { _ = inceptionClient.Close() }()

	productionClient, err := m.createClientForTarget(productionName)
	if err != nil {
		return 0, fmt.Errorf("failed to create production client: %w", err)
	}

	defer func() { _ = productionClient.Close() }()

	src, dst := WithoutPlainShares(NewSafe(inceptionClient), m.mgmtSecretsBase()), NewSafe(productionClient)
	writer := NewStructuredOutputWriter(mode)
	copied, present := 0, 0

	var kept []string

	err = WalkKeys(context.Background(), src, recordOnlyRoot, func(path string, data map[string]any) error {
		for _, key := range slices.Sorted(maps.Keys(data)) {
			outcome, err := CopyKey(src, dst, path, key, false)
			if err != nil {
				return err
			}

			status := statusPresent

			switch outcome {
			case CopyWritten:
				status = statusCopied
				copied++
			case CopyConflict:
				status = statusKept

				kept = append(kept, path+":"+key)
			case CopySame, CopyUpdated:
				present++
			}

			//nolint:exhaustruct // the checksums and the tree position belong to a first migration
			err = writer.WriteValidation(ValidationEntry{Path: path, Key: key, FullPath: path + ":" + key, Status: status})
			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	m.tell(fmt.Sprintf(`
These secrets were migrated before, so only what the management vault lacked was
copied. Keys copied: %d. Keys it already held with the same value: %d.`, copied, present))

	if len(kept) > 0 {
		m.tell(fmt.Sprintf("Keys it holds with another value, which was kept: %d.\n  %s",
			len(kept), strings.Join(kept, "\n  ")))
	}

	return copied + present + len(kept), nil
}
