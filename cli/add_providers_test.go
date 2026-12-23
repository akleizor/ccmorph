package cli

// Guard for the GH-1699 extraction: the provider directory discovery and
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

// addProvidersTopLevel parses one source file of this package and returns
// every top-level declared name it holds (methods keyed as "Recv.name";
// func, const, var and type names as spelled), or an error when the file
// cannot be parsed — before the move that is add_providers.go not existing.
func addProvidersTopLevel(path string) (map[string]bool, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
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
				}
			}
		}
	}
	return names, nil
}

// TestProviderHelpersLiveInAddProvidersFile guards the GH-1699 move: every
// declaration of the provider discovery and sign-in notice unit is declared
// in add_providers.go and no longer in add.go — the placement the extraction
// asked for, and nothing about what else either file may declare. The one
// package clause is not asserted here: files with differing package clauses
// in one directory fail to build, so go build and this test binary compiling
// are the tool that holds it. Before the move add_providers.go does not
// exist, so this test fails on the pre-change tree.
func TestProviderHelpersLiveInAddProvidersFile(t *testing.T) {
	add, err := addProvidersTopLevel("add.go")
	if err != nil {
		t.Fatalf("parse add.go: %v", err)
	}
	prov, err := addProvidersTopLevel("add_providers.go")
	if err != nil {
		t.Fatalf("parse add_providers.go: %v", err)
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
