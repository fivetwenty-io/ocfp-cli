// Package boshinventory reads the BOSH directors a host's Genesis
// deployment repositories hold, with each director's version and the
// deployments it runs. It reports names and versions, and for each
// deployment a Genesis environment made, the fields of that
// environment's exodus that FilterExodus keeps: what built it, when, and
// the addresses it serves. It never reports, logs, or returns a
// certificate, a client, or a credential, and it changes nothing on the
// host or on a director.
package boshinventory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// directorType is the deployment type of a repository whose environments
// are BOSH directors.
const directorType = "bosh"

// envName is the form of a Genesis environment name, the same form the job
// verbs hold a name to. It cannot start with a dash, a dot, or an
// underscore, and it holds no slash.
var envName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ErrNoDirectorRead is returned when the host holds directors and not one
// of them could be read, so the inventory would hold none of them.
var ErrNoDirectorRead = errors.New("no director could be read")

// ErrDeploymentsUnreadable is returned when the deployments directory
// cannot be listed.
var ErrDeploymentsUnreadable = errors.New("the deployments directory cannot be read")

// Inventory is the host's directors in name order. Directors is never
// null, so an inventory of no directors writes as an empty list.
type Inventory struct {
	Directors []Director `json:"directors"`
}

// Director is one BOSH director: the name of the Genesis environment that
// deploys it, the version the director reports, and its deployments in
// name order. Deployments is never null.
type Director struct {
	Name        string       `json:"name"`
	Version     string       `json:"version"`
	Deployments []Deployment `json:"deployments"`
}

// Deployment is one deployment of a director: its name, the Genesis
// environment that made it, which is empty when no environment on this
// host made it, and the fields of that environment's exodus that
// FilterExodus keeps. Exodus is left out when the deployment has no
// environment, its exodus could not be read, or no field of it is kept.
type Deployment struct {
	Name        string            `json:"name"`
	Environment string            `json:"environment"`
	Exodus      map[string]string `json:"exodus,omitempty"`
}

// exodusParallel is how many environments' exodus are read at once.
const exodusParallel = 4

// askParallel is how many services one director is asked for at once.
const askParallel = 4

// exodusBudget is how long the reads of every environment's exodus may run
// in all. An exodus not read by then is left out, and the directors and
// deployments are reported as they are.
const exodusBudget = 2 * time.Minute

// Reader reads what a director reports through Genesis.
type Reader interface {
	// Version returns the version the director that env deploys reports,
	// as BOSH prints it.
	Version(ctx context.Context, dir, env string) (string, error)
	// Deployments returns the names of the deployments that director runs.
	Deployments(ctx context.Context, dir, env string) ([]string, error)
	// Missing reports whether that director says, asked for deployment by
	// name, that it holds none. Any other answer, and none, is false.
	Missing(ctx context.Context, dir, env, deployment string) bool
}

// Options are what Read reads from: the directory of the deployment
// repositories, and the reader that asks each director.
type Options struct {
	DeploymentsDir string
	Reader         Reader
	// Skipped is called with the name of each director that could not be
	// read. It may be nil.
	Skipped func(env string)
	// Pending reports whether the director that env, in the repository at
	// dir, deploys is not there to read yet, as while it is first built.
	// Read leaves such a director out without asking it or counting it.
	// It may be nil.
	Pending func(dir, env string) bool
	// Services are the deployment types of the services that a director
	// deploys for its own environment name. One with an env file under
	// DeploymentsDir that the director's list leaves out is asked for by
	// name, since a director lists no deployment that the login may not
	// read. A director that does not say it is missing counts as one that
	// could not be read.
	Services []string
	// Keep reports whether Read lists the environment env at all. An
	// environment it drops is never asked, is no director, and makes no
	// deployment, so a deployments directory that other blocs share never
	// has genesis run against their environments. Nil keeps every one.
	Keep func(env string) bool
}

// repoEnv is one environment of a repository: its name, the repository's
// directory, and the repository's deployment type.
type repoEnv struct {
	name string
	dir  string
	kind string
}

// Read lists the directors under o.DeploymentsDir and asks each one for its
// version and its deployments. A director is an environment of a repository
// whose deployment type is bosh, and an environment that o.Keep drops is
// none of them. A director that o.Pending names is left
// out unasked. A director that cannot be read is left out and named to
// o.Skipped, so one environment file of a director that is gone never hides
// the others. When directors were asked and none could be read, Read
// returns ErrNoDirectorRead. A deployment named <env>-<type>,
// where a repository of that type holds the environment env, belongs to
// env, and every other deployment belongs to no environment.
func Read(ctx context.Context, o Options) (Inventory, error) {
	envs, err := environments(o.DeploymentsDir)
	if err != nil {
		return Inventory{}, err
	}

	made := make(map[string]repoEnv, len(envs))

	var directors []repoEnv

	for _, e := range envs {
		if o.Keep != nil && !o.Keep(e.name) {
			continue
		}

		made[e.name+"-"+e.kind] = e

		if e.kind == directorType {
			directors = append(directors, e)
		}
	}

	inv := Inventory{Directors: []Director{}}

	read := 0

	for _, d := range directors {
		if o.Pending != nil && o.Pending(d.dir, d.name) {
			continue
		}

		read++

		got, ok := readDirector(ctx, o, d, made)
		if !ok {
			if o.Skipped != nil {
				o.Skipped(d.name)
			}

			continue
		}

		inv.Directors = append(inv.Directors, got)
	}

	if read > 0 && len(inv.Directors) == 0 {
		return Inventory{}, ErrNoDirectorRead
	}

	slices.SortFunc(inv.Directors, func(a, b Director) int { return strings.Compare(a.Name, b.Name) })

	if er, ok := o.Reader.(ExodusReader); ok {
		addExodus(ctx, er, inv, made)
	}

	return inv, nil
}

// addExodus gives each deployment of inv that an environment made the
// fields of that environment's exodus FilterExodus keeps, reading at most
// exodusParallel at once and all of them within exodusBudget. A read that
// fails, or that the budget stops, leaves only its own deployment without
// an exodus.
func addExodus(ctx context.Context, r ExodusReader, inv Inventory, made map[string]repoEnv) {
	ctx, cancel := context.WithTimeout(ctx, exodusBudget)
	defer cancel()

	slots := make(chan struct{}, exodusParallel)

	var wg sync.WaitGroup

	for i := range inv.Directors {
		deps := inv.Directors[i].Deployments
		for j := range deps {
			e, ok := made[deps[j].Name]
			if !ok || deps[j].Environment == "" {
				continue
			}

			wg.Go(func() {
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					return
				}

				defer func() { <-slots }()

				raw, err := r.Exodus(ctx, e.dir, e.name)
				if err != nil {
					return
				}

				deps[j].Exodus = FilterExodus(raw)
			})
		}
	}

	wg.Wait()
}

// readDirector asks the director that d deploys for its version and its
// deployments, and gives each deployment the environment made names for
// it. It reports false when either read fails, or when the director leaves
// one of o.Services open.
func readDirector(ctx context.Context, o Options, d repoEnv, made map[string]repoEnv) (Director, bool) {
	version, err := o.Reader.Version(ctx, d.dir, d.name)
	if err != nil {
		return Director{}, false
	}

	names, err := o.Reader.Deployments(ctx, d.dir, d.name)
	if err != nil {
		return Director{}, false
	}

	if !settled(ctx, o.Reader, d, made, o.Services, names) {
		return Director{}, false
	}

	slices.Sort(names)
	names = slices.Compact(names)

	deps := make([]Deployment, 0, len(names))
	for _, n := range names {
		deps = append(deps, Deployment{Name: n, Environment: made[n].name})
	}

	return Director{Name: d.name, Version: version, Deployments: deps}, true
}

// settled reports whether listed is the whole of what d's director holds of
// the services: each service of d's name that made has an env file for is
// either listed or missing by the director's own word. It asks once for each
// service that is not listed, and starts no more once one stays open.
func settled(ctx context.Context, r Reader, d repoEnv, made map[string]repoEnv, services, listed []string) bool {
	var (
		wg    sync.WaitGroup
		open  atomic.Bool
		slots = make(chan struct{}, askParallel)
	)

	for _, kind := range services {
		name := d.name + "-" + kind
		if _, ok := made[name]; !ok || slices.Contains(listed, name) {
			continue
		}

		slots <- struct{}{}

		if open.Load() {
			break
		}

		wg.Go(func() {
			defer func() { <-slots }()

			if !r.Missing(ctx, d.dir, d.name, name) {
				open.Store(true)
			}
		})
	}

	wg.Wait()

	return !open.Load()
}

// environments lists the Genesis environments under dir. A repository is a
// directory that holds a .genesis directory, and its type is the
// deployment_type its .genesis/config names. Its environments are the .yml
// files at its top whose name has the Genesis form and that declare that
// same name as genesis.env, which is how Genesis tells an environment from
// a file that other environments merge in. A repository whose type cannot
// be read holds no environment.
func environments(dir string) ([]repoEnv, error) {
	repos, err := os.ReadDir(dir)
	if err != nil {
		return nil, ErrDeploymentsUnreadable
	}

	var out []repoEnv

	for _, r := range repos {
		repo := filepath.Join(dir, r.Name())

		kind, ok := RepoType(repo)
		if !ok {
			continue
		}

		files, err := os.ReadDir(repo)
		if err != nil {
			continue
		}

		for _, f := range files {
			name, ok := strings.CutSuffix(f.Name(), ".yml")
			if !ok || !f.Type().IsRegular() || !envName.MatchString(name) {
				continue
			}

			if declaredEnv(filepath.Join(repo, f.Name())) != name {
				continue
			}

			out = append(out, repoEnv{name: name, dir: repo, kind: kind})
		}
	}

	return out, nil
}

// RepoType reads the deployment type of the repository at dir from its
// .genesis/config. It reports false when dir is not a repository or names
// no type of the environment-name form.
func RepoType(dir string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(dir, ".genesis", "config")) //nolint:gosec // a repository under the host's deployments directory
	if err != nil {
		return "", false
	}

	var c struct {
		DeploymentType string `yaml:"deployment_type"`
	}

	if yaml.Unmarshal(b, &c) != nil || !envName.MatchString(c.DeploymentType) {
		return "", false
	}

	return c.DeploymentType, true
}

// RepoIs reports whether dir is a deployment repository of the deployment
// type kind.
func RepoIs(dir, kind string) bool {
	got, ok := RepoType(dir)

	return ok && got == kind
}

// declaredEnv returns the genesis.env that the file at path declares, or
// an empty string when it declares none or does not read as YAML.
func declaredEnv(path string) string {
	b, err := os.ReadFile(path) //nolint:gosec // an environment file under the host's deployments directory
	if err != nil {
		return ""
	}

	var f struct {
		Genesis struct {
			Env string `yaml:"env"`
		} `yaml:"genesis"`
	}

	if yaml.Unmarshal(b, &f) != nil {
		return ""
	}

	return f.Genesis.Env
}

// Env is one environment of a repository: its name and the repository's
// directory.
type Env struct {
	Name string
	Dir  string
}

// Envs lists the environments of deployment type kind in the repositories
// under root, as Read finds them.
func Envs(root, kind string) ([]Env, error) {
	all, err := environments(root)
	if err != nil {
		return nil, err
	}

	var out []Env

	for _, e := range all {
		if e.kind == kind {
			out = append(out, Env{Name: e.name, Dir: e.dir})
		}
	}

	return out, nil
}
