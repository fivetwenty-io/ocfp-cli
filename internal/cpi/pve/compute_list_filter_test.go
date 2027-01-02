package pve

import (
	"context"
	"errors"
	"testing"
)

// A filter the listing can't apply must stop it. Skipping one returns the VMs
// the caller meant to leave out, up to every VM on the cluster.
func TestListInstances_RefusesAFilterItCannotApply(t *testing.T) {
	t.Parallel()

	cases := map[string]map[string]string{
		"a plain key":               {"role": "router"},
		"a bloc's plain tags":       {"bloc": "lab", "managed-by": "ocfp"},
		"a known key with another":  {"name": "lab-bastion", "state": "running"},
		"a label filter and more":   {"label.bloc": "lab", "role": "router"},
		"a name in capitals":        {"Name": "lab-bastion"},
		"a label with an empty tag": {"label.": ""},
	}

	for name, filters := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager := newReadTestManager(listEveryFake("online"), "")

			listed, err := manager.ListInstances(context.Background(), filters)
			if !errors.Is(err, ErrListFilterNotApplied) || listed != nil {
				t.Errorf("ListInstances = %v, %v, want %v", listed, err, ErrListFilterNotApplied)
			}

			listed, err = manager.ListEveryInstance(context.Background(), filters)
			if !errors.Is(err, ErrListFilterNotApplied) || listed != nil {
				t.Errorf("ListEveryInstance = %v, %v, want %v", listed, err, ErrListFilterNotApplied)
			}

			if MatchesLabelFilters([]string{FormatTag("bloc", "lab")}, filters) {
				t.Error("MatchesLabelFilters matched a VM")
			}
		})
	}
}

func TestListInstances_AppliesTheNameFilter(t *testing.T) {
	t.Parallel()

	manager := newReadTestManager(listEveryFake("online"), "")

	for name, want := range map[string]int{"lab-bastion": 1, "lab-artifacts": 0} {
		listed, err := manager.ListInstances(context.Background(), map[string]string{"name": name})
		if err != nil || len(listed) != want {
			t.Errorf("name %s: ListInstances = %v, %v, want %d VMs", name, listed, err, want)
		}
	}
}
