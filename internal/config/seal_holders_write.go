package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
// share order. Only the two values' own bytes change, with the deployments
// block or the entry added when the bloc has none, and a file that cannot
// be changed that way is refused and left alone. It is left alone too when
// it already holds the same list and threshold. It reports whether it
// changed the file. The caller holds the lock of the file's writers.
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

	err = checkDeploymentEntry(file, root, backend)
	if err != nil {
		return false, err
	}

	// An added key goes first in its block, so the threshold leads here and
	// the holders end up above it.
	entry := []string{"deployments", backend}

	changed, err := writeBlocValues(cfg, data, []BlocEdit{
		{Path: append(slices.Clone(entry), SealThresholdKey), Value: threshold, Remove: false},
		{Path: append(slices.Clone(entry), SealHoldersKey), Value: paths, Remove: false},
	})
	if err != nil {
		return false, err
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

// checkDeploymentEntry refuses a backend entry under root's deployments
// that is not a mapping, such as a bare mode, which has no room for the
// holders.
func checkDeploymentEntry(file *ast.File, root, backend string) error {
	deployments := root + ".deployments"
	entry := deployments + "." + backend

	for _, p := range []string{deployments, entry} {
		held, err := yamlPathExists(file, p)
		if err != nil || !held {
			return err
		}
	}

	path, err := yaml.PathString(entry)
	if err != nil {
		return fmt.Errorf("address %s: %w", entry, err)
	}

	node, err := path.FilterFile(file)
	if err != nil {
		return fmt.Errorf("read %s: %w", entry, err)
	}

	if _, ok := node.(*ast.MappingNode); !ok {
		return fmt.Errorf("%w: deployments.%s", ErrDeploymentEntryNotMap, backend)
	}

	return nil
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
