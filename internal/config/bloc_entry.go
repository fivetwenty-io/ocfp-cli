package config

import (
	"errors"
	"fmt"
)

// ErrBlocFileUnreadable is returned for a config file that cannot be read or
// parsed. The cause is left out, because a parse error quotes the file's own
// lines, which may hold a secret.
var ErrBlocFileUnreadable = errors.New("cannot read the config file; check on the bastion that it is readable and valid YAML")

// blocDefaultKeys are the top-level settings the loader merges into a bloc.
var blocDefaultKeys = []string{"cloudflare", "ingress", "pve", "tailscale"}

// ReadBlocEntry reads blocName's own entry under blocs: from configFile, or
// from the host's config file when configFile is empty. The entry is the
// parsed values, with no comment and nothing merged into it. It also names,
// in order, the top-level settings in the file that can apply to the bloc.
func ReadBlocEntry(configFile, blocName string) (map[string]any, []string, error) {
	path := determineConfigPath(configFile)
	if path == "" {
		return nil, nil, ErrNoConfigFile
	}

	if blocName == "" {
		return nil, nil, ErrNoBlocName
	}

	var file map[string]any
	if err := loadFromFile(path, &file); err != nil {
		return nil, nil, ErrBlocFileUnreadable
	}

	blocs, _ := file["blocs"].(map[string]any)

	raw, ok := blocs[blocName]
	if !ok {
		return nil, nil, ErrBlocNotFound(blocName, path)
	}

	entry, ok := raw.(map[string]any)
	if !ok || len(entry) == 0 {
		return nil, nil, fmt.Errorf("%w: bloc '%s' in configuration file %s", ErrBlocDefinitionEmpty, blocName, path)
	}

	applies := []string{}

	for _, key := range blocDefaultKeys {
		if file[key] != nil {
			applies = append(applies, key)
		}
	}

	return entry, applies, nil
}
