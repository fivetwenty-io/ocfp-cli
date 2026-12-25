// Package vaultinspect describes what a bloc's vault holds without its
// values. Certificates reads every certificate the bloc's own paths hold
// and states its public facts, and Tree lists one path at a time, as the
// names of the folders, secrets, and keys there.
//
// A vault gives a secret's values with its key names, so both read values
// into memory. Neither returns, logs, or puts in an error any value it
// read. What leaves the package is paths, key names, version numbers,
// times, and the facts an X.509 certificate publishes.
//
// Shares is the one exception. It gives the unseal shares that the
// migration encrypted to the people who hold them, and only after it has
// checked that each one is encrypted.
package vaultinspect

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hashicorp/vault/api"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// Reader is what the package reads a vault through. vault.Safe is one.
type Reader interface {
	// GetAll reads every key at path, and fails with
	// vault.ErrSecretNotFound when path holds no secret.
	GetAll(path string) (map[string]any, error)

	// List lists the names under path, where a name that ends in a slash
	// holds more paths.
	List(path string) ([]string, error)

	// Version reads the current version of the secret at path. It is the
	// zero Version where the engine keeps none.
	Version(path string) (vault.SecretVersion, error)
}

// Code names why a read failed. It is all a caller needs to print.
type Code string

// The codes of a read that failed.
const (
	// CodeAccessMissing is a host with no vault target or token for the
	// bloc.
	CodeAccessMissing Code = "VAULT_ACCESS_MISSING"
	// CodeSealed is a vault that is sealed or not initialized.
	CodeSealed Code = "VAULT_SEALED"
	// CodeDenied is a path the host's token may not read.
	CodeDenied Code = "VAULT_READ_DENIED"
	// CodeUnreachable is a vault that did not answer.
	CodeUnreachable Code = "VAULT_UNREACHABLE"
	// CodeReadFailed is any other failure of a read.
	CodeReadFailed Code = "VAULT_READ_FAILED"
	// CodePathInvalid is a path that isn't a plain vault path.
	CodePathInvalid Code = "VAULT_PATH_INVALID"
	// CodePathOutside is a path that isn't one of the bloc's own.
	CodePathOutside Code = "VAULT_PATH_OUTSIDE_BLOC"
	// CodePathUnknown is a path that holds nothing.
	CodePathUnknown Code = "VAULT_PATH_UNKNOWN"
)

// Error is a read that failed. It names the code and the path, and it
// never carries the vault's own text.
type Error struct {
	Code Code
	Path string
}

// Error returns the code and the path.
func (e *Error) Error() string {
	if e.Path == "" {
		return string(e.Code)
	}

	return fmt.Sprintf("%s at %q", e.Code, e.Path)
}

// readError names why a read of path failed with err.
func readError(path string, err error) *Error {
	var (
		resp *api.ResponseError
		lost net.Error
	)

	switch {
	case errors.As(err, &lost):
		return &Error{Code: CodeUnreachable, Path: path}
	case !errors.As(err, &resp):
		return &Error{Code: CodeReadFailed, Path: path}
	case resp.StatusCode == http.StatusServiceUnavailable, resp.StatusCode == http.StatusNotImplemented:
		return &Error{Code: CodeSealed, Path: path}
	case resp.StatusCode == http.StatusForbidden:
		return &Error{Code: CodeDenied, Path: path}
	}

	return &Error{Code: CodeReadFailed, Path: path}
}

// The mounts and prefixes that hold a bloc's paths.
const (
	configPrefix = "secret/config/"
	ocfpPrefix   = "secret/ocfp/"
	exodusPrefix = "secret/exodus"
)

// maxPath is the most bytes of a path that Tree takes.
const maxPath = 512

// planes are the names of the bloc's two planes, which its Genesis
// environments are named under.
func planes(bloc string) []string {
	return []string{bloc + blocenv.MgmtSuffix, bloc + blocenv.OCFSuffix}
}

// ownEnv reports whether env is one of the bloc's own Genesis
// environments: a plane, or an environment named under one.
func ownEnv(bloc, env string) bool {
	return slices.ContainsFunc(planes(bloc), func(p string) bool {
		return env == p || strings.HasPrefix(env, p+"-")
	})
}

// kitRoots are where Genesis keeps the kits' secrets of the bloc's
// environments by default: the environment's name with each dash a slash.
// An environment that sets a secrets path of its own is not followed.
//
// The slashes put a bloc such as config-lab among the config of the bloc
// lab, so a bloc has none where its kits would sit among paths that aren't
// its own.
func kitRoots(bloc string) []string {
	var out []string

	for _, p := range planes(bloc) {
		if root := "secret/" + strings.ReplaceAll(p, "-", "/"); !sharedRoot(root) {
			out = append(out, root)
		}
	}

	return out
}

// sharedRoot reports whether root, a plane's kit root, is among paths that
// aren't its bloc's own. All of config and exodus is. Under ocfp, a bloc
// keeps its CA and its artifacts at names of their own, so the kits of
// ocfp-lab at secret/ocfp/lab/mgmt meet nothing of the bloc lab's. Two
// places there do hold what others keep: the root of a bloc named ocfp,
// which is where a bloc named mgmt or ocf keeps its CA, and the database
// secrets that every AWS bloc keeps by plane and region.
func sharedRoot(root string) bool {
	if strings.HasPrefix(root, configPrefix) || strings.HasPrefix(root, exodusPrefix+"/") {
		return true
	}

	for _, suffix := range []string{blocenv.MgmtSuffix, blocenv.OCFSuffix} {
		plane := strings.TrimPrefix(suffix, "-")
		if root == ocfpPrefix+plane || strings.HasPrefix(root+"/", ocfpPrefix+"aws/"+plane+"/") {
			return true
		}
	}

	return false
}

// fixedRoots are the bloc's own paths, but for its exodus: its config
// tree, its internal CA with that CA's public half, and its kits' secrets.
func fixedRoots(bloc string) []string {
	return append([]string{configPrefix + bloc, ocfpPrefix + bloc + "/ca", ocfpPrefix + bloc + "/ca-public"}, kitRoots(bloc)...)
}

// unsealKeys reports whether path is where a vault kit keeps the unseal keys
// of the vault it deploys, or is under it. Nothing here reads or names
// what is there.
func unsealKeys(path string) bool {
	return strings.Contains(path+"/", "/vault/seal/")
}

// own reports whether path is one of the bloc's own that may be read.
func own(bloc, path string) bool {
	if unsealKeys(path) {
		return false
	}

	for _, r := range fixedRoots(bloc) {
		if path == r || strings.HasPrefix(path, r+"/") {
			return true
		}
	}

	env, ok := strings.CutPrefix(path, exodusPrefix+"/")
	if !ok {
		return false
	}

	env, _, _ = strings.Cut(env, "/")

	return ownEnv(bloc, env)
}

// plainPath reports whether path is a path of plain names, with none that
// the vault's API would read as anything else.
func plainPath(path string) bool {
	if path == "" || len(path) > maxPath || !utf8.ValidString(path) || strings.ContainsAny(path, `?#%\`) ||
		strings.ContainsFunc(path, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return false
	}

	for _, name := range strings.Split(path, "/") {
		if name == "" || name == "." || name == ".." {
			return false
		}
	}

	return true
}

// roots returns the bloc's fixed roots and the exodus of each of its
// environments, in sorted order. A root that holds nothing is among them.
func roots(r Reader, bloc string) ([]string, error) {
	names, err := r.List(exodusPrefix)
	if err != nil {
		return nil, readError(exodusPrefix, err)
	}

	out := fixedRoots(bloc)

	for _, n := range names {
		n = strings.Trim(n, "/")
		if p := exodusPrefix + "/" + n; ownEnv(bloc, n) && plainPath(p) {
			out = append(out, p)
		}
	}

	out = slices.DeleteFunc(out, unsealKeys)

	slices.Sort(out)

	return slices.Compact(out), nil
}
