package cli

// Guards for the GH-1723 extraction: the adapter, usage-hook and session-env
// unit must live in run_env.go, under the same package clause as run.go,
// while the pre-existing cli tests keep exercising its behavior untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// envUnitDecls are the declarations the GH-1723 extraction moves out of
// run.go into run_env.go: the eighteen adapter, usage-hook and session-env
// helpers the issue names, plus brewCellarRE — the one private var in the
// moved range whose only production reader is stableCore, so it cannot stay
// where nothing else reaches it. No other private declaration belongs solely
// to the unit: refreshOwnedPrices is read by resolveLaunch and edgeEnv by
// resolveLaunch and run_args.go, so both stay with run.go, and
// TestRunEnvFileKeepsNoSoleUseHelperInRunGo below proves none was left
// behind. A method is keyed by receiver and name so the guard proves the
// method, not a same-named free function.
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

// TestRunEnvFileKeepsNoSoleUseHelperInRunGo closes the class the layout list
// can miss: a private declaration that stays in run.go yet is reached from
// production code only inside run_env.go belongs to the unit and must move
// with it, the way GH-1700's first cut left a label method behind. Reference
// tracking is syntactic and reads only non-test files: a method is reached
// through selector expressions naming it, a free declaration through bare
// identifiers outside its own declaring position. Same-named fields and
// locals only ever add references, never hide one, so the guard can lag a
// rename but never excuse a straggler.
func TestRunEnvFileKeepsNoSoleUseHelperInRunGo(t *testing.T) {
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
	ownName := map[token.Pos]bool{}
	// key is "method T.N" or "func|var|const|type N"; only run.go's
	// unexported top-level declarations are candidates.
	candidates := map[string]bool{}
	// key's production reference files: methods by selector name, free
	// declarations by bare identifier.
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
			switch d := d.(type) {
			case *ast.FuncDecl:
				ownName[d.Name.Pos()] = true
				if d.Name.IsExported() || file != "run.go" {
					continue
				}
				if d.Recv == nil {
					candidates["func "+d.Name.Name] = true
					continue
				}
				if len(d.Recv.List) == 1 {
					if id := typeIdent(d.Recv.List[0].Type); id != nil {
						candidates["method "+id.Name+"."+d.Name.Name] = true
					}
				}
			case *ast.GenDecl:
				kind := ""
				switch d.Tok {
				case token.CONST:
					kind = "const"
				case token.VAR:
					kind = "var"
				case token.TYPE:
					kind = "type"
				}
				if kind == "" {
					continue
				}
				for _, s := range d.Specs {
					var ids []*ast.Ident
					switch s := s.(type) {
					case *ast.ValueSpec:
						ids = s.Names
					case *ast.TypeSpec:
						ids = []*ast.Ident{s.Name}
					}
					for _, id := range ids {
						ownName[id.Pos()] = true
						if !id.IsExported() && file == "run.go" {
							candidates[kind+" "+id.Name] = true
						}
					}
				}
			}
		}
	}
	// Own declaring positions across the whole package are not calls, so the
	// walk must not read a declaration's name as a reference at the position
	// that spells it. References are then collected per file: methods by
	// selector name, free declarations by bare identifier.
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
			if file != "run_env.go" {
				stranded = false
			}
		}
		if stranded {
			t.Errorf("%s is declared in run.go but production code reaches it only from run_env.go: it belongs to the moved unit", key)
		}
	}
}
