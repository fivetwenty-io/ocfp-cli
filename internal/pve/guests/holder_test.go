package guests

import "testing"

// A disk holder is the bloc's only with its name and both of its tags, and
// another bloc's holder is no business of this one.
func TestJudgeKnowsTheBlocsDiskHolder(t *testing.T) {
	t.Parallel()

	both := "ocfp-disk-holder;ocfp-keeps--lab"

	for name, tc := range map[string]struct {
		row  resource
		want verdict
	}{
		"the holder":     {resource{Name: "ocfpkeep-lab", Tags: both}, verdict{kind: KindHolder}},
		"another name":   {resource{Name: "spare", Tags: both}, verdict{unclear: true}},
		"no holder tag":  {resource{Name: "ocfpkeep-lab", Tags: "ocfp-keeps--lab"}, verdict{unclear: true}},
		"the name alone": {resource{Name: "ocfpkeep-lab"}, verdict{unclear: true}},
		"a container":    {resource{Type: typeLXC, Name: "ocfpkeep-lab", Tags: both}, verdict{unclear: true}},
		"another bloc's": {resource{Name: "ocfpkeep-prod", Tags: "ocfp-disk-holder;ocfp-keeps--prod"}, verdict{}},
		"a director tag": {resource{Name: "ocfpkeep-lab", Tags: both + ";director--other"}, verdict{unclear: true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			row := tc.row
			if row.Type == "" {
				row.Type = typeQEMU
			}

			row.VMID = 3200

			if got := verdicts(labIdentity(), []resource{row}, nil)[3200]; got != tc.want {
				t.Errorf("judged %+v, want %+v", got, tc.want)
			}
		})
	}
}
