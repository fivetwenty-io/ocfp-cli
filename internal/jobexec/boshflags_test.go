package jobexec

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// boshCallees are the helpers whose arguments reach the bosh CLI, through
// genesis's bosh passthrough or directly.
var boshCallees = []string{"boshList", "boshDo", "list", "listsPinnedStemcell", "boshDirect", "boshArgs", "ask", "boshColumn", "boshList"}

// boshSwitches are the bosh and genesis flags that take no value, so they
// stand alone in an argv.
var boshSwitches = []string{"-n", "--json", "--ps", "--self", "--parent", "--all", "--orphaned", "--event"}

// boshFlag matches a whole flag argument that carries no value of its own.
var boshFlag = regexp.MustCompile(`^--?[A-Za-z][A-Za-z0-9-]*$`)

// Genesis's bosh passthrough drops the value of a flag passed as its own
// argument, so `--type runtime` reaches bosh as `--type` plus stray
// arguments. Every flag that takes a value has to travel as --flag=value.
// This reads each call in the package that hands arguments to bosh and
// fails on any flag literal that stands alone without being a switch.
func TestBoshCallsPassFlagValuesInTheEqualsForm(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	fset := token.NewFileSet()
	calls := 0

	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}

		n, spaced := spacedBoshFlags(f)
		calls += n

		for _, lit := range spaced {
			t.Errorf("%s passes bosh the flag %s apart from its value; pass it as --flag=<value>", fset.Position(lit.Pos()), lit.Value)
		}
	}

	if calls < 20 {
		t.Fatalf("found %d calls that reach bosh; the scan has lost track of them", calls)
	}
}

// The scan has to catch the form that broke in the lab, or it guards
// nothing.
func TestBoshFlagScanCatchesASpacedValue(t *testing.T) {
	src := `package p
func f() {
	x.boshList(ctx, step, "configs", "--type", "runtime", "--name=" + name, "--json")
	x.runGenesis(ctx, step, nil, "bosh", "-n", "-d", dep, "delete-deployment")
	x.runGenesis(ctx, step, nil, append([]string{"bosh"}, "upload-stemcell", "--sha1", sha)...)
	x.runGenesis(ctx, step, nil, "deploy", "--yes")
}`

	f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}

	calls, spaced := spacedBoshFlags(f)

	var caught []string
	for _, lit := range spaced {
		caught = append(caught, lit.Value)
	}

	if want := []string{`"--type"`, `"-d"`, `"--sha1"`}; calls != 3 || !slices.Equal(caught, want) {
		t.Fatalf("the scan saw %d bosh calls and caught %s, want 3 and %s", calls, caught, want)
	}
}

// spacedBoshFlags returns how many calls in f hand arguments to bosh, and
// the flag literals among their arguments that stand alone without being
// switches.
func spacedBoshFlags(f *ast.File) (int, []*ast.BasicLit) {
	calls := 0

	var spaced []*ast.BasicLit

	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !reachesBosh(call) {
			return true
		}

		calls++

		for _, arg := range call.Args {
			ast.Inspect(arg, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}

				s, err := strconv.Unquote(lit.Value)
				if err == nil && boshFlag.MatchString(s) && !slices.Contains(boshSwitches, s) {
					spaced = append(spaced, lit)
				}

				return true
			})
		}

		// The arguments were scanned whole, so a nested call would only
		// count them twice.
		return false
	})

	return calls, spaced
}

// reachesBosh reports whether call hands its arguments to bosh: a call of
// one of the bosh helpers, or a genesis run whose arguments name bosh.
func reachesBosh(call *ast.CallExpr) bool {
	name := ""

	switch fn := call.Fun.(type) {
	case *ast.Ident:
		name = fn.Name
	case *ast.SelectorExpr:
		name = fn.Sel.Name
	}

	if slices.Contains(boshCallees, name) {
		return true
	}

	if !strings.HasPrefix(name, "runGenesis") && name != "genesisIn" {
		return false
	}

	named := false

	for _, arg := range call.Args {
		ast.Inspect(arg, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Value == `"bosh"` {
				named = true
			}

			return !named
		})
	}

	return named
}
