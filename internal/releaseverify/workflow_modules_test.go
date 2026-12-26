package releaseverify

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

// releaseWorkflow is the part of a workflow file that decides which Go
// modules and compiled packages its jobs build from.
type releaseWorkflow struct {
	Env  map[string]string     `yaml:"env"`
	Jobs map[string]releaseJob `yaml:"jobs"`
}

type releaseJob struct {
	Container struct {
		Volumes []string `yaml:"volumes"`
		Options string   `yaml:"options"`
	} `yaml:"container"`
	Env   map[string]string `yaml:"env"`
	Steps []releaseStep     `yaml:"steps"`
}

type releaseStep struct {
	Name            string            `yaml:"name"`
	Uses            string            `yaml:"uses"`
	If              string            `yaml:"if"`
	ContinueOnError any               `yaml:"continue-on-error"`
	Run             string            `yaml:"run"`
	Env             map[string]string `yaml:"env"`
}

// verifyModules is the whole run block of the step that fills the empty
// module cache and checks it. go mod verify skips a module that is not
// downloaded yet, so the download comes first.
const verifyModules = "go mod download\ngo mod verify"

// containerCache is the build cache's directory. It is on the container's
// own filesystem, which starts empty in every job. HOME is not, because
// the runner mounts it from the host.
const containerCache = "/tmp/go-build"

// buildsCode reports whether a step compiles or runs this module's code.
func (s releaseStep) buildsCode() bool {
	for _, tool := range []string{"go run", "go build", "go test", "go vet", "go install", "release-with-notary-retry.sh"} {
		if strings.Contains(s.Run, tool) {
			return true
		}
	}

	return false
}

// moduleBreaches returns every way in which a job of the workflow could
// build from Go files that an earlier run left on the runner.
func moduleBreaches(src []byte) ([]string, error) {
	var w releaseWorkflow

	err := yaml.Unmarshal(src, &w)
	if err != nil {
		return nil, err
	}

	var out []string

	if len(w.Jobs) == 0 {
		out = append(out, "the workflow has no jobs")
	}

	if _, ok := w.Env["GOMODCACHE"]; ok {
		out = append(out, "the workflow moves the module cache")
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

	if len(j.Container.Volumes) > 0 || j.Container.Options != "" {
		out = append(out, "mounts a directory of the runner or sets container options")
	}

	if j.Env["GOCACHE"] != containerCache {
		out = append(out, "does not keep its build cache in "+containerCache)
	}

	if _, ok := j.Env["GOMODCACHE"]; ok {
		out = append(out, "moves the module cache")
	}

	verified := false

	for _, s := range j.Steps {
		if strings.TrimSpace(s.Run) == verifyModules && s.If == "" && s.ContinueOnError == nil && len(s.Env) == 0 {
			verified = true
		}

		if s.buildsCode() && !verified {
			out = append(out, "builds code in the step "+s.Name+" before it verifies the modules")
		}

		for _, v := range []string{"GOCACHE", "GOMODCACHE"} {
			if _, ok := s.Env[v]; ok || strings.Contains(s.Run, v) {
				out = append(out, "moves a Go cache in the step "+s.Name)
			}
		}
	}

	if !verified {
		out = append(out, "never verifies the modules")
	}

	return out
}

// TestReleaseWorkflowsBuildFromTheirOwnModules checks that no job of the
// two workflows that hold the release signing key shares a Go cache with
// another run. go does not check a module again once it is unpacked, so a
// release downloads and verifies its own.
func TestReleaseWorkflowsBuildFromTheirOwnModules(t *testing.T) {
	t.Parallel()

	for _, file := range []string{"release.yml", "resign.yml"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()

			src, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", file)) // #nosec G304 -- a path under this repository
			if err != nil {
				t.Fatal(err)
			}

			breaches, err := moduleBreaches(src)
			if err != nil {
				t.Fatal(err)
			}

			for _, b := range breaches {
				t.Error(b)
			}
		})
	}
}

// TestModuleBreachesFindsEachChange proves the check on a small workflow
// that passes, changed in one way at a time.
func TestModuleBreachesFindsEachChange(t *testing.T) {
	t.Parallel()

	const good = `jobs:
  release:
    container:
      image: golang:1
    env:
      GOCACHE: /tmp/go-build
    steps:
      - name: Verify
        run: |
          go mod download
          go mod verify
      - name: Build
        run: go run ./scripts/release-sign check
`

	breaches, err := moduleBreaches([]byte(good))
	if err != nil || len(breaches) != 0 {
		t.Fatalf("the good workflow: %v, %v", breaches, err)
	}

	for _, c := range []struct{ name, old, replacement string }{
		{"a mounted module cache", "      image: golang:1\n", "      image: golang:1\n      volumes:\n        - /srv/go:/go\n"},
		{"a mount through the options", "      image: golang:1\n", "      image: golang:1\n      options: -v /srv/go:/go\n"},
		{"another build cache", "/tmp/go-build", "/root/.cache/go-build"},
		{"no build cache of its own", "      GOCACHE: /tmp/go-build\n", "      OTHER: value\n"},
		{"another module cache", "      GOCACHE: /tmp/go-build\n", "      GOCACHE: /tmp/go-build\n      GOMODCACHE: /srv/mod\n"},
		{"a module cache for the workflow", "jobs:\n", "env:\n  GOMODCACHE: /srv/mod\njobs:\n"},
		{"a module cache in a step", "        run: go run", "        env:\n          GOMODCACHE: /srv/mod\n        run: go run"},
		{"no verify", "          go mod verify\n", ""},
		{"a verify that may fail", "      - name: Verify\n", "      - name: Verify\n        continue-on-error: true\n"},
		{"a verify that may not run", "      - name: Verify\n", "      - name: Verify\n        if: false\n"},
		{"a build before the verify", "    steps:\n", "    steps:\n      - name: Early\n        run: go vet ./...\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			changed := strings.Replace(good, c.old, c.replacement, 1)
			if changed == good {
				t.Fatal("the change did not apply")
			}

			breaches, err := moduleBreaches([]byte(changed))
			if err != nil {
				t.Fatal(err)
			}

			if len(breaches) == 0 {
				t.Error("the check found nothing")
			}
		})
	}
}
