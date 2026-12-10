package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
)

// The keys, in the bloc config's entry for its secrets backend, that name
// the unseal share holders. SealHoldersKey lists the holders' public key
// files in share order, and SealThresholdKey says how many shares unseal
// the vault.
const (
	SealHoldersKey   = "seal_holders"
	SealThresholdKey = "seal_threshold"
)

// ErrDeploymentEntryNotMap is returned when the secrets backend's entry
// under deployments is a scalar mode, which has no room for the holders.
var ErrDeploymentEntryNotMap = errors.New("the secrets backend's deployments entry is not a mapping")

// ErrInvalidSealHolders is returned for a holder list or threshold that
// the bloc config cannot hold.
var ErrInvalidSealHolders = errors.New("invalid seal holders")

// SetSealHolders records paths as the seal holders of cfg's bloc, and
// threshold as its seal threshold, in the entry for the bloc's secrets
// backend under deployments, in the file cfg was loaded from and in cfg
// itself. Each path is an absolute path of a holder's public key file, in
// share order. The rewrite keeps the file's comments and every other key,
// adds the deployments block or the entry when the bloc has none, and
// leaves the file alone when it already holds the same list and
// threshold. It reports whether it changed the file.
func SetSealHolders(cfg *Config, paths []string, threshold int) (bool, error) {
	err := checkSealHolders(paths, threshold)
	if err != nil {
		return false, err
	}

	if cfg.SourcePath == "" {
		return false, ErrNoSourcePath
	}

	data, err := os.ReadFile(cfg.SourcePath)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", cfg.SourcePath, err)
	}

	file, err := parser.ParseBytes(data, parser.ParseComments)
	if err != nil {
		return false, fmt.Errorf("parse %s: %w", cfg.SourcePath, err)
	}

	root, err := blocYAMLPath(file, cfg.Name, cfg.SourcePath)
	if err != nil {
		return false, err
	}

	backend := cfg.SecretsBackendName()

	changed, err := editSealHolders(file, root, backend, paths, threshold)
	if err != nil {
		return false, err
	}

	if changed {
		err = writeFileAtomic(cfg.SourcePath, []byte(file.String()+"\n"))
		if err != nil {
			return false, err
		}

		dropCachedConfigs(cfg.SourcePath)
	}

	recordSealHolders(cfg, backend, paths, threshold)

	return changed, nil
}

// checkSealHolders refuses an empty list, a path that is not absolute,
// and a threshold that is not between one and the number of holders.
func checkSealHolders(paths []string, threshold int) error {
	if len(paths) == 0 {
		return fmt.Errorf("%w: no holders", ErrInvalidSealHolders)
	}

	for i, p := range paths {
		if p == "" || !filepath.IsAbs(p) || strings.ContainsAny(p, "\n\r") {
			return fmt.Errorf("%w: holder %d's key file is not an absolute path", ErrInvalidSealHolders, i+1)
		}
	}

	if threshold < 1 || threshold > len(paths) {
		return fmt.Errorf("%w: threshold %d is not between 1 and the %d holders", ErrInvalidSealHolders, threshold, len(paths))
	}

	return nil
}

// editSealHolders sets the holders and threshold under the backend's entry
// of root's deployments, adding the block or the entry the bloc lacks. It
// reports whether it changed file.
func editSealHolders(file *ast.File, root, backend string, paths []string, threshold int) (bool, error) {
	list, err := json.Marshal(paths)
	if err != nil {
		return false, fmt.Errorf("encode the holders: %w", err)
	}

	pair := SealHoldersKey + ": " + string(list) + "\n" + SealThresholdKey + ": " + strconv.Itoa(threshold)
	deployments := root + ".deployments"
	entry := deployments + "." + backend

	hasDeployments, err := yamlPathExists(file, deployments)
	if err != nil {
		return false, err
	}

	hasEntry := false
	if hasDeployments {
		hasEntry, err = yamlPathExists(file, entry)
		if err != nil {
			return false, err
		}
	}

	switch {
	case !hasDeployments:
		return true, mergeAt(file, root, "deployments:\n  "+backend+":\n    "+strings.ReplaceAll(pair, "\n", "\n    "))
	case !hasEntry:
		return true, mergeAt(file, deployments, backend+":\n  "+strings.ReplaceAll(pair, "\n", "\n  "))
	}

	node, err := nodeAt(file, entry)
	if err != nil {
		return false, err
	}

	if _, ok := node.(*ast.MappingNode); !ok {
		return false, fmt.Errorf("%w: deployments.%s", ErrDeploymentEntryNotMap, backend)
	}

	changed := false

	for _, kv := range [][2]string{{SealHoldersKey, string(list)}, {SealThresholdKey, strconv.Itoa(threshold)}} {
		c, err := setEntryKey(file, entry, kv[0], kv[1])
		if err != nil {
			return false, err
		}

		changed = changed || c
	}

	return changed, nil
}

// setEntryKey sets key under entry to the YAML value src, replacing the
// value it holds or adding the key. It reports whether the file changed.
func setEntryKey(file *ast.File, entry, key, src string) (bool, error) {
	at := entry + "." + key

	held, err := yamlPathExists(file, at)
	if err != nil {
		return false, err
	}

	if !held {
		return true, mergeAt(file, entry, key+": "+src)
	}

	node, err := nodeAt(file, at)
	if err != nil {
		return false, err
	}

	if sameYAMLValue(node.String(), src) {
		return false, nil
	}

	target, err := yaml.PathString(at)
	if err != nil {
		return false, fmt.Errorf("address %s: %w", at, err)
	}

	err = target.ReplaceWithReader(file, strings.NewReader(src))
	if err != nil {
		return false, fmt.Errorf("replace %s in the bloc config: %w", key, err)
	}

	return true, nil
}

// sameYAMLValue reports whether the YAML text held and the YAML text want
// read as the same value.
func sameYAMLValue(held, want string) bool {
	var a, b any

	if yaml.Unmarshal([]byte(held), &a) != nil || yaml.Unmarshal([]byte(want), &b) != nil {
		return false
	}

	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)

	return errA == nil && errB == nil && string(x) == string(y)
}

// mergeAt merges the YAML mapping src into the mapping at p.
func mergeAt(file *ast.File, p, src string) error {
	target, err := yaml.PathString(p)
	if err != nil {
		return fmt.Errorf("address %s: %w", p, err)
	}

	err = target.MergeFromReader(file, strings.NewReader(src))
	if err != nil {
		return fmt.Errorf("merge into %s of the bloc config: %w", p, err)
	}

	return nil
}

// nodeAt is the node at the YAML path p.
func nodeAt(file *ast.File, p string) (ast.Node, error) {
	path, err := yaml.PathString(p)
	if err != nil {
		return nil, fmt.Errorf("address %s: %w", p, err)
	}

	node, err := path.FilterFile(file)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}

	return node, nil
}

// recordSealHolders sets the holders and threshold in cfg's entry for the
// backend, as a load of the rewritten file would.
func recordSealHolders(cfg *Config, backend string, paths []string, threshold int) {
	if cfg.Deployments == nil {
		cfg.Deployments = NewDeploymentSettings("", nil)
	}

	e := cfg.Deployments.Entries[backend]
	if e == nil {
		e = &DeploymentEntry{Mode: "", Raw: map[string]any{}}
		cfg.Deployments.Entries[backend] = e
	}

	if e.Raw == nil {
		e.Raw = map[string]any{}
	}

	list := make([]any, 0, len(paths))
	for _, p := range paths {
		list = append(list, p)
	}

	e.Raw[SealHoldersKey] = list
	e.Raw[SealThresholdKey] = uint64(threshold) //nolint:gosec // checked to be at least one
}
