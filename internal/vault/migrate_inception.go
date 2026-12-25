package vault

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// migrateSharesCommand is the command an operator runs to remove an
// inception vault that a migration kept.
const migrateSharesCommand = "ocfp vault migrate --unseal-shares-saved"

// migrateStepDecommission removes the inception vault, or keeps it and says
// why. The inception vault may hold the only copy of the management vault's
// unseal shares that can still be read when every node of that vault is
// sealed. So it is removed only when the operator says that enough shares
// are kept outside both vaults, with UnsealSharesSaved or with a yes at a
// terminal. Force answers only the later question that confirms
// the removal. Nothing is stopped or removed before both are settled.
func (m *Manager) migrateStepDecommission(opts *MigrateOptions, inceptionName string, migratedCount int, snapshotPath string) error {
	if opts.DryRun {
		m.tellDryRunDecommission(opts, inceptionName)

		return nil
	}

	saved := opts.UnsealSharesSaved
	if !saved && !opts.Force && m.isInteractiveTerminal() {
		saved = m.confirmSharesSaved(inceptionName)
	}

	if !saved {
		m.tell(fmt.Sprintf(`
Kept the inception vault %s. Nothing was stopped or removed.
Nobody has said that enough shares to unseal the management vault are kept
outside both vaults. The migration does not copy them, so the inception vault
may be the only place that has them.

Copy the shares to a place outside both vaults and check the copy.
Then remove the inception vault with:
  %s`, inceptionName, migrateSharesCommand))

		return nil
	}

	if !opts.Force {
		m.logger.Infow("Migration Summary", "migrated", migratedCount, "snapshot", snapshotPath)

		confirmed, err := m.confirmDecommission()
		if err != nil {
			return fmt.Errorf("confirmation failed: %w", err)
		}

		if !confirmed {
			m.tell(fmt.Sprintf(`
Kept the inception vault %s, because its removal was not confirmed.
Nothing was stopped or removed. To remove it later, run:
  %s`, inceptionName, migrateSharesCommand))

			return nil
		}
	}

	// ONLY NOW is it safe to decommission
	err := m.decommissionInception(inceptionName)
	if err != nil {
		return fmt.Errorf("decommission failed: %w", err)
	}

	m.logger.Infow("✓ Inception vault decommissioned", "vault", inceptionName)

	return nil
}

// tellDryRunDecommission says what a real run with the same flags would do
// with the inception vault.
func (m *Manager) tellDryRunDecommission(opts *MigrateOptions, inceptionName string) {
	switch {
	case opts.UnsealSharesSaved && opts.Force:
		m.tell("[DRY RUN] A real run would remove the inception vault " + inceptionName + ".")
	case opts.UnsealSharesSaved:
		m.tell("[DRY RUN] A real run would remove the inception vault " + inceptionName + " once the removal is confirmed.")
	case opts.Force:
		m.tell("[DRY RUN] A real run would keep the inception vault " + inceptionName +
			", because --unseal-shares-saved is not given.")
	default:
		m.tell("[DRY RUN] A real run would keep the inception vault " + inceptionName +
			", unless the operator says at the terminal that the unseal shares are saved.")
	}
}

// tellShares says, before the migration starts, that it seals no unseal
// share to its holder and what follows from that, and names the path that
// it does not copy. A manager with no bloc leaves no path out and names
// none.
func (m *Manager) tellShares() {
	if base := m.mgmtSecretsBase(); base != "" {
		m.tell(fmt.Sprintf(`
Not copied: %s
That is where the kit keeps the management vault's own unseal shares in plain
text, and a vault should not hold the shares that open it.`, PlainSharesPath(base)))
	}

	m.tell(`
This command seals no unseal share to its holder. Unless the vault.mgmt.migrate
job does that, the management vault has no record of its shares, and a later
vault.mgmt.create job refuses with VAULT_SHARES_MISSING even though the vault
works. The vault.mgmt.migrate job can seal the shares only while the inception
vault is there, so run it in place of this command, or before the inception
vault is removed.`)
}

// tellSnapshot says what the snapshot holds and when it may be removed. A
// dry run makes no snapshot and says nothing.
func (m *Manager) tellSnapshot(snapshotPath string) {
	if snapshotPath == "" {
		return
	}

	m.tell(fmt.Sprintf(`
The snapshot at %s
holds the inception vault's secrets in plain text, including the management
vault's unseal shares if they were in the inception vault. Each run writes one,
so the same goes for every other snapshot in %s.
Remove them only after you have copied the shares to a place outside both vaults
and checked the copy.`, snapshotPath, filepath.Dir(snapshotPath)))
}

// tell shows the operator a message and logs it. The log goes only to a
// file, so a message that is only logged is never seen. It goes to stderr,
// because stdout holds the data of a JSON or YAML run.
func (m *Manager) tell(message string) {
	_, _ = fmt.Fprintln(os.Stderr, message)

	m.logger.Info(strings.TrimSpace(message))
}

// confirmSharesSaved asks the operator whether enough unseal shares are
// kept outside both vaults. Anything but yes is a no.
func (m *Manager) confirmSharesSaved(inceptionName string) bool {
	_, _ = fmt.Fprintf(os.Stderr, `
The inception vault %s may hold the only copy of the management vault's
unseal shares that can be read while that vault is sealed.

Are enough shares to unseal the management vault kept outside both vaults, and
has that copy been checked? Type 'yes' if so, or anything else to keep the
inception vault: `, inceptionName)

	saved := readYes()

	m.logger.Infow("Asked whether the unseal shares are kept outside both vaults", "saved", saved)

	return saved
}

// confirmDecommission prompts the user for confirmation before decommissioning the inception vault.
// Returns true if the user confirms, false if they decline.
func (m *Manager) confirmDecommission() (bool, error) {
	// If stdin is not a terminal, we can't prompt
	if !m.isInteractiveTerminal() {
		return false, fmt.Errorf("%w, so add --force to remove the inception vault without the question", ErrNonInteractiveConfirmation)
	}

	// Print confirmation prompt
	_, _ = fmt.Fprint(os.Stderr, `
╔═══════════════════════════════════════════════════════════════════╗
║                    ⚠️  CRITICAL OPERATION ⚠️                      ║
║                                                                   ║
║  About to PERMANENTLY DECOMMISSION the inception vault:           ║
║                                                                   ║
║  This will:                                                       ║
║    • Kill all inception vault processes                           ║
║    • Delete all inception vault data                              ║
║    • Remove all inception vault files                             ║
║                                                                   ║
║  This operation CANNOT be undone!                                 ║
╚═══════════════════════════════════════════════════════════════════╝

Type 'yes' to proceed with decommission: `)

	confirmed := readYes()

	m.logger.Infow("Asked whether to decommission the inception vault", "confirmed", confirmed)

	return confirmed, nil
}

// readYes reads one line from stdin and reports whether it is yes. An empty
// line, more than one word, and the end of the input are all a no.
func readYes() bool {
	var response string

	_, err := fmt.Scanln(&response)

	return err == nil && strings.EqualFold(response, "yes")
}

// isInteractiveTerminal checks if the program is running in an interactive terminal.
func (m *Manager) isInteractiveTerminal() bool {
	return stdinIsTerminal()
}

// stdinIsTerminal reports whether stdin is a terminal.
//
//nolint:gochecknoglobals // intentional seam for testing, mirrors sleepFn
var stdinIsTerminal = func() bool {
	fileInfo, err := os.Stdin.Stat()
	if err != nil {
		return false
	}

	// If stdin is a character device, it's interactive
	return (fileInfo.Mode() & os.ModeCharDevice) != 0
}
