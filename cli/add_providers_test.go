package cli

// Guards for the GH-1699 extraction: the provider directory discovery and
// sign-in notice unit must live in add_providers.go, while the pre-existing
// cli tests keep exercising its behavior untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// providersMovedDecls are the declarations the GH-1699 extraction moved from
// add.go to add_providers.go: the six discovery and sign-in notice helpers
// and the private signInMode unit only they use.
var providersMovedDecls = []string{
	"addProvidersIn", "providerList",
	"signInMode", "signInBrowser", "signInDevice", "signInCLI", "signInUnknown",
	"providerSignInModeIn", "providerDetail", "providerSignInHelpGroups",
	"providerSignInNotice",
}

// addProvidersTopLevel parses one source file of this package and returns its
// package clause, every top-level declared name (methods keyed as
// "Recv.name"; func, const, var and type names as spelled), and the exported
// ones, or an error when the file cannot be parsed — before the move that is
// add_providers.go not existing.
func addProvidersTopLevel(path string) (pkg string, names map[string]bool, exported []string, err error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return "", nil, nil, err
	}
	names = map[string]bool{}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) == 1 {
				rt := d.Recv.List[0].Type
				if star, ok := rt.(*ast.StarExpr); ok {
					rt = star.X
				}
				if id, ok := rt.(*ast.Ident); ok {
					name = id.Name + "." + name
				}
			}
			names[name] = true
			if d.Name.IsExported() {
				exported = append(exported, name)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				var idents []*ast.Ident
				switch s := spec.(type) {
				case *ast.ValueSpec:
					idents = s.Names
				case *ast.TypeSpec:
					idents = []*ast.Ident{s.Name}
				}
				for _, n := range idents {
					names[n.Name] = true
					if n.IsExported() {
						exported = append(exported, n.Name)
					}
				}
			}
		}
	}
	return f.Name.Name, names, exported, nil
}

// TestProviderHelpersLiveInAddProvidersFile guards the GH-1699 move: every
// declaration of the provider discovery and sign-in notice unit is declared
// in add_providers.go and no longer in add.go. Before the move
// add_providers.go does not exist, so this test fails on the pre-change tree.
func TestProviderHelpersLiveInAddProvidersFile(t *testing.T) {
	addPkg, add, _, err := addProvidersTopLevel("add.go")
	if err != nil {
		t.Fatalf("parse add.go: %v", err)
	}
	provPkg, prov, _, err := addProvidersTopLevel("add_providers.go")
	if err != nil {
		t.Fatalf("parse add_providers.go: %v", err)
	}
	if addPkg != provPkg {
		t.Errorf("add_providers.go declares package %s, add.go declares package %s", provPkg, addPkg)
	}
	for _, name := range providersMovedDecls {
		if !prov[name] {
			t.Errorf("%s is not declared in add_providers.go", name)
		}
		if add[name] {
			t.Errorf("%s is still declared in add.go", name)
		}
	}
}

// TestAddProvidersFileSharesAddFilesPackageClause guards that the extraction
// stayed inside one package: a file declaring anything else (main included)
// would not compile beside add.go.
func TestAddProvidersFileSharesAddFilesPackageClause(t *testing.T) {
	addPkg, _, _, err := addProvidersTopLevel("add.go")
	if err != nil {
		t.Fatalf("parse add.go: %v", err)
	}
	provPkg, _, _, err := addProvidersTopLevel("add_providers.go")
	if err != nil {
		t.Fatalf("parse add_providers.go: %v", err)
	}
	if provPkg != addPkg {
		t.Errorf("add_providers.go declares package %s, want the same clause as add.go (%s)", provPkg, addPkg)
	}
}

// TestAddProvidersFileDeclaresNoExportedSymbols guards the GH-1699 promise
// that the extraction adds no exported API: every top-level declaration in
// add_providers.go stays package-private.
func TestAddProvidersFileDeclaresNoExportedSymbols(t *testing.T) {
	_, _, exported, err := addProvidersTopLevel("add_providers.go")
	if err != nil {
		t.Fatalf("parse add_providers.go: %v", err)
	}
	for _, name := range exported {
		t.Errorf("add_providers.go declares exported symbol %s", name)
	}
}
