package commands

import (
	"context"
	"errors"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// The unfiltered listing holds every bloc's guests, so only the bastion's
// exact name counts there, and never on a guest another bloc's tag names.
func TestFindBastionInstanceTakesOnlyTheBlocsOwn(t *testing.T) {
	t.Parallel()

	const (
		all    = "map[]"
		tagged = "map[label.bloc:lab]"
		role   = "map[label.bloc:lab label.role:bastion]"
	)

	guest := func(id, name string, tags ...string) *cpi.Instance {
		marks := map[string]string{}
		for _, tag := range tags {
			marks[tag] = ""
		}

		return &cpi.Instance{ID: id, Name: name, Tags: marks}
	}

	for name, tc := range map[string]struct {
		listed map[string][]*cpi.Instance
		want   string
		err    error
	}{
		"another bloc's bastion by pattern": {
			listed: map[string][]*cpi.Instance{all: {guest("1", "lab-two-bastion")}},
		},
		"its name on another bloc's guest": {
			listed: map[string][]*cpi.Instance{all: {guest("1", "lab-bastion", "bloc--lab-two")}},
		},
		"another bloc's guest from a label listing": {
			listed: map[string][]*cpi.Instance{role: {guest("1", "lab-bastion", "bloc--other")}},
		},
		"two guests with the name": {
			listed: map[string][]*cpi.Instance{all: {guest("1", "lab-bastion"), guest("2", "lab-bastion")}},
			err:    ErrAmbiguousBastion,
		},
		"two guests from a label listing": {
			listed: map[string][]*cpi.Instance{role: {guest("1", "jump-a", "bloc--lab"), guest("2", "jump-b", "bloc--lab")}},
			err:    ErrAmbiguousBastion,
		},
		"the exact name among label hits": {
			listed: map[string][]*cpi.Instance{role: {guest("1", "lab-bastion-next"), guest("2", "lab-bastion")}},
			want:   "2",
		},
		"an untagged bastion": {
			listed: map[string][]*cpi.Instance{all: {guest("1", "lab-two-bastion"), guest("2", "lab-bastion")}},
			want:   "2",
		},
		"a tag alone in the unfiltered listing": {
			listed: map[string][]*cpi.Instance{all: {guest("3", "lab-bastion-vm", "bloc--lab")}},
		},
		"another name that the bloc's tag names": {
			listed: map[string][]*cpi.Instance{tagged: {guest("3", "lab-bastion-vm", "bloc--lab")}},
			want:   "3",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			provider := &stubProvider{compute: &stubCompute{listResponses: tc.listed}}

			got, err := findBastionInstance(context.Background(), provider, "lab")
			if tc.want == "" {
				if err == nil || (tc.err != nil && !errors.Is(err, tc.err)) {
					t.Errorf("got %+v, err %v; want no bastion and an error (%v)", got, err, tc.err)
				}

				return
			}

			if err != nil || got.ID != tc.want {
				t.Errorf("got %+v, err %v; want guest %s", got, err, tc.want)
			}
		})
	}
}
