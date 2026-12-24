package cli

// Guards for the GH-1714 extraction: the launch argument, flag, plugin-dir
// and formatting unit must live in run_args.go, under the same package clause
// as run.go, while the pre-existing cli tests keep exercising its behavior
// untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// argsUnitDecls are the declarations the GH-1714 extraction moves out of
// run.go into run_args.go: the eighteen launch argument, flag, plugin-dir and
// formatting helpers the issue names. No further private declaration belongs
// solely to the unit: the probe status vocabulary, the edge environment list
// and the launcher methods the unit calls are all reached from other files or
// pinned to other units, and TestRunArgsKeepsNoSoleUseFuncInRunGo below proves
// none was left behind. A method is keyed by receiver and name so the guard
// proves the method, not a same-named free function.
var argsUnitDecls = []string{
	"func runFlag", "func gatewayProgress", "method launcher.gatewayStrip",
	"func probeVerdict", "func nativeBase", "method launcher.savedEffort",
	"func insertOption", "func insertFlag", "func stripPermissionModeRelay",
	"method launcher.inheritResumePermission", "func flagAhead", "func field",
	"func yesNo", "func pluginDirs", "func sessionPluginDirs",
	"func withoutOwn", "func prefixed", "func tmpDir",
}

// TestRunArgsLayoutLivesInRunArgs is the record of the boundary #1714 draws:
// every declaration of the launch argument, flag, plugin-dir and formatting
// unit resolves in run_args.go and nowhere else in package cli. Before the
// move run_args.go is not part of the package, so this test fails on the
// pre-change tree.
func TestRunArgsLayoutLivesInRunArgs(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	if files["run_args.go"] == nil {
		t.Fatal("run_args.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range setupDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range argsUnitDecls {
		if at := declared[want]; at != "run_args.go" {
			t.Errorf("%s is declared in %q, want run_args.go", want, at)
		}
	}
}

// TestRunArgsFileSamePackageClause guards that run_args.go joins cli's package
// exactly as run.go names it: cli holds one package clause, so the moved unit
// stays package-private to cli and reachable from its tests.
func TestRunArgsFileSamePackageClause(t *testing.T) {
	for _, path := range []string{"run.go", "run_args.go"} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if f.Name.Name != "cli" {
			t.Errorf("%s declares package %s, want the clause run.go uses (cli)", path, f.Name.Name)
		}
	}
}

// TestRunArgsFileDeclaresNoExportedSymbols guards the GH-1714 promise that
// the extraction adds no exported API: every top-level declaration in
// run_args.go stays package-private.
func TestRunArgsFileDeclaresNoExportedSymbols(t *testing.T) {
	_, exported, err := fileTopLevel("run_args.go")
	if err != nil {
		t.Fatalf("parse run_args.go: %v", err)
	}
	for _, name := range exported {
		t.Errorf("run_args.go declares exported symbol %s", name)
	}
}

// TestRunArgsKeepsNoSoleUseFuncInRunGo closes the class the layout list can
// miss: a private function or method that stays in run.go yet is reached from
// production code only inside run_args.go belongs to the unit and must move
// with it, the way GH-1700's first cut left a label method behind. Reference
// tracking is syntactic and reads only non-test files: a method is reached
// through selector expressions naming it, a free function through bare
// identifiers outside its own declaring position. Shared non-function
// declarations are deliberately not judged: the probe status vocabulary names
// its whole group in one block that call sites in several files read.
func TestRunArgsKeepsNoSoleUseFuncInRunGo(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	ownName := map[token.Pos]bool{}
	candidates := map[string]bool{}
	bySelector := map[string]map[string]bool{}
	byBare := map[string]map[string]bool{}
	addRef := func(by map[string]map[string]bool, name, file string) {
		for key := range candidates {
			if strings.HasSuffix(key, " "+name) || strings.HasSuffix(key, "."+name) {
				if by[key] == nil {
					by[key] = map[string]bool{}
				}
				by[key][file] = true
			}
		}
	}
	for file, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ownName[fn.Name.Pos()] = true
			if fn.Name.IsExported() {
				continue
			}
			if file != "run.go" {
				continue
			}
			if fn.Recv == nil {
				candidates["func "+fn.Name.Name] = true
				continue
			}
			if len(fn.Recv.List) == 1 {
				if id := typeIdent(fn.Recv.List[0].Type); id != nil {
					candidates["method "+id.Name+"."+fn.Name.Name] = true
				}
			}
		}
	}
	// Own declaring positions across the whole package are not calls, so the
	// walk must not read a declaration's name as a reference at the position
	// that spells it. References are then collected per file: methods by
	// selector name, free functions by bare identifier.
	for file, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Field:
				for _, id := range n.Names {
					ownName[id.Pos()] = true
				}
			case *ast.ImportSpec:
				if n.Name != nil {
					ownName[n.Name.Pos()] = true
				}
			case *ast.SelectorExpr:
				addRef(bySelector, n.Sel.Name, file)
			case *ast.Ident:
				if ownName[n.Pos()] || n.IsExported() {
					return true
				}
				addRef(byBare, n.Name, file)
			}
			return true
		})
	}
	for key := range candidates {
		var refs map[string]bool
		if strings.HasPrefix(key, "method ") {
			refs = bySelector[key]
		} else {
			refs = byBare[key]
		}
		if len(refs) == 0 {
			continue
		}
		stranded := true
		for file := range refs {
			if file != "run_args.go" {
				stranded = false
			}
		}
		if stranded {
			t.Errorf("%s is declared in run.go but production code reaches it only from run_args.go: it belongs to the moved unit", key)
		}
	}
}
