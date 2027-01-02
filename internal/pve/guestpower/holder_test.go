package guestpower_test

import (
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestpower"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
)

// A disk holder is never powered, moved, or backed up, and the refusal says
// what it is.
func TestADiskHolderRefusesEveryAction(t *testing.T) {
	t.Parallel()

	for _, action := range []guestpower.Action{
		guestpower.Start, guestpower.Shutdown, guestpower.Reboot, guestpower.Migrate, guestpower.Backup,
	} {
		if why := guestpower.Refusal(guests.KindHolder, action); !strings.Contains(why, "data disks") {
			t.Errorf("%s: refusal = %q", action, why)
		}
	}
}
