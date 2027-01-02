//go:build unix

package jobexec

import (
	"slices"
	"strings"
	"testing"
)

// bosh says that it deleted a release or a stemcell that the director
// doesn't have, so each verb acts only on one in the director's list. A star
// after a version there marks one that a deployment uses, which BOSH itself
// refuses to delete.
func TestOnlyWhatTheDirectorHoldsIsDeleted(t *testing.T) {
	t.Setenv(envBloc, "lab")

	const held = `{"Tables":[{"Rows":[{"name":"cf","version":"1.10"},{"name":"cf","version":"2.0+dev.1*"}]}]}` + "\n"

	for _, v := range []struct{ verb, key, list, command, missing, inUse, number string }{
		{"bosh.release-delete", envBOSHRelease, "releases", "delete-release", codeBOSHReleaseNotFound, codeBOSHReleaseInUse, "30008"},
		{"bosh.stemcell-delete", envBOSHStemcell, "stemcells", "delete-stemcell", codeBOSHStemcellNotFound, codeBOSHStemcellInUse, "50004"},
	} {
		for _, c := range []struct{ name, list, want string }{
			{"cf/1.10", held, ""},
			{"cf/2.0+dev.1", held, v.inUse},
			{"cf/1.1", held, v.missing},
			{"cf/1.10", "nothing\n", codeBOSHNotRead},
		} {
			said, exit := "Succeeded\n", "0"
			if c.want == v.inUse {
				said, exit = taskFailed, "1"
			}

			answerBOSH(t, map[string][2]string{
				v.list: {c.list, "0"}, v.command: {said, exit}, "task": {taskEvents(v.number, "still in use"), "1"},
			})

			g := startGenesisVerb(t, v.verb, map[string]string{envGenesisEnv: "lab-mgmt", v.key: c.name}, map[string][]string{"bosh": {"lab-mgmt"}})

			code, lines := g.wait(t)
			refused := slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "stderr: "+c.want+":") })

			if (code == 0) != (c.want == "") || refused != (c.want != "") {
				t.Errorf("%s of %s: the verb exited %d, want the refusal %q:\n%q", v.verb, c.name, code, c.want, lines)
			}

			ran := slices.Contains(g.recorded(t, "asked"), "lab-mgmt bosh --self "+v.command+" -n "+c.name)
			if ran != (c.want == "" || c.want == v.inUse) {
				t.Errorf("%s of %s: bosh was asked to delete it: %t", v.verb, c.name, ran)
			}
		}
	}
}
