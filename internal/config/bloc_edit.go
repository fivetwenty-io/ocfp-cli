package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
)

// ErrBlocEditUnsafe is returned for an edit that would change something it
// does not name, such as a block that several blocs share through a YAML
// alias.
var ErrBlocEditUnsafe = errors.New("the edit would change more of the config file than it names")

// ErrConfigFileChanged is returned when the config file changed between the
// read of an edit and its write.
var ErrConfigFileChanged = errors.New("the config file changed while the edit was prepared")

// ConfigBackups is how many backups of a config file ReplaceConfigFile keeps.
const ConfigBackups = 5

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
// returns the new text. It keeps the file's comments and every key that no
// edit names, in this bloc and in every other, and it refuses with
// ErrBlocEditUnsafe when it can't. source names the file in an error.
func EditBloc(data []byte, bloc, source string, edits []BlocEdit) ([]byte, error) {
	out := data

	for _, e := range edits {
		file, err := parser.ParseBytes(out, parser.ParseComments)
		if err != nil {
			// The parser quotes the file's own lines, which may hold a secret.
			return nil, fmt.Errorf("parse %s: %w", source, ErrBlocEditUnsafe)
		}

		root, err := blocYAMLPath(file, bloc, source)
		if err != nil {
			return nil, err
		}

		err = editNode(file, root, e)
		if err != nil {
			return nil, err
		}

		out = []byte(strings.TrimRight(file.String(), "\n") + "\n")
	}

	same, err := sameButFor(data, out, bloc, edits)
	if err != nil || !same {
		return nil, fmt.Errorf("edit %s: %w", source, ErrBlocEditUnsafe)
	}

	return out, nil
}

// editNode applies e under root.
func editNode(file *ast.File, root string, e BlocEdit) error {
	key := strings.Join(e.Path, ".")

	for _, p := range e.Path {
		if !blocYAMLName.MatchString(p) {
			return fmt.Errorf("%s: %w", key, ErrBlocEditUnsafe)
		}
	}

	at := root

	for i, name := range e.Path {
		node, err := nodeAt(file, at)
		if err != nil {
			return err
		}

		m, ok := node.(*ast.MappingNode)
		if !ok {
			return fmt.Errorf("%s: %w", key, ErrBlocEditUnsafe)
		}

		n := slices.IndexFunc(m.Values, func(v *ast.MappingValueNode) bool {
			return strings.Trim(v.Key.GetToken().Value, `"'`) == name
		})

		last := i == len(e.Path)-1

		switch {
		case n < 0 && e.Remove:
			return nil
		case n < 0:
			return addKey(file, m, at, e.Path[i:], e.Value)
		case last && e.Remove:
			m.Values = slices.Delete(m.Values, n, n+1)

			return nil
		case last:
			return setValue(m.Values[n], e.Value)
		case m.Values[n].Value.Type() == ast.NullType:
			if e.Remove {
				return nil
			}

			nested, err := yamlNode(nest(e.Path[i+1:], e.Value))
			if err != nil {
				return err
			}

			nested.AddColumn(m.Values[n].Key.GetToken().Position.Column + 1)
			m.Values[n].Value = nested

			return nil
		}

		at += "." + name
	}

	return nil
}

// addKey adds the value v at the keys of path, which the mapping m at the
// YAML path at does not hold.
func addKey(file *ast.File, m *ast.MappingNode, at string, path []string, v any) error {
	src, err := yaml.Marshal(nest(path, v))
	if err != nil {
		return fmt.Errorf("encode %s: %w", strings.Join(path, "."), err)
	}

	if len(m.Values) == 0 || m.IsFlowStyle {
		node, err := yamlNode(nest(path, v))
		if err != nil {
			return err
		}

		added, ok := node.(*ast.MappingNode)
		if !ok {
			return fmt.Errorf("%s: %w", strings.Join(path, "."), ErrBlocEditUnsafe)
		}

		added.SetIsFlowStyle(true)

		m.IsFlowStyle = true
		m.Values = append(m.Values, added.Values...)

		return nil
	}

	return mergeAt(file, at, string(src))
}

// setValue sets the value that kv holds to v, and keeps the comments that
// belong to it.
func setValue(kv *ast.MappingValueNode, v any) error {
	if slices.Contains([]ast.NodeType{ast.AliasType, ast.AnchorType, ast.TagType, ast.MappingType}, kv.Value.Type()) {
		return fmt.Errorf("%s: %w", kv.Key.GetToken().Value, ErrBlocEditUnsafe)
	}

	list, isList := v.([]string)
	if seq, ok := kv.Value.(*ast.SequenceNode); ok && isList && len(list) > 0 {
		return setList(seq, list)
	}

	node, err := yamlNode(v)
	if err != nil {
		return err
	}

	if seq, ok := node.(*ast.SequenceNode); ok {
		seq.SetIsFlowStyle(true)
	}

	if c := kv.Value.GetComment(); c != nil {
		err = node.SetComment(c)
		if err != nil {
			return fmt.Errorf("keep the comment of %s: %w", kv.Key.GetToken().Value, err)
		}
	}

	err = kv.Replace(node)
	if err != nil {
		return fmt.Errorf("replace %s: %w", kv.Key.GetToken().Value, err)
	}

	return nil
}

// setList makes seq hold want. An entry that stays keeps its own comments.
func setList(seq *ast.SequenceNode, want []string) error {
	heads := seq.ValueHeadComments
	if len(heads) != len(seq.Values) {
		heads = make([]*ast.CommentGroupNode, len(seq.Values))
	}

	var (
		values   []ast.Node
		comments []*ast.CommentGroupNode
		used     = make([]bool, len(seq.Values))
	)

	for _, w := range want {
		n := -1

		for i, held := range seq.Values {
			var got string
			if !used[i] && yaml.NodeToValue(held, &got) == nil && got == w {
				n = i

				break
			}
		}

		if n >= 0 {
			used[n] = true

			values, comments = append(values, seq.Values[n]), append(comments, heads[n])

			continue
		}

		node, err := yamlNode(w)
		if err != nil {
			return err
		}

		values, comments = append(values, node), append(comments, nil)
	}

	seq.Values, seq.ValueHeadComments = values, comments

	return nil
}

// nest is v under the keys of path.
func nest(path []string, v any) any {
	for _, p := range slices.Backward(path) {
		v = map[string]any{p: v}
	}

	return v
}

// yamlNode is v as a YAML node.
func yamlNode(v any) (ast.Node, error) {
	node, err := yaml.ValueToNode(v)
	if err != nil {
		return nil, fmt.Errorf("encode the value: %w", err)
	}

	return node, nil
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
// The backup sits beside the file with the file's own mode, and only the
// last ConfigBackups of them stay.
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

	copied, err := stageFile(path, held, st.Mode().Perm())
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

	dropCachedConfigs(named)
	dropCachedConfigs(path)
	pruneBackups(path)

	return backup, nil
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
