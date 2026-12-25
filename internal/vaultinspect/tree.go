package vaultinspect

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// maxNames is the most folders, secrets, or keys one listing holds.
const maxNames = 2000

// Listing is what one path of a bloc's vault holds. Folders and Secrets
// are whole paths, and a path can be both. Keys are the names of the keys
// of the secret at Path itself, and Version and UpdatedAt are that
// secret's, which are zero and empty where the engine keeps no versions.
// Truncated says that a list held more names than a listing carries.
type Listing struct {
	Path      string   `json:"path"`
	Folders   []string `json:"folders"`
	Secrets   []string `json:"secrets"`
	Keys      []string `json:"keys"`
	Version   int      `json:"version"`
	UpdatedAt string   `json:"updatedAt"`
	Truncated bool     `json:"truncated"`
}

// Tree lists what path holds in bloc's vault, and the bloc's own roots
// that hold anything when path is empty. A path that isn't the bloc's own
// is refused before anything is read. A vault that has not answered by the
// time ctx ends is unreachable, since a part of a listing would read as the
// whole of it.
func Tree(ctx context.Context, r Reader, bloc, path string) (Listing, error) {
	r = within{ctx: ctx, r: r}

	if path == "" {
		return treeRoots(r, bloc)
	}

	if !plainPath(path) {
		return Listing{}, &Error{Code: CodePathInvalid}
	}

	if !own(bloc, path) {
		return Listing{}, &Error{Code: CodePathOutside}
	}

	out := Listing{Path: path, Keys: []string{}}

	names, err := r.List(path)
	if err != nil {
		return Listing{}, readError(path, err)
	}

	out.add(path, names)

	keys, found, err := keyNames(r, path)
	if err != nil {
		return Listing{}, err
	}

	if !found && len(names) == 0 {
		return Listing{}, &Error{Code: CodePathUnknown, Path: path}
	}

	if found {
		out.Keys = keys

		v, err := r.Version(path)
		if err != nil {
			return Listing{}, readError(path, err)
		}

		out.Version = v.Number
		if !v.UpdatedAt.IsZero() {
			out.UpdatedAt = v.UpdatedAt.UTC().Format(time.RFC3339)
		}
	}

	out.bound()

	return out, nil
}

// treeRoots lists the bloc's own roots that hold anything, as folders and
// secrets. A root the token may not read is among the folders, and a
// listing of it says that it was refused.
func treeRoots(r Reader, bloc string) (Listing, error) {
	all, err := roots(r, bloc)
	if err != nil {
		return Listing{}, err
	}

	out := Listing{Folders: []string{}, Secrets: []string{}, Keys: []string{}}

	for _, p := range all {
		names, err := r.List(p)
		if err != nil {
			if e := readError(p, err); e.Code != CodeDenied {
				return Listing{}, e
			}

			out.Folders = append(out.Folders, p)

			continue
		}

		if len(names) > 0 {
			out.Folders = append(out.Folders, p)
		}

		_, found, err := keyNames(r, p)
		if err != nil {
			return Listing{}, err
		}

		if found {
			out.Secrets = append(out.Secrets, p)
		}
	}

	out.bound()

	return out, nil
}

// add puts each name under path among the folders or the secrets. A name
// that no later listing could ask for is left out, and the listing says
// that it is not whole.
func (l *Listing) add(path string, names []string) {
	l.Folders, l.Secrets = []string{}, []string{}

	for _, n := range names {
		p := path + "/" + strings.TrimSuffix(n, "/")

		switch {
		case unsealKeys(p):
		case !plainPath(p):
			l.Truncated = true
		case strings.HasSuffix(n, "/"):
			l.Folders = append(l.Folders, p)
		default:
			l.Secrets = append(l.Secrets, p)
		}
	}

	slices.Sort(l.Folders)
	slices.Sort(l.Secrets)
}

// bound cuts each list of the listing to maxNames.
func (l *Listing) bound() {
	for _, names := range []*[]string{&l.Folders, &l.Secrets, &l.Keys} {
		if len(*names) > maxNames {
			*names = (*names)[:maxNames]
			l.Truncated = true
		}
	}
}

// keyNames returns the names of the keys of the secret at path, in sorted
// order, and whether path holds a secret. The values it reads with them
// go no further than this function.
func keyNames(r Reader, path string) ([]string, bool, error) {
	data, err := r.GetAll(path)

	switch {
	case errors.Is(err, vault.ErrSecretNotFound):
		return nil, false, nil
	case err != nil:
		return nil, false, readError(path, err)
	case vault.DeletedVersion(data):
		return nil, false, nil
	}

	return slices.Sorted(maps.Keys(data)), true, nil
}
