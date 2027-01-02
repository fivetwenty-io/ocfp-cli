package blocmark_test

import (
	"slices"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocmark"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// A holder keeps a bloc's data disks when the VM that had them is gone, so no
// bloc's teardown may take it, whatever its name looks like.
func TestNoBlocClaimsADiskHolder(t *testing.T) {
	t.Parallel()

	holder := guest("ocfpkeep-lab", "ocfp-disk-holder", "ocfp-keeps--lab")

	for _, bloc := range []string{"lab", "ocfpkeep"} {
		rule, err := blocmark.New(bloc, []string{"lab", "ocfpkeep"}, []*cpi.Instance{holder})
		if err != nil {
			t.Fatalf("New(%q): %v", bloc, err)
		}

		if claim := rule.Claim(holder); claim != blocmark.NotOurs {
			t.Errorf("bloc %q claims the holder: %v", bloc, claim)
		}

		if rule.Unproven(holder) || rule.Conflicted(holder) || rule.Stranded(holder) {
			t.Errorf("bloc %q counts the holder", bloc)
		}
	}
}

// The tag alone is enough to be left alone, but not to be used.
func TestAHolderIsABlocsOnlyWithBothTagsAndItsName(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		guest *cpi.Instance
		want  bool
	}{
		"both tags and the name":  {guest("ocfpkeep-lab", "ocfp-disk-holder", "ocfp-keeps--lab"), true},
		"another name":            {guest("ocfpkeep-lab-two", "ocfp-disk-holder", "ocfp-keeps--lab"), false},
		"no holder tag":           {guest("ocfpkeep-lab", "ocfp-keeps--lab"), false},
		"no bloc":                 {guest("ocfpkeep-lab", "ocfp-disk-holder"), false},
		"another bloc's disks":    {guest("ocfpkeep-lab", "ocfp-disk-holder", "ocfp-keeps--lab-two"), false},
		"two blocs' disks":        {guest("ocfpkeep-lab", "ocfp-disk-holder", "ocfp-keeps--lab", "ocfp-keeps--lab-two"), false},
		"nothing at all, by name": {guest("ocfpkeep-lab"), false},
	} {
		if got := blocmark.HolderOf(tc.guest, "lab"); got != tc.want {
			t.Errorf("%s: HolderOf = %v, want %v", name, got, tc.want)
		}
	}

	if blocmark.HolderName("lab") != "ocfpkeep-lab" {
		t.Errorf("HolderName = %q", blocmark.HolderName("lab"))
	}

	if want := []string{"ocfp-disk-holder", "ocfp-keeps--lab"}; !slices.Equal(blocmark.HolderTags("lab"), want) {
		t.Errorf("HolderTags = %v, want %v", blocmark.HolderTags("lab"), want)
	}
}
