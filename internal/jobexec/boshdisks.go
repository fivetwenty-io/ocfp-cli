package jobexec

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// boshCID is the form of a disk's or a snapshot's cloud ID, which the CPI
// makes up. Some CPIs put a path or encoded settings in it.
var boshCID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/+=@,-]*$`)

// maxBOSHCID bounds a cloud ID, as a request's values are bounded.
const maxBOSHCID = 1024

// boshOneInstance is one instance by its group and ID.
var boshOneInstance = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}/[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

func isBOSHCID(s string) bool { return len(s) <= maxBOSHCID && boshCID.MatchString(s) }

func boshDiskDeleteArgs(value boshValue) ([]string, error) {
	disk := value(envBOSHDisk)
	if !isBOSHCID(disk) {
		return nil, errors.New("the request names no disk to delete")
	}

	return []string{"bosh", "--self", "delete-disk", "-n", disk}, nil
}

func boshDiskAttachArgs(value boshValue) ([]string, error) {
	disk, instance := value(envBOSHDisk), value(envBOSHInstance)

	switch {
	case !isBOSHCID(disk):
		return nil, errors.New("the request names no disk to attach")
	case !boshOneInstance.MatchString(instance):
		return nil, errors.New("the request names no one instance, as group/id, to attach the disk to")
	}

	return []string{"bosh", "--parent", "attach-disk", "-n", instance, disk}, nil
}

// checkOrphaned refuses a disk that the director does not list as orphaned.
// BOSH deletes a disk that it does not know without a word, and attaches one
// that it does not know as if it had made it.
func checkOrphaned(ctx context.Context, ask genesisAsk, target string) error {
	cids, err := boshColumn(ctx, ask, "disk_cid", target, "disks", "--orphaned")
	if err != nil {
		return err
	}

	if slices.Contains(cids, os.Getenv(envBOSHDisk)) {
		return nil
	}

	return mgmtenv.Refuse(codeBOSHDiskNotOrphaned, "the director does not list this disk as orphaned, so nothing was changed; read its orphaned disks again, and choose one of them")
}

// boshColumn lists what a bosh list holds in one column. It refuses when the
// list cannot be read, since nothing may be changed on a guess.
func boshColumn(ctx context.Context, ask genesisAsk, column, target string, list ...string) ([]string, error) {
	rows, err := boshList(ctx, ask, target, list...)

	return rowValues(rows, column), err
}

// boshList is the rows of a bosh list, or the refusal that boshColumn gives.
func boshList(ctx context.Context, ask genesisAsk, target string, list ...string) ([]map[string]any, error) {
	args := append([]string{"bosh", target}, list...)

	buf, code, err := ask(ctx, nil, append(args, "--json")...)

	switch {
	case err != nil:
		return nil, err
	case code != 0 || buf.over:
		return nil, refuseUnread()
	}

	rows, err := boshRows(buf.Bytes())
	if err != nil {
		return nil, refuseUnread()
	}

	return rows, nil
}

func refuseUnread() *mgmtenv.Refusal {
	return mgmtenv.Refuse(codeBOSHNotRead, "the director's list could not be read, so this run cannot tell what is there; try again once the director answers")
}

// The bosh.disk-delete verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.disk-delete", cancelBudget: boshOpBudget, run: runBOSHDiskDelete})

func runBOSHDiskDelete(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOpWith(ctx, j, "bosh.disk-delete", false, boshDiskDeleteArgs, boshHooks{check: checkOrphaned})
}

// The bosh.disk-attach verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: "bosh.disk-attach", cancelBudget: boshOpBudget, run: runBOSHDiskAttach})

func runBOSHDiskAttach(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return runBOSHOpWith(ctx, j, "bosh.disk-attach", true, boshDiskAttachArgs, boshHooks{check: checkOrphaned})
}
