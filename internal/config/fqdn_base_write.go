package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
)

// ErrNoSourcePath is returned when a bloc config that never came from a file
// is asked to write to one.
var ErrNoSourcePath = errors.New("the bloc config has no source file to write")

// ErrInvalidFQDNBase is returned for a base domain that is not lowercase DNS
// labels joined by dots.
var ErrInvalidFQDNBase = errors.New("invalid fqdns base domain")

// fqdnLabel is one DNS label: lowercase letters, digits, and inner hyphens.
var fqdnLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`) //nolint:gochecknoglobals // a compiled constant

// maxFQDNLen and maxFQDNLabelLen are the DNS limits on a name and a label.
const (
	maxFQDNLen      = 253
	maxFQDNLabelLen = 63
)

// ValidateFQDNBase refuses a base domain that is not at least two lowercase
// DNS labels joined by dots. A label holds letters, digits, and inner
// hyphens, and no label is over 63 characters nor the name over 253.
func ValidateFQDNBase(base string) error {
	labels := strings.Split(base, ".")

	bad := len(base) > maxFQDNLen || len(labels) < 2
	for _, l := range labels {
		bad = bad || len(l) > maxFQDNLabelLen || !fqdnLabel.MatchString(l)
	}

	if bad {
		return fmt.Errorf("%w %q: want lowercase DNS labels joined by dots, such as example.com", ErrInvalidFQDNBase, shortBase(base))
	}

	return nil
}

// shortBase cuts a base for a message, and escapes what a log line cannot hold.
func shortBase(base string) string {
	const most = 80

	if len(base) > most {
		base = base[:most] + "..."
	}

	return strings.NewReplacer("\n", `\n`, "\r", `\r`).Replace(base)
}

// SetFQDNBase records base as fqdns.base of cfg's bloc in the file cfg was
// loaded from, and in cfg itself. The bloc is either an entry of the file's
// blocs: map or the whole of a flat file. The rewrite keeps the file's
// comments and every other key, and it leaves the file alone when it already
// names base.
func SetFQDNBase(cfg *Config, base string) error {
	err := ValidateFQDNBase(base)
	if err != nil {
		return err
	}

	if cfg.SourcePath == "" {
		return ErrNoSourcePath
	}

	data, err := os.ReadFile(cfg.SourcePath)
	if err != nil {
		return fmt.Errorf("read %s: %w", cfg.SourcePath, err)
	}

	file, err := parser.ParseBytes(data, parser.ParseComments)
	if err != nil {
		return fmt.Errorf("parse %s: %w", cfg.SourcePath, err)
	}

	root, err := blocYAMLPath(file, cfg.Name, cfg.SourcePath)
	if err != nil {
		return err
	}

	held, err := yamlPathExists(file, root+".fqdns.base")
	if err != nil {
		return err
	}

	if !held || fileBase(file, root) != base {
		err = editFQDNBase(file, root, base, held)
		if err != nil {
			return err
		}

		err = writeFileAtomic(cfg.SourcePath, []byte(file.String()+"\n"))
		if err != nil {
			return err
		}

		dropCachedConfigs(cfg.SourcePath)
	}

	if cfg.FQDNs == nil {
		cfg.FQDNs = &FQDNConfig{} //nolint:exhaustruct // only the base is known
	}

	cfg.FQDNs.Base = base

	return nil
}

// blocYAMLName is the shape of a bloc name that a YAML path can address.
var blocYAMLName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`) //nolint:gochecknoglobals // a compiled constant

// blocYAMLPath is the YAML path of the bloc's mapping in file.
func blocYAMLPath(file *ast.File, bloc, source string) (string, error) {
	if !blocYAMLName.MatchString(bloc) {
		return "", ErrBlocNotFound(bloc, source)
	}

	inMap := "$.blocs." + bloc

	ok, err := yamlPathExists(file, inMap)
	if err != nil {
		return "", err
	}

	if ok {
		return inMap, nil
	}

	flat, err := yamlPathExists(file, "$.name")
	if err != nil {
		return "", err
	}

	if flat && fileScalar(file, "$.name") == bloc {
		return "$", nil
	}

	return "", ErrBlocNotFound(bloc, source)
}

// editFQDNBase sets fqdns.base under root, adding the fqdns block when the
// bloc has none.
func editFQDNBase(file *ast.File, root, base string, held bool) error {
	var (
		target *yaml.Path
		src    string
		err    error
		verb   = "merge"
	)

	switch {
	case held:
		target, err = yaml.PathString(root + ".fqdns.base")
		src, verb = base, "replace"
	default:
		var block bool

		block, err = yamlPathExists(file, root+".fqdns")
		if err == nil && block {
			target, err = yaml.PathString(root + ".fqdns")
			src = "base: " + base
		} else if err == nil {
			target, err = yaml.PathString(root)
			src = "fqdns:\n  base: " + base
		}
	}

	if err != nil {
		return fmt.Errorf("address %s: %w", root, err)
	}

	if verb == "replace" {
		err = target.ReplaceWithReader(file, strings.NewReader(src))
	} else {
		err = target.MergeFromReader(file, strings.NewReader(src))
	}

	if err != nil {
		return fmt.Errorf("%s fqdns.base into the bloc config: %w", verb, err)
	}

	return nil
}

// yamlPathExists reports whether file holds a node at the YAML path p.
func yamlPathExists(file *ast.File, p string) (bool, error) {
	path, err := yaml.PathString(p)
	if err != nil {
		return false, fmt.Errorf("address %s: %w", p, err)
	}

	node, err := path.FilterFile(file)
	if err != nil || node == nil {
		return false, nil //nolint:nilerr // a path the file lacks is the answer, not a failure
	}

	return true, nil
}

// fileScalar is the scalar at p, or "" when p is not one.
func fileScalar(file *ast.File, p string) string {
	path, err := yaml.PathString(p)
	if err != nil {
		return ""
	}

	node, err := path.FilterFile(file)
	if err != nil || node == nil {
		return ""
	}

	return strings.Trim(strings.TrimSpace(node.String()), `"'`)
}

// fileBase is the base the file holds under root.
func fileBase(file *ast.File, root string) string {
	return fileScalar(file, root+".fqdns.base")
}

// writeFileAtomic replaces path with data through a temporary file in the
// same directory, keeping the file's mode.
func writeFileAtomic(path string, data []byte) error {
	mode := os.FileMode(0o600)

	st, err := os.Stat(path)
	if err == nil {
		mode = st.Mode().Perm()
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("stage the rewrite of %s: %w", path, err)
	}

	defer func() { _ = os.Remove(tmp.Name()) }()

	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(mode)
	}

	if err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}

	if err != nil {
		return fmt.Errorf("stage the rewrite of %s: %w", path, err)
	}

	err = os.Rename(tmp.Name(), path)
	if err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}

	return nil
}

// dropCachedConfigs forgets the configs cached from path, so the next load
// reads what was just written.
func dropCachedConfigs(path string) {
	configMutex.Lock()
	defer configMutex.Unlock()

	for key, c := range cachedConfigs {
		if c.filePath == path {
			delete(cachedConfigs, key)
		}
	}
}
