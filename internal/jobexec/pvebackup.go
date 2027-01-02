package jobexec

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestpower"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
)

// pveBackupBegins is how long the verb waits for a backup to begin. It never
// waits for the end, which can take hours.
const pveBackupBegins = 2 * time.Minute

// maxPVEBackups is the most backups of ocfp's own that a guest may have. The
// verb removes none, so somebody has to make room for another.
const maxPVEBackups = 3

// storageText says why a storage may not take a backup. None of it holds a
// figure, since others may use the storage too.
var storageText = map[guests.StorageReason]string{ //nolint:gochecknoglobals // a table
	guests.StorageInactive:          "it is disabled or doesn't work at the moment",
	guests.StorageNotEncrypted:      "its backups aren't encrypted, and a backup of this VM holds credentials and a private key",
	guests.StorageEncryptionUnknown: "nobody knows whether its backups are encrypted, and a backup of this VM holds credentials and a private key",
	guests.StorageNoRoom:            "it has no room for all of the VM's disks with a tenth of it left free",
}

var _ = registerVerb(verbs, &verbErrs, verb{name: verbPVEBackup, cancelBudget: pvePowerBudget, run: runPVEBackup})

func runPVEBackup(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	s := hostPVEPower(verbPVEBackup, guestpower.Backup)
	s.wait.For = pveBackupBegins

	return s.run(ctx, j)
}

// stored reports whether the request has the storage that the action takes.
func (s pvePower) stored() bool {
	if s.action != guestpower.Backup {
		return s.storage == ""
	}

	return guests.IsName(s.storage)
}

// storable refuses a backup that would lack a disk, that would be one too
// many, or that the storage may not take.
func (x *pvePowerRun) storable(ctx context.Context) error {
	if x.s.action != guestpower.Backup {
		return nil
	}

	// Whose backups the others are makes no difference here.
	got, err := guests.ReadBackups(ctx, x.pve, x.bloc, "", x.guest.Guest)

	switch {
	case err != nil:
		return pveRefused(err)
	case got.Running != nil:
		return mgmtenv.Refuse(codePVEGuestLocked, "a backup of VM %d runs already", x.vmid)
	case len(got.LeftOut) > 0:
		return mgmtenv.Refuse(codePVEBackupIncomplete, "VM %d has disks that are set to be left out of backups (%s), so a backup would look whole and lack them", x.vmid, strings.Join(got.LeftOut, ", "))
	case got.Kept == nil:
		return mgmtenv.Refuse(codePVEBackupLimit, "the backups of VM %d that ocfp made couldn't be counted, because a storage didn't answer or the bloc's token may not see them all", x.vmid)
	case len(got.Kept) >= maxPVEBackups:
		return mgmtenv.Refuse(codePVEBackupLimit, "VM %d has %d backups that ocfp made, and it may have %d. ocfp removes none, so delete one in Proxmox VE first: %s", x.vmid, len(got.Kept), maxPVEBackups, backupNames(got.Kept))
	case got.Storages == nil:
		return mgmtenv.Refuse(codePVEStorageRefused, "the storages of node %s couldn't be read", x.guest.Node)
	}

	i := slices.IndexFunc(got.Storages, func(s guests.BackupStorage) bool { return s.Name == x.s.storage })
	if i < 0 {
		return mgmtenv.Refuse(codePVEStorageRefused, "node %s has no storage %s that takes backups", x.guest.Node, x.s.storage)
	}

	if why := got.Storages[i].Reason; why != "" {
		return mgmtenv.Refuse(codePVEStorageRefused, "the storage %s may not take a backup of VM %d: %s", x.s.storage, x.vmid, storageText[why])
	}

	return nil
}

// backupNames says when each backup was made and where it is.
func backupNames(all []guests.Backup) string {
	out := make([]string, len(all))

	for i, b := range all {
		at := b.At
		if at == "" {
			at = "one without a time"
		}

		out[i] = at + " on " + b.Storage
	}

	return strings.Join(out, ", ")
}

// sendBackup asks Proxmox VE for the backup once, with a mark of this one
// request in its note.
func (x *pvePowerRun) sendBackup(ctx context.Context) (string, error) {
	mark := make([]byte, 8)
	_, _ = rand.Read(mark) // it never fails

	return guestpower.SendBackup(ctx, x.pve, x.guest.Node, x.vmid, x.s.storage, guests.BackupNote(x.bloc, hex.EncodeToString(mark))) //nolint:wrapcheck // the caller reads its code
}

// maybeBegun is the refusal of a backup that nobody knows to have started.
func (x *pvePowerRun) maybeBegun(why string) error {
	return mgmtenv.Refuse(string(guestpower.CodeOutcomeUnknown), "%s. The backup of VM %d may have started, so look at the VM's backups before asking again", why, x.vmid)
}

// begun waits until the backup goes on, and leaves it to Proxmox VE then.
// How it ends is for a later read to say.
func (x *pvePowerRun) begun(ctx context.Context) (string, int, error) {
	end, err := guestpower.Begun(ctx, x.pve, x.upid, x.s.wait)
	if err != nil {
		var e *guestpower.Error
		if errors.As(err, &e) {
			return "", 0, x.maybeBegun(e.Text)
		}

		return "", 0, err //nolint:wrapcheck // Begun returns no other error
	}

	x.forget()

	switch end {
	case guestpower.Failed:
		return "", 0, mgmtenv.Refuse(string(guestpower.CodeTaskFailed), "Proxmox VE could not back up VM %d, and its own log of that work says why", x.vmid)
	case guestpower.Warnings:
		err = x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: pvePowerStepWait, Message: fmt.Sprintf("Proxmox VE ended the backup of VM %d with warnings already, so don't count on it", x.vmid)}) //nolint:exhaustruct // a warning
		if err != nil {
			return "", 0, err
		}
	case guestpower.OK, guestpower.Running:
	}

	return fmt.Sprintf("Proxmox VE has started the backup of VM %d to %s. Look at the VM's backups to see how it ends", x.vmid, x.s.storage), 0, nil
}
