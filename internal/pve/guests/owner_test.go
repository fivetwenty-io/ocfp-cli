package guests

import (
	"maps"
	"testing"
)

const (
	mgmtUUID    = "11111111-aaaa-4bbb-8ccc-000000000001"
	ocfUUID     = "22222222-aaaa-4bbb-8ccc-000000000002"
	stateID     = "33333333-aaaa-4bbb-8ccc-000000000003"
	strangeUUID = "99999999-aaaa-4bbb-8ccc-000000000009"

	hostMAC  = "bc:24:11:00:00:01"
	otherMAC = "bc:24:11:00:00:99"

	hostTags     = "bloc--lab;managed-by--ocfp;role--bastion;created-by--ocfp"
	artifactTags = "bloc--lab;managed-by--ocfp;ocfp_role--artifacts;ocfp_bloc--lab"
)

func labIdentity() Identity {
	return Identity{
		Bloc:      "lab",
		Directors: []Director{{Name: "lab-mgmt", UUID: mgmtUUID}, {Name: "lab-ocf", UUID: ocfUUID}},
		CreateEnv: []Director{{Name: "lab-mgmt", UUID: stateID}},
		MACs:      []string{hostMAC},
	}
}

// verdicts judges rows as a cluster's guests, with macs as the network
// cards of some of them.
func verdicts(id Identity, rows []resource, macs map[int][]string) map[int]verdict {
	return newJudge(id).all(rows, func(r resource) []string { return macs[r.VMID] })
}

func TestJudgeProvesAnOwnerByTheDirectorsUUID(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		row  resource
		want verdict
	}{
		"a VM of the mgmt director":     {resource{Tags: "bosh-cpi;bosh-owner--" + mgmtUUID + ";deployment--lab-mgmt-openbao"}, verdict{kind: KindBosh, director: "lab-mgmt"}},
		"a VM of the ocf director":      {resource{Tags: "bosh-owner--" + ocfUUID}, verdict{kind: KindBosh, director: "lab-ocf"}},
		"the create-env director":       {resource{Tags: "bosh-owner--" + stateID + ";director--bosh-init"}, verdict{kind: KindDirector, director: "lab-mgmt"}},
		"tags in upper case":            {resource{Tags: "BOSH-OWNER--11111111-AAAA-4BBB-8CCC-000000000001"}, verdict{kind: KindBosh, director: "lab-mgmt"}},
		"a holder of parked disks":      {resource{Tags: "bosh-parker;director--" + ocfUUID + ";vm-prefix--lab"}, verdict{kind: KindParker, director: "lab-ocf"}},
		"a stemcell template":           {resource{Template: 1, Tags: "bosh-stemcell;director--" + ocfUUID}, verdict{kind: KindStemcell, director: "lab-ocf"}},
		"a template of several":         {resource{Template: 1, Tags: "director--" + strangeUUID + ";director--" + mgmtUUID}, verdict{kind: KindStemcell, director: "lab-mgmt"}},
		"another director's VM":         {resource{Tags: "bosh-owner--" + strangeUUID + ";deployment--prod-mgmt-bosh"}, verdict{}},
		"another director's parker":     {resource{Tags: "bosh-parker;director--" + strangeUUID}, verdict{}},
		"another director's template":   {resource{Template: 1, Tags: "director--" + strangeUUID}, verdict{}},
		"no tags":                       {resource{Name: "lab-bastion"}, verdict{}},
		"another bloc's host":           {resource{Tags: "bloc--prod;managed-by--ocfp"}, verdict{}},
		"a bloc whose name starts ours": {resource{Tags: "bloc--lab-two;managed-by--ocfp;deployment--lab-two-mgmt-bosh"}, verdict{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c.row.VMID, c.row.Type = 3200, typeQEMU
			if got := verdicts(labIdentity(), []resource{c.row}, nil)[3200]; got != c.want {
				t.Errorf("judged %+v, want %+v", got, c.want)
			}
		})
	}
}

// A guest that bears the bloc's marks without proof is unclear. So is one
// whose marks contradict each other.
func TestJudgeCallsAWeakOrContradictoryClaimUnclear(t *testing.T) {
	t.Parallel()

	for name, row := range map[string]resource{
		"a deployment tag alone":           {Tags: "bosh-cpi;deployment--lab-mgmt-bosh"},
		"a deployment of an unread owner":  {Tags: "bosh-owner--" + strangeUUID + ";deployment--lab-ocf-cf"},
		"a director's name alone":          {Tags: "bosh-cpi;director--lab-ocf"},
		"two owners":                       {Tags: "bosh-owner--" + mgmtUUID + ";bosh-owner--" + strangeUUID},
		"an owner and another bloc":        {Tags: "bosh-owner--" + mgmtUUID + ";bloc--prod;managed-by--ocfp"},
		"an owner and this bloc":           {Tags: "bosh-owner--" + mgmtUUID + ";bloc--lab;managed-by--ocfp"},
		"another owner and this bloc":      {Tags: "bosh-owner--" + strangeUUID + ";bloc--lab;managed-by--ocfp"},
		"a parker of two directors":        {Tags: "bosh-parker;director--" + mgmtUUID + ";director--" + strangeUUID},
		"a parker with another's owner":    {Tags: "bosh-parker;director--" + mgmtUUID + ";bosh-owner--" + strangeUUID},
		"the bloc tag without ocfp's":      {Tags: "bloc--lab"},
		"two blocs":                        {Tags: "bloc--lab;bloc--prod;managed-by--ocfp"},
		"a container with an owner":        {Type: typeLXC, Tags: "bosh-owner--" + mgmtUUID},
		"a container with the bloc":        {Type: typeLXC, Tags: hostTags},
		"a template with the bloc's tag":   {Template: 1, Tags: hostTags},
		"a template that another one owns": {Template: 1, Tags: "director--" + mgmtUUID + ";bosh-owner--" + strangeUUID},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if row.Type == "" {
				row.Type = typeQEMU
			}

			row.VMID = 3200

			macs := map[int][]string{3200: {hostMAC}}
			if got := verdicts(labIdentity(), []resource{row}, macs)[3200]; got != (verdict{unclear: true}) {
				t.Errorf("judged %+v, want unclear", got)
			}
		})
	}
}

func TestJudgeProvesTheBlocsHostsByThisHost(t *testing.T) {
	t.Parallel()

	bastion := resource{Type: typeQEMU, VMID: 100, Tags: hostTags}
	artifacts := resource{Type: typeQEMU, VMID: 101, Tags: artifactTags}
	stranger := resource{Type: typeQEMU, VMID: 200, Tags: hostTags}
	second := resource{Type: typeQEMU, VMID: 201, Tags: artifactTags}
	unclear := verdict{unclear: true}

	here := map[int][]string{100: {hostMAC}, 101: {otherMAC}, 200: {otherMAC}}

	for name, c := range map[string]struct {
		rows []resource
		macs map[int][]string
		want map[int]verdict
	}{
		"this bloc's hosts": {[]resource{artifacts, bastion}, here, map[int]verdict{100: {kind: KindBastion}, 101: {kind: KindArtifacts}}},
		"no artifacts VM":   {[]resource{bastion}, here, map[int]verdict{100: {kind: KindBastion}}},

		// Another bloc of the same name has a bastion here, so nothing says
		// whose the artifacts VM is.
		"a second bastion":      {[]resource{bastion, artifacts, stranger}, here, map[int]verdict{100: {kind: KindBastion}, 101: unclear, 200: unclear}},
		"a second artifacts VM": {[]resource{bastion, artifacts, second}, here, map[int]verdict{100: {kind: KindBastion}, 101: unclear, 201: unclear}},
		"another host":          {[]resource{bastion, artifacts}, map[int][]string{100: {otherMAC}}, map[int]verdict{100: unclear, 101: unclear}},
		"an unread bastion":     {[]resource{bastion, artifacts}, nil, map[int]verdict{100: unclear, 101: unclear}},
		"two with this MAC":     {[]resource{bastion, stranger}, map[int][]string{100: {hostMAC}, 200: {hostMAC}}, map[int]verdict{100: unclear, 200: unclear}},
		"artifacts as the host": {[]resource{artifacts}, map[int][]string{101: {hostMAC}}, map[int]verdict{101: unclear}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := verdicts(labIdentity(), c.rows, c.macs); !maps.Equal(got, c.want) {
				t.Errorf("judged %+v, want %+v", got, c.want)
			}
		})
	}
}

// An identity that says nothing must prove nothing, even for a guest whose
// tags are just as empty.
func TestJudgeProvesNothingFromAnEmptyIdentity(t *testing.T) {
	t.Parallel()

	rows := []resource{
		{Type: typeQEMU, VMID: 1, Tags: "bosh-owner--;bosh-cpi"},
		{Type: typeQEMU, VMID: 2, Tags: "bosh-parker;director--"},
		{Type: typeQEMU, VMID: 3, Tags: "bloc--;managed-by--ocfp"},
		{Type: typeQEMU, VMID: 4, Tags: "deployment---mgmt-bosh"},
	}

	id := Identity{Directors: []Director{{Name: "lab-mgmt"}}, CreateEnv: []Director{{}}}
	for vmid, v := range verdicts(id, rows, map[int][]string{3: {""}}) {
		if v.kind != "" {
			t.Errorf("guest %d is judged %+v from nothing", vmid, v)
		}
	}
}
