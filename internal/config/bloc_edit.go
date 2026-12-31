package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// ErrBlocEditUnsafe is returned for an edit that would change something it
// does not name, such as a block that several blocs share through a YAML
// alias.
var ErrBlocEditUnsafe = errors.New("the edit would change more of the config file than it names")

// ErrConfigFileChanged is returned when the config file changed between the
// read of an edit and its write.
var ErrConfigFileChanged = errors.New("the config file changed while the edit was prepared")

// ErrConfigFileForeign is returned for a config file that belongs to another
// user, because replacing it would change its owner.
var ErrConfigFileForeign = errors.New("the config file belongs to another user")

// ConfigBackups is how many backups of a config file ReplaceConfigFile keeps.
const ConfigBackups = 5

// backupMode is the widest mode that a backup, which holds every secret the
// file does, is given.
const backupMode os.FileMode = 0o600

// backupTime orders the backups of a file by name.
const backupTime = "20060102T150405.000000000Z"

// BlocEdit is one change to a bloc's mapping in a config file.
type BlocEdit struct {
	// Path is the keys that lead from the bloc's mapping to the value.
	Path []string

	// Value is the new value: a string, an int, a bool, or a []string.
	Value any

	// Remove deletes the key instead.
	Remove bool
}

// EditBloc applies edits to bloc's mapping in the config file text data and
// returns the new text. It splices the bytes of each edited value and keeps
// every other byte of the file. It never renders the file again: what it
// cannot splice safely it refuses with a BlocEditRefusalError that says why,
// which is an ErrBlocEditUnsafe. source names the file in an error.
func EditBloc(data []byte, bloc, source string, edits []BlocEdit) ([]byte, error) {
	out := data

	for _, e := range edits {
		var err error

		out, err = spliceEdit(out, bloc, source, e)
		if err != nil {
			return nil, err
		}
	}

	// The values that the new text loads as are the old ones plus the edits,
	// or the splice was wrong and nothing is returned.
	same, err := sameButFor(data, out, bloc, edits)
	if err != nil || !same || !holdsEdits(out, bloc, edits) {
		return nil, fmt.Errorf("edit %s: %w", source, refused("the file would not read back as the old values plus this change"))
	}

	return out, nil
}

// holdsEdits reports whether the config text data holds what edits set.
func holdsEdits(data []byte, bloc string, edits []BlocEdit) bool {
	var doc map[string]any

	if yaml.Unmarshal(data, &doc) != nil {
		return false
	}

	for _, e := range edits {
		var (
			at   any = blocMapping(doc, bloc)
			held     = true
		)

		for _, p := range e.Path {
			m, ok := at.(map[string]any)
			if !ok {
				held = false

				break
			}

			at, held = m[p]
			if !held {
				break
			}
		}

		if e.Remove {
			if held {
				return false
			}

			continue
		}

		var want any

		b, err := yaml.Marshal(e.Value)
		if err != nil || yaml.Unmarshal(b, &want) != nil || !held || !reflect.DeepEqual(at, want) {
			return false
		}
	}

	return true
}

// writeBlocValues makes cfg's bloc hold what edits set, in the file cfg was
// loaded from, which holds data, and reports whether it wrote the file. Only
// the bytes of the values that differ change, as EditBloc splices them, so a
// file that cannot be changed that way is refused and left alone. The caller
// holds the lock of the file's writers.
func writeBlocValues(cfg *Config, data []byte, edits []BlocEdit) (bool, error) {
	differ := slices.DeleteFunc(slices.Clone(edits), func(e BlocEdit) bool {
		return holdsEdits(data, cfg.Name, []BlocEdit{e})
	})
	if len(differ) == 0 {
		return false, nil
	}

	edited, err := EditBloc(data, cfg.Name, cfg.SourcePath, differ)
	if err != nil {
		return false, err
	}

	// EditBloc has checked what the new text loads as.
	_, err = ReplaceConfigFile(cfg.SourcePath, data, edited, func(string) error { return nil })
	if err != nil {
		return false, err
	}

	return true, nil
}

// sameButFor reports whether the config texts a and b hold the same values
// once the paths of edits are taken out of bloc's mapping in both.
func sameButFor(a, b []byte, bloc string, edits []BlocEdit) (bool, error) {
	var x, y map[string]any

	err := errors.Join(yaml.Unmarshal(a, &x), yaml.Unmarshal(b, &y))
	if err != nil {
		return false, ErrBlocEditUnsafe
	}

	for _, doc := range []map[string]any{x, y} {
		for _, e := range edits {
			dropPath(blocMapping(doc, bloc), e.Path)
		}
	}

	return reflect.DeepEqual(x, y), nil
}

// blocMapping is bloc's mapping in doc: its entry under blocs, or the whole
// of a flat file.
func blocMapping(doc map[string]any, bloc string) map[string]any {
	if blocs, ok := doc["blocs"].(map[string]any); ok {
		if m, ok := blocs[bloc].(map[string]any); ok {
			return m
		}
	}

	return doc
}

// BlocHoldsKey reports whether bloc's mapping in the config file text data
// has a key at path, whatever its value is.
func BlocHoldsKey(data []byte, bloc string, path []string) bool {
	var doc map[string]any

	if yaml.Unmarshal(data, &doc) != nil {
		return false
	}

	m := blocMapping(doc, bloc)

	for i, p := range path {
		v, held := m[p]
		if !held || i == len(path)-1 {
			return held
		}

		m, _ = v.(map[string]any)
	}

	return false
}

// BlocHoldsBlock reports whether bloc's mapping in the config file text data
// holds a block of keys at path.
func BlocHoldsBlock(data []byte, bloc string, path []string) bool {
	var doc map[string]any

	if yaml.Unmarshal(data, &doc) != nil {
		return false
	}

	m := blocMapping(doc, bloc)

	for _, p := range path {
		var block bool

		m, block = m[p].(map[string]any)
		if !block {
			return false
		}
	}

	return true
}

// dropPath deletes the value at path from m, and every mapping on the way
// that is empty without it.
func dropPath(m map[string]any, path []string) {
	if len(path) == 0 {
		return
	}

	if len(path) > 1 {
		next, ok := m[path[0]].(map[string]any)
		if ok {
			dropPath(next, path[1:])
		}

		if (ok && len(next) > 0) || (!ok && m[path[0]] != nil) {
			return
		}
	}

	delete(m, path[0])
}

// ReplaceConfigFile replaces the config file at path, which the caller read
// as held, with data, and returns where the backup of held is. It writes
// data to a temporary file in the same directory, runs check on it, and
// renames it into place only when check passes and path still holds held.
// The backup sits beside the file, with the file's own mode or 0600,
// whichever is tighter, and only the last ConfigBackups of them stay. A file
// that belongs to another user is refused with ErrConfigFileForeign. Staged
// copies that an earlier write left behind are removed, so the caller holds
// the lock of the file's writers.
func ReplaceConfigFile(path string, held, data []byte, check func(tmp string) error) (string, error) {
	named := path

	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("find the config file: %w", err)
	}

	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("find the config file: %w", err)
	}

	if !ownedByUs(st) {
		return "", ErrConfigFileForeign
	}

	removeStaged(path)

	tmp, err := stageFile(path, data, st.Mode().Perm())
	if err != nil {
		return "", err
	}

	defer func() { _ = os.Remove(tmp) }()

	err = check(tmp)
	if err != nil {
		return "", err
	}

	now, err := os.ReadFile(path) //nolint:gosec // the host's own config file
	if err != nil {
		return "", fmt.Errorf("read %s again: %w", path, err)
	}

	if !bytes.Equal(now, held) {
		return "", ErrConfigFileChanged
	}

	copied, err := stageFile(path, held, st.Mode().Perm()&backupMode)
	if err != nil {
		return "", err
	}

	defer func() { _ = os.Remove(copied) }()

	backup := backupPrefix(path) + time.Now().UTC().Format(backupTime)

	err = os.Rename(copied, backup)
	if err != nil {
		return "", fmt.Errorf("keep a backup of %s: %w", path, err)
	}

	err = os.Rename(tmp, path)
	if err != nil {
		return "", fmt.Errorf("replace %s: %w", path, err)
	}

	syncConfigDir(filepath.Dir(path))
	dropCachedConfigs(named)
	dropCachedConfigs(path)
	pruneBackups(path)

	return backup, nil
}

// removeStaged removes what stageFile left beside path when its write was
// killed. Such a copy holds the whole config. Only a regular file of our own
// with exactly the name that stageFile gives is removed.
func removeStaged(path string) {
	dir := filepath.Dir(path)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	staged := regexp.MustCompile(`^\.config-[0-9]+\.tmp` + regexp.QuoteMeta(filepath.Ext(path)) + `$`)

	for _, e := range entries {
		if !staged.MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}

		info, err := e.Info()
		if err == nil && info.Mode().IsRegular() && ownedByUs(info) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// backupPrefix is how the name of every backup of path starts.
func backupPrefix(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".backup-")
}

// pruneBackups removes all but the last ConfigBackups backups of path. One
// that can't be removed stays, because the write it follows is done.
func pruneBackups(path string) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return
	}

	prefix := filepath.Base(backupPrefix(path))

	var names []string

	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}

	slices.Sort(names)

	for len(names) > ConfigBackups {
		_ = os.Remove(filepath.Join(filepath.Dir(path), names[0]))
		names = names[1:]
	}
}

// stageFile writes data to a new temporary file beside path with the mode.
// The file keeps path's extension, which the loader checks.
func stageFile(path string, data []byte, mode os.FileMode) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp"+filepath.Ext(path))
	if err != nil {
		return "", fmt.Errorf("stage the rewrite of %s: %w", path, err)
	}

	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(mode)
	}

	if err == nil {
		err = tmp.Sync()
	}

	err = errors.Join(err, tmp.Close())
	if err != nil {
		_ = os.Remove(tmp.Name())

		return "", fmt.Errorf("stage the rewrite of %s: %w", path, err)
	}

	return tmp.Name(), nil
}
