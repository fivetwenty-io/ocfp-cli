//go:build unix

package jobexec

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// orphanList is what bosh prints for its list of orphaned disks.
func orphanList(cids ...string) string {
	rows := make([]string, 0, len(cids))
	for _, c := range cids {
		rows = append(rows, `{"disk_cid":"`+c+`","deployment":"lab-mgmt-cf"}`)
	}

	return "Using environment 'https://10.0.0.6:25555'\n" + `{"Tables":[{"Rows":[` + strings.Join(rows, ",") + `]}]}` + "\n"
}

// diskVerbs are the verbs on one disk, each with the bosh command that
// changes the disk and everything genesis is asked when it works.
func diskVerbs() map[string]struct {
	command string
	asked   []string
} {
	const cid = "local-lvm:vm-101-disk-0"

	return map[string]struct {
		command string
		asked   []string
	}{
		"bosh.disk-delete": {"delete-disk", []string{
			"lab-mgmt bosh --self disks --orphaned --json",
			"lab-mgmt bosh --self delete-disk -n " + cid,
		}},
		"bosh.disk-attach": {"attach-disk", []string{
			"lab-mgmt bosh --parent disks --orphaned --json",
			"lab-mgmt bosh --parent attach-disk -n router/0b6c1f3e " + cid,
		}},
	}
}

// BOSH deletes a disk it doesn't know without a word, and attaches one it
// doesn't know as if it were the instance's own, so each verb acts only on a
// disk in the director's list of orphaned ones.
func TestADiskVerbActsOnlyOnAnOrphanedDisk(t *testing.T) {
	t.Setenv(envBloc, "lab")

	repos := map[string][]string{"bosh": {"lab-mgmt"}, "cf": {"lab-mgmt"}}
	env := map[string]string{
		envGenesisEnv: "lab-mgmt", envBOSHDeployment: "lab-mgmt-cf",
		envBOSHInstance: "router/0b6c1f3e", envBOSHDisk: "local-lvm:vm-101-disk-0",
	}

	for verb, v := range diskVerbs() {
		for _, c := range []struct {
			name, disks, exit, want string
			code                    int
		}{
			{"orphaned", orphanList("disk-9", env[envBOSHDisk]), "0", "", 0},
			{"not orphaned", orphanList("disk-9", env[envBOSHDisk]+"0"), "0", codeBOSHDiskNotOrphaned, 1},
			{"no orphans", orphanList(), "0", codeBOSHDiskNotOrphaned, 1},
			{"no list", "nothing\n", "0", codeBOSHNotRead, 1},
			{"a failed list", orphanList(env[envBOSHDisk]), "1", codeBOSHNotRead, 1},
		} {
			answerBOSH(t, map[string][2]string{"disks": {c.disks, c.exit}, v.command: {"Succeeded\n", "0"}})

			g := startGenesisVerb(t, verb, maps.Clone(env), repos)

			code, lines := g.wait(t)
			refused := slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "stderr: "+c.want+":") })

			if code != c.code || refused != (c.want != "") {
				t.Errorf("%s, %s: the verb exited %d, want %d and %q:\n%q", verb, c.name, code, c.code, c.want, lines)
			}

			want := v.asked
			if c.code != 0 {
				want = want[:1]
			}

			if got := g.recorded(t, "asked"); !slices.Equal(got, want) {
				t.Errorf("%s, %s: genesis was asked %q, want %q", verb, c.name, got, want)
			}
		}
	}
}

func TestAnAttachThatBOSHRefusesHasItsCode(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		e    boshError
		want string
	}{
		{boshError{520000, "Deleting persistent disk is not supported"}, codeBOSHDiskNotOrphaned},
		{boshError{520001, "Instance was not found"}, codeBOSHInstanceNotFound},
		{boshError{520002, "no persistent disk"}, codeBOSHNoPersistentDisk},
		{boshError{520003, "Instance 'a/b' in deployment 'c' must be in 'bosh stopped' state"}, codeBOSHInstanceNotStopped},
		{boshError{520003, "Instance 'a/b' in deployment 'c' is in 'ignore' state. Attaching"}, codeBOSHInstanceIgnored},
	} {
		if r := boshRefusal(c.e); r == nil || r.Code != c.want {
			t.Errorf("error %d gives %v, want %s", c.e.Code, r, c.want)
		}
	}
}
