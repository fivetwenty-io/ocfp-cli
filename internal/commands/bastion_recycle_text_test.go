package commands

import (
	"strings"
	"testing"
)

func TestRecycleWarningSaysWhatTheCopyIs(t *testing.T) {
	t.Parallel()

	warning := recycleWarning("my-bloc")
	if strings.Contains(warning, "takes a snapshot") {
		t.Errorf("the recycle takes no snapshot:\n%s", warning)
	}

	for _, want := range []string{"takes an archive", "holds the data disk too", "backup=0"} {
		if !strings.Contains(strings.Join(strings.Fields(warning), " "), want) {
			t.Errorf("the confirmation doesn't say %q:\n%s", want, warning)
		}
	}
}

// The recycle's safety copy is already an archive on the named storage, so
// --archive must not ask the engine for a second one.
func TestRecycleTakesOneArchive(t *testing.T) {
	t.Parallel()

	opts := recycleOptions(recycleFlags{archive: true, archiveStorage: "backups", stopBeforeRetire: true})
	if opts.Archive || opts.Role != "bastion" || !opts.StopBeforeRetire {
		t.Errorf("options = %+v", opts)
	}
}

func TestRecycleArchiveStorageHelpSaysWhatItDoes(t *testing.T) {
	t.Parallel()

	usage := NewBastionCmd().Flags().Lookup("archive-storage").Usage
	if strings.Contains(usage, "for --archive") || !strings.Contains(usage, "archive the bastion") {
		t.Errorf("help: %q", usage)
	}
}
