package jobexec

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// hostEnvNames are the names that a verb reads from the environment of its
// own host, so a request must not set them.
//
//nolint:gochecknoglobals // a test table
var hostEnvNames = []string{envDeploymentsDir, envBloc}

// notEnvGetters are the variables that hold a func of a getter's shape and
// read no environment: a path of an env file, a client's first target, and a
// value of a vault secret.
//
//nolint:gochecknoglobals // a test table
var notEnvGetters = []string{"envFile", "firstTarget", "get"}

// listedPackage is what `go list` says of a package.
type listedPackage struct {
	ImportPath string
	Export     string
	GoFiles    []string
	DepOnly    bool
}

// typedPackage type checks the sources of this package.
func typedPackage(t *testing.T) (*token.FileSet, []*ast.File, *types.Info) {
	t.Helper()

	out, err := exec.Command("go", "list", "-export", "-deps", "-json=ImportPath,Export,GoFiles,DepOnly", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}

	exports := map[string]string{}

	var self listedPackage

	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var p listedPackage

		must(t, dec.Decode(&p))

		exports[p.ImportPath] = p.Export
		if !p.DepOnly {
			self = p
		}
	}

	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(self.GoFiles))

	for _, name := range self.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Clean(name), nil, 0)
		must(t, err)

		files = append(files, f)
	}

	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		return os.Open(exports[path])
	})}

	_, err = conf.Check(self.ImportPath, fset, files, info)
	must(t, err)

	return fset, files, info
}

// readsEnv reports whether call reads one environment variable: it calls
// os.Getenv, os.LookupEnv, or a getter that the verb holds in a variable.
func readsEnv(info *types.Info, call *ast.CallExpr) bool {
	var id *ast.Ident

	switch fun := call.Fun.(type) {
	case *ast.Ident:
		id = fun
	case *ast.SelectorExpr:
		id = fun.Sel
	default:
		return false
	}

	switch obj := info.Uses[id].(type) {
	case *types.Func:
		return obj.Pkg() != nil && obj.Pkg().Path() == "os" && (obj.Name() == "Getenv" || obj.Name() == "LookupEnv")
	case *types.Var:
		sig, ok := obj.Type().Underlying().(*types.Signature)

		return ok && !slices.Contains(notEnvGetters, obj.Name()) && sig.Params().Len() == 1 && sig.Results().Len() == 1 &&
			types.Identical(sig.Params().At(0).Type(), types.Typ[types.String]) &&
			types.Identical(sig.Results().At(0).Type(), types.Typ[types.String])
	default:
		return false
	}
}

// Every name that a verb reads from its environment either passes from the
// request to the verb process or belongs to the host.
func TestPassedEnvPassesEveryNameAVerbReads(t *testing.T) {
	t.Parallel()

	fset, files, info := typedPackage(t)
	read := sealHoldersEnvNames()

	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 || !readsEnv(info, call) {
				return true
			}

			if v := info.Types[call.Args[0]].Value; v != nil {
				read = append(read, constant.StringVal(v))

				return true
			}

			// The parts of a holder set are the one computed name.
			if part, ok := call.Args[0].(*ast.CallExpr); ok {
				if id, ok := part.Fun.(*ast.Ident); ok && id.Name == "sealHoldersPart" {
					return true
				}
			}

			t.Errorf("%s: the name read here is not a constant", fset.Position(call.Pos()))

			return true
		})
	}

	slices.Sort(read)

	for _, name := range slices.Compact(read) {
		if slices.Contains(hostEnvNames, name) {
			continue
		}

		if got := passedEnv(map[string]string{name: "x"}); !slices.Equal(got, []string{name + "=x"}) {
			t.Errorf("a verb reads %s, which passedEnv does not pass", name)
		}
	}
}
