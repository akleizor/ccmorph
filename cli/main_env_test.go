package cli

// Guards for the GH-1732 extraction: the env, route-env, installer and
// argument-separator unit must live in main_env.go, under the same package
// clause as main.go, while the pre-existing cli tests keep exercising its
// behavior untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// mainEnvUnitDecls are the declarations the GH-1732 extraction moves out of
// main.go into main_env.go: the eleven env, route-env, installer and
// argument-separator helpers the issue names, plus documentedShorts, refName
// and shSafe — the three private vars whose only production readers all move
// with them (runFlag, runInstaller, shQuote), so none may stay where nothing
// else reaches it, the way #1723 moved brewCellarRE with stableCore. The guard
// pins this named set and the file's export surface only: it places no rule
// on where main.go's other declarations live. A method is keyed by receiver
// and name so the guard proves the method, not a same-named free function:
// run_args.go holds a free runFlag that is not this unit.
var mainEnvUnitDecls = []string{
	"method launcher.runFlag", "func lastIndex", "func runSeparator",
	"method launcher.isClaudeSubcommand", "method launcher.hasClaudeSubcommand",
	"method launcher.envVerb", "method launcher.routeEnv", "method launcher.routeStop",
	"method launcher.runInstaller", "func shQuote", "func exitCode",
	"var documentedShorts", "var refName", "var shSafe",
}

// TestMainEnvUnitLivesInMainEnvFile is the record of the boundary #1732 draws:
// every declaration of the env, route-env, installer and argument-separator
// unit resolves in main_env.go and nowhere else in package cli. Before the
// move main_env.go is not part of the package, so this test fails on the
// pre-change tree.
func TestMainEnvUnitLivesInMainEnvFile(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	if files["main_env.go"] == nil {
		t.Fatal("main_env.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range setupDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range mainEnvUnitDecls {
		if at := declared[want]; at != "main_env.go" {
			t.Errorf("%s is declared in %q, want main_env.go", want, at)
		}
	}
}

// TestMainEnvFileSamePackageClause guards that main_env.go joins cli's package
// exactly as main.go names it: cli holds one package clause, so the moved unit
// stays package-private to cli and reachable from its tests.
func TestMainEnvFileSamePackageClause(t *testing.T) {
	for _, path := range []string{"main.go", "main_env.go"} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if f.Name.Name != "cli" {
			t.Errorf("%s declares package %s, want the clause main.go uses (cli)", path, f.Name.Name)
		}
	}
}

// TestMainEnvFileDeclaresNoExportedSymbols guards the GH-1732 promise that
// the extraction adds no exported API: every top-level declaration in
// main_env.go — function, method, and each name of a const, var or type
// block — stays package-private.
func TestMainEnvFileDeclaresNoExportedSymbols(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main_env.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main_env.go: %v", err)
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("main_env.go declares exported func %s", d.Name.Name)
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				var ids []*ast.Ident
				switch s := s.(type) {
				case *ast.TypeSpec:
					ids = []*ast.Ident{s.Name}
				case *ast.ValueSpec:
					ids = s.Names
				}
				for _, id := range ids {
					if id.IsExported() {
						t.Errorf("main_env.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}
