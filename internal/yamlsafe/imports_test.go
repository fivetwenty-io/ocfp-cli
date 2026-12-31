package yamlsafe_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The YAML libraries quote the document in their errors, so only this
// package may import one. A caller that needs a type or a function gets it
// from here.
func TestOnlyThisPackageImportsAYAMLLibrary(t *testing.T) {
	t.Parallel()

	libraries := []string{
		"github.com/goccy/go-yaml", "go.yaml.in/yaml", "gopkg.in/yaml",
		"sigs.k8s.io/yaml", "github.com/ghodss/yaml",
	}

	root := filepath.Join("..", "..")
	read := 0

	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}

		if d.IsDir() {
			name := d.Name()
			if rel != "." && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" ||
				filepath.ToSlash(rel) == "internal/yamlsafe") {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}

		read++

		for _, imp := range file.Imports {
			imported, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}

			for _, library := range libraries {
				assert.False(t, strings.HasPrefix(imported, library),
					"%s imports %s; use internal/yamlsafe", filepath.ToSlash(rel), imported)
			}
		}

		return nil
	}))

	assert.Greater(t, read, 100, "the walk did not reach the source tree")
}
