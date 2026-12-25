package vault

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/output"
)

// migrateAgainNames is how many keys a second migration names when the
// management vault holds other values for them.
const migrateAgainNames = 20

// The statuses of the structured output of a second migration.
const (
	statusCopied  = "copied"
	statusPresent = "ok"
	statusKept    = "kept"
)

// migrateStepCopy copies the inception vault's secrets into the management
// vault, and returns how many keys it handled. Once a migration is recorded
// the management vault owns the secrets, so a later run writes only the
// keys that vault lacks.
func (m *Manager) migrateStepCopy(opts *MigrateOptions, inceptionName, productionName, snapshotPath string) (int, error) {
	if opts.DryRun || m.blocName == "" || !BlocVaultMigrated(m.blocName) {
		return m.migrateStepStreamingMigration(opts.DryRun, inceptionName, productionName, snapshotPath, opts.OutputMode)
	}

	count, err := m.copyMissingKeys(inceptionName, productionName, opts.OutputMode)
	if err != nil {
		return 0, fmt.Errorf("migration failed: %w (snapshot available at: %s)", err, snapshotPath)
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

	src, dst := NewSafe(inceptionClient), NewSafe(productionClient)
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
		m.tell(fmt.Sprintf("Keys it holds with another value, which was kept: %d (%s).",
			len(kept), NameList(kept, migrateAgainNames)))
	}

	return copied + present + len(kept), nil
}
