package releaseverify

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

// releaseWorkflow is the part of a workflow file that decides where its
// jobs run, what they build from, and what their tokens may do.
type releaseWorkflow struct {
	Permissions map[string]string     `yaml:"permissions"`
	Env         map[string]string     `yaml:"env"`
	Jobs        map[string]releaseJob `yaml:"jobs"`
}

type releaseJob struct {
	RunsOn      any               `yaml:"runs-on"`
	Container   any               `yaml:"container"`
	Services    any               `yaml:"services"`
	Permissions map[string]string `yaml:"permissions"`
	Env         map[string]string `yaml:"env"`
	Steps       []releaseStep     `yaml:"steps"`
}

type releaseStep struct {
	Name            string            `yaml:"name"`
	Uses            string            `yaml:"uses"`
	If              string            `yaml:"if"`
	ContinueOnError any               `yaml:"continue-on-error"`
	Run             string            `yaml:"run"`
	Env             map[string]string `yaml:"env"`
}

// hostedRunner is the label of the GitHub-hosted runner the jobs use.
const hostedRunner = "ubuntu-24.04"

// installTools is the script that installs a release's tools from pinned
// archives, and checks their digests.
const installTools = "scripts/ci/install-release-tools.sh"

// verifyModules is the whole run block of the step that fills the empty
// module cache and checks it. go mod verify skips a module that is not
// downloaded yet, so the download comes first.
const verifyModules = "go mod download\ngo mod verify"

// pinnedCheckout is the only action a release job uses, at a full commit
// SHA. An action that installs a tool or restores a cache is not on it.
var pinnedCheckout = regexp.MustCompile(`^actions/checkout@[0-9a-f]{40}$`)

// goCaches are the variables that move a Go cache.
var goCaches = []string{"GOCACHE", "GOMODCACHE", "GOPATH"}

// buildsCode reports whether a step compiles or runs this module's code.
func (s releaseStep) buildsCode() bool {
	for _, tool := range []string{"go run", "go build", "go test", "go vet", "go install", "release-with-notary-retry.sh"} {
		if strings.Contains(s.Run, tool) {
			return true
		}
	}

	return false
}

// always reports whether the step runs in every job, and fails the job
// when it fails.
func (s releaseStep) always() bool {
	return s.If == "" && s.ContinueOnError == nil && len(s.Env) == 0
}

func movesCache(env map[string]string) bool {
	for _, v := range goCaches {
		if _, ok := env[v]; ok {
			return true
		}
	}

	return false
}

// workflowBreaches returns every way in which a job of the workflow could
// build from something another run left behind, use a tool that is not
// pinned, or hold a token that may do more than it needs.
func workflowBreaches(src []byte) ([]string, error) {
	var w releaseWorkflow

	err := yaml.Unmarshal(src, &w)
	if err != nil {
		return nil, err
	}

	var out []string

	if len(w.Jobs) == 0 {
		out = append(out, "the workflow has no jobs")
	}

	if !maps.Equal(w.Permissions, map[string]string{"contents": "read"}) {
		out = append(out, "the workflow's token may do more than read the repository")
	}

	if movesCache(w.Env) {
		out = append(out, "the workflow moves a Go cache")
	}

	for name, job := range w.Jobs {
		for _, b := range job.breaches() {
			out = append(out, "job "+name+" "+b)
		}
	}

	return out, nil
}

func (j releaseJob) breaches() []string {
	var out []string

	if j.RunsOn != hostedRunner {
		out = append(out, "does not run on "+hostedRunner)
	}

	if j.Container != nil || j.Services != nil {
		out = append(out, "runs a container")
	}

	if len(j.Permissions) > 0 && !maps.Equal(j.Permissions, map[string]string{"contents": "write"}) {
		out = append(out, "has a token that may do more than write the repository's contents")
	}

	if movesCache(j.Env) {
		out = append(out, "moves a Go cache")
	}

	installed, verified := false, false

	for _, s := range j.Steps {
		if s.Uses != "" && !pinnedCheckout.MatchString(s.Uses) {
			out = append(out, "uses "+s.Uses+", which is not the pinned checkout")
		}

		if strings.HasPrefix(s.Run, "bash "+installTools+" ") && s.always() {
			installed = true
		}

		if installed && strings.TrimSpace(s.Run) == verifyModules && s.always() {
			verified = true
		}

		if s.buildsCode() && !verified {
			out = append(out, "builds code in the step "+s.Name+" before it verifies the modules")
		}

		if movesCache(s.Env) {
			out = append(out, "moves a Go cache in the step "+s.Name)
		}

		for _, v := range goCaches {
			if strings.Contains(s.Run, v) {
				out = append(out, "names "+v+" in the step "+s.Name)
			}
		}
	}

	if !verified {
		out = append(out, "never verifies the modules with a pinned Go")
	}

	return out
}

// TestReleaseWorkflowsStartClean checks the two workflows that hold the
// release signing key. Each job runs on a fresh machine, restores no
// cache, installs pinned tools, and verifies its modules before it builds.
func TestReleaseWorkflowsStartClean(t *testing.T) {
	t.Parallel()

	for _, file := range []string{"release.yml", "resign.yml"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()

			src, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", file)) // #nosec G304 -- a path under this repository
			if err != nil {
				t.Fatal(err)
			}

			breaches, err := workflowBreaches(src)
			if err != nil {
				t.Fatal(err)
			}

			for _, b := range breaches {
				t.Error(b)
			}
		})
	}
}

// TestWorkflowBreachesFindsEachChange proves the check on a small workflow
// that passes, changed in one way at a time.
func TestWorkflowBreachesFindsEachChange(t *testing.T) {
	t.Parallel()

	const good = `permissions:
  contents: read
jobs:
  release:
    runs-on: ubuntu-24.04
    permissions:
      contents: write
    steps:
      - name: Checkout
        uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7
      - name: Install
        run: bash scripts/ci/install-release-tools.sh "$RUNNER_TEMP/tools" go
      - name: Verify
        run: |
          go mod download
          go mod verify
      - name: Build
        run: go run ./scripts/release-sign check
`

	breaches, err := workflowBreaches([]byte(good))
	if err != nil || len(breaches) != 0 {
		t.Fatalf("the good workflow: %v, %v", breaches, err)
	}

	const verify = "      - name: Verify\n"

	for _, c := range []struct{ name, old, replacement string }{
		{"another runner", "ubuntu-24.04", "self-hosted"},
		{"a list of runner labels", "ubuntu-24.04", "[ubuntu-24.04, large]"},
		{"a container", "    steps:\n", "    container: golang:1\n    steps:\n"},
		{"a service", "    steps:\n", "    services:\n      db:\n        image: db\n    steps:\n"},
		{"a wider token for the workflow", "  contents: read\n", "  contents: read\n  packages: write\n"},
		{"no token limit for the workflow", "permissions:\n  contents: read\n", ""},
		{"a wider token for a job", "      contents: write\n", "      contents: write\n      id-token: write\n"},
		{"an action at a tag", "checkout@3d3c42e5aac5ba805825da76410c181273ba90b1", "checkout@v7"},
		{"a cache action", verify, "      - uses: actions/cache@3d3c42e5aac5ba805825da76410c181273ba90b1\n" + verify},
		{"a build cache for a job", "    steps:\n", "    env:\n      GOCACHE: /srv/build\n    steps:\n"},
		{"a module cache for the workflow", "jobs:\n", "env:\n  GOMODCACHE: /srv/mod\njobs:\n"},
		{"a module cache in a step", "        run: go run", "        env:\n          GOMODCACHE: /srv/mod\n        run: go run"},
		{"a module cache in a command", "run: go run", "run: GOMODCACHE=/srv/mod go run"},
		{"no pinned tools", "bash scripts/ci/install-release-tools.sh", "echo"},
		{"no verify", "          go mod verify\n", ""},
		{"a verify that may fail", verify, verify + "        continue-on-error: true\n"},
		{"a verify that may not run", verify, verify + "        if: false\n"},
		{"a build before the verify", verify, "      - name: Early\n        run: go vet ./...\n" + verify},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			changed := strings.Replace(good, c.old, c.replacement, 1)
			if changed == good {
				t.Fatal("the change did not apply")
			}

			breaches, err := workflowBreaches([]byte(changed))
			if err != nil {
				t.Fatal(err)
			}

			if len(breaches) == 0 {
				t.Error("the check found nothing")
			}
		})
	}
}
