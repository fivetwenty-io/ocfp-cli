//go:build unix

package jobexec

import (
	"slices"
	"strings"
	"testing"
)

// blocRepos is the layout of an OCFP bloc: every kit's repository holds an
// environment of the same name.
func blocRepos() map[string][]string {
	return map[string][]string{"bosh": {"lab-mgmt", "lab-ocf"}, "cf": {"lab-mgmt", "lab-ocf"}, "vault": {"lab-mgmt"}}
}

// A request that names the deployment runs genesis in the one repository of
// that deployment's type, although every repository holds the environment.
func TestGenesisVerbsRunInTheRepositoryOfTheDeployment(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ verb, deployment, repo string }{
		{verbGenesisDeploy, "lab-mgmt-cf", "cf"},
		{verbGenesisDeploy, "lab-mgmt-vault", "vault"},
		{verbGenesisDiff, "lab-mgmt-bosh", "bosh"},
	} {
		g := startGenesisVerb(t, c.verb, map[string]string{envGenesisEnv: "lab-mgmt", envGenesisDeployment: c.deployment}, blocRepos())

		code, lines := g.wait(t)
		if code != 0 || !slices.Contains(lines, "stdout: lab-mgmt deploy in "+c.repo) {
			t.Errorf("%s of %s exited %d in another repository than %s:\n%q", c.verb, c.deployment, code, c.repo, lines)
		}
	}
}

// A request that names no deployment is refused when more than one
// repository holds the environment, and so is one whose deployment is not
// one that the environment made or that no repository holds.
func TestGenesisVerbsRefuseADeploymentTheyCannotPlace(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ name, deployment, want string }{
		{"none named", "", "is in more than one repository"},
		{"another environment's", "lab-ocf-cf", "names no deployment that the environment made"},
		{"the environment alone", "lab-mgmt", "names no deployment that the environment made"},
		{"a path", "lab-mgmt-../cf", "names no deployment that the environment made"},
		{"a type no repository has", "lab-mgmt-shield", `in a repository of the type "shield"`},
	} {
		env := map[string]string{envGenesisEnv: "lab-mgmt"}
		if c.deployment != "" {
			env[envGenesisDeployment] = c.deployment
		}

		for _, verb := range []string{verbGenesisDeploy, verbGenesisDiff} {
			g := startGenesisVerb(t, verb, env, blocRepos())

			code, lines := g.wait(t)
			if code != 1 || !strings.Contains(strings.Join(lines, "\n"), c.want) {
				t.Errorf("%s, %s: exited %d with %q, want 1 and %q", verb, c.name, code, lines, c.want)
			}

			if (genesisFake{out: g.out}).ran(t) {
				t.Errorf("%s, %s: genesis ran", verb, c.name)
			}
		}
	}
}

// A deployment that two repositories of one type could have made is still
// ambiguous, so the run refuses it.
func TestGenesisRunRefusesTwoRepositoriesOfOneType(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "lab-mgmt", map[string][]string{"cf": {"lab-mgmt"}, "cf-old": {"lab-mgmt"}})
	setRepoType(t, f.r.deployments, "cf-old", "cf")
	f.r.kind = "cf"

	j, buf := newTestJob(t)

	if code, err := f.r.run(t.Context(), j); err != nil || code != 1 {
		t.Fatalf("run = %d, %v, want 1", code, err)
	}

	if line := outputOf(t, buf)[1]; !strings.Contains(line, "is in more than one repository") {
		t.Errorf("the run logged %q, want the ambiguity", line)
	}

	if f.ran(t) {
		t.Error("genesis ran")
	}
}

func TestGenesisDeploymentPassesToTheVerbProcess(t *testing.T) {
	t.Parallel()

	got := passedEnv(map[string]string{envGenesisEnv: "lab-mgmt", envGenesisDeployment: "lab-mgmt-cf", "PATH": "/evil"})
	if want := []string{envGenesisEnv + "=lab-mgmt", envGenesisDeployment + "=lab-mgmt-cf"}; !slices.Equal(got, want) {
		t.Errorf("the verb process gets %q, want %q", got, want)
	}

	if got = genesisChildEnv(got); !slices.Equal(got, []string{envFixOnDeploy + "=never"}) {
		t.Errorf("genesis gets %q, want nothing of the request", got)
	}
}
