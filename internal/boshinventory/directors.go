package boshinventory

import (
	"slices"
	"strings"
)

// DirectorEnv is one Genesis environment that deploys a BOSH director: its
// name, and the directory of the repository that holds it.
type DirectorEnv struct {
	Name string
	Dir  string
}

// DirectorEnvs lists the director environments under dir in name order. A
// director is an environment of a repository whose deployment type is
// bosh, as Read counts one, and an environment that keep drops is none of
// them. A nil keep keeps every one. It reads only the files under dir and
// asks no director.
func DirectorEnvs(dir string, keep func(env string) bool) ([]DirectorEnv, error) {
	envs, err := environments(dir)
	if err != nil {
		return nil, err
	}

	var out []DirectorEnv

	for _, e := range envs {
		if e.kind != directorType || (keep != nil && !keep(e.name)) {
			continue
		}

		out = append(out, DirectorEnv{Name: e.name, Dir: e.dir})
	}

	slices.SortFunc(out, func(a, b DirectorEnv) int { return strings.Compare(a.Name, b.Name) })

	return out, nil
}
