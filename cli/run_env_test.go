package cli

// Guards for the GH-1723 extraction: the adapter, usage-hook and session-env
// unit must live in run_env.go, under the same package clause as run.go,
// while the pre-existing cli tests keep exercising its behavior untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// envUnitDecls are the declarations the GH-1723 extraction moves out of
// run.go into run_env.go: the eighteen adapter, usage-hook and session-env
// helpers the issue names, plus brewCellarRE — the one private var in the
// moved range whose only production reader is stableCore, so it cannot stay
// where nothing else reaches it. The guard pins this named set and the file's
// export surface only: it places no rule on where run.go's other
// declarations live. refreshOwnedPrices is read by resolveLaunch and edgeEnv
// by resolveLaunch and run_args.go, so both stay with run.go. A method is
// keyed by receiver and name so the guard proves the method, not a
// same-named free function.
var envUnitDecls = []string{
	"method launcher.route", "method launcher.usageHookFor", "method launcher.currentUsageHook",
	"func installedCore", "func stableCore", "func usagePricing",
	"func loopbackHTTPSProxy", "func inEdge", "method launcher.nestedEdgeEnv",
	"method launcher.adapterModel", "method launcher.adapterStart", "method launcher.adapterStop",
	"method launcher.runClaude", "func writeEnvFile", "method launcher.writeSessionEnv",
	"method launcher.forwardedSig", "method launcher.modelKnown", "method launcher.listingKnown",
	"var brewCellarRE",
}

// TestRunEnvUnitLivesInRunEnvFile is the record of the boundary #1723 draws:
// every declaration of the adapter, usage-hook and session-env unit resolves
// in run_env.go and nowhere else in package cli. Before the move run_env.go
// is not part of the package, so this test fails on the pre-change tree.
func TestRunEnvUnitLivesInRunEnvFile(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	if files["run_env.go"] == nil {
		t.Fatal("run_env.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range setupDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range envUnitDecls {
		if at := declared[want]; at != "run_env.go" {
			t.Errorf("%s is declared in %q, want run_env.go", want, at)
		}
	}
}

// TestRunEnvFileSamePackageClause guards that run_env.go joins cli's package
// exactly as run.go names it: cli holds one package clause, so the moved unit
// stays package-private to cli and reachable from its tests.
func TestRunEnvFileSamePackageClause(t *testing.T) {
	for _, path := range []string{"run.go", "run_env.go"} {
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

// TestRunEnvFileDeclaresNoExportedSymbols guards the GH-1723 promise that
// the extraction adds no exported API: every top-level declaration in
// run_env.go — function, method, and each name of a const, var or type
// block — stays package-private.
func TestRunEnvFileDeclaresNoExportedSymbols(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "run_env.go", nil, 0)
	if err != nil {
		t.Fatalf("parse run_env.go: %v", err)
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("run_env.go declares exported func %s", d.Name.Name)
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
						t.Errorf("run_env.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}
