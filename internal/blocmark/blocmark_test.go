package blocmark_test

import (
	"errors"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocmark"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// guest is a Proxmox guest as a listing returns it: each tag is a key.
func guest(name string, tags ...string) *cpi.Instance {
	marks := map[string]string{}
	for _, tag := range tags {
		marks[tag] = ""
	}

	return &cpi.Instance{ID: "100", Name: name, Tags: marks} //nolint:exhaustruct // the rule reads name and tags
}

func TestClaim(t *testing.T) {
	t.Parallel()

	cluster := []*cpi.Instance{guest("lab-red-bastion", "bloc--lab-red"), guest("db", "bloc--other")}

	rule, err := blocmark.New("lab", []string{"lab", "lab-two"}, cluster)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for name, tc := range map[string]struct {
		guest *cpi.Instance
		want  blocmark.Claim
	}{
		"its own tag, any name":          {guest("db-1", "bloc--lab", "role--db"), blocmark.ByTag},
		"another bloc's tag":             {guest("lab-db", "bloc--other"), blocmark.NotOurs},
		"two different bloc tags":        {guest("lab-db", "bloc--lab", "bloc--other"), blocmark.NotOurs},
		"no tag, the bloc's name":        {guest("lab"), blocmark.ByName},
		"no tag, under the bloc's name":  {guest("LAB-mgmt-bosh-bosh-0", "job--bosh"), blocmark.ByName},
		"no tag, a configured longer":    {guest("lab-two-x"), blocmark.NotOurs},
		"no tag, a tagged longer":        {guest("lab-red-x"), blocmark.NotOurs},
		"no tag, that longer name":       {guest("lab-two"), blocmark.NotOurs},
		"no tag, not a whole name part":  {guest("labx-db"), blocmark.NotOurs},
		"no tag, the name in the middle": {guest("x-lab-db"), blocmark.NotOurs},
		"no tag, no name":                {guest(""), blocmark.NotOurs},
		"nil guest":                      {nil, blocmark.NotOurs},
	} {
		if got := rule.Claim(tc.guest); got != tc.want {
			t.Errorf("%s: Claim = %v, want %v", name, got, tc.want)
		}
	}
}

func TestClaimComparesTheCleanedMark(t *testing.T) {
	t.Parallel()

	rule, err := blocmark.New("Lab East", nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if got := rule.Claim(guest("db", "bloc--lab_east")); got != blocmark.ByTag {
		t.Errorf("the cleaned tag: Claim = %v, want ByTag", got)
	}
}

func TestNewRefusesTwoNamesWithOneMark(t *testing.T) {
	t.Parallel()

	for name, configured := range map[string][]string{
		"the bloc and another": {"lab east", "lab_east"},
		"only the case":        {"Lab East"},
	} {
		_, err := blocmark.New("lab east", configured, nil)
		if !errors.Is(err, blocmark.ErrSameMark) {
			t.Errorf("%s: err = %v, want ErrSameMark", name, err)
		}
	}
}

// Two other blocs that share a mark say nothing wrong about this one.
func TestNewLetsTwoOtherBlocsShareAMark(t *testing.T) {
	t.Parallel()

	rule, err := blocmark.New("lab", []string{"x y", "x_y", "X-two", "x-two"}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if got := rule.Claim(guest("db", "bloc--lab")); got != blocmark.ByTag {
		t.Errorf("Claim = %v, want ByTag", got)
	}
}
