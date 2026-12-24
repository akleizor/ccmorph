package cli

// Guards for the GH-1715 extraction: the API-key preset, storage and endpoint
// unit must live in add_apikey.go, while the pre-existing cli tests keep
// exercising its behavior untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strings"
	"testing"
)

// apiKeyUnit is the unit #1715 moved from add.go into add_apikey.go: the
// thirteen API-key onboarding declarations the issue names, plus the four
// private declarations that serve only them — endpointQuestion and
// endpointRefusal, the custom endpoint's one question and its whole refusal,
// and urlHostShape with looksLikeURL, the typed-address shape the provider
// picker's hint reads. A method is keyed by receiver and name so the layout
// guard proves the method, not a same-named free function.
var apiKeyUnit = []string{
	"func cleanCredential", "func credentialSpace", "func addInputEnded",
	"method launcher.addAsk", "method launcher.askCredential",
	"method launcher.presets", "func tierColumns",
	"func credentialLocation", "func apiKeyStorageSuffix",
	"var urlHostShape", "func looksLikeURL",
	"const endpointQuestion", "const endpointRefusal", "func endpointUsable",
	"method launcher.addAPIKey", "func shownEndpoint", "method launcher.checkKey",
}

// TestAPIKeyHelpersLiveInAddAPIKeyFile is the record of the boundary #1715
// drew: every declaration of the unit resolves in add_apikey.go and nowhere
// else, and the file declares no exported symbol — the extraction stays
// mechanical and adds no surface. Before the move add_apikey.go does not
// exist, so this test fails on the pre-change tree.
func TestAPIKeyHelpersLiveInAddAPIKeyFile(t *testing.T) {
	fset := token.NewFileSet()
	pkg, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !fi.IsDir() && !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := pkg["cli"]
	if p == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	var ak *ast.File
	for name, f := range p.Files {
		if path.Base(name) == "add_apikey.go" {
			ak = f
		}
	}
	if ak == nil {
		t.Fatal("add_apikey.go is not part of package cli")
	}
	declared := map[string]string{}
	for _, f := range p.Files {
		file := path.Base(fset.Position(f.Pos()).Filename)
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					declared["func "+d.Name.Name] = file
					continue
				}
				if len(d.Recv.List) == 1 {
					if id := typeIdent(d.Recv.List[0].Type); id != nil {
						declared["method "+id.Name+"."+d.Name.Name] = file
					}
				}
			case *ast.GenDecl:
				kind := ""
				switch d.Tok {
				case token.CONST:
					kind = "const"
				case token.VAR:
					kind = "var"
				}
				if kind == "" {
					continue
				}
				for _, s := range d.Specs {
					if vs, ok := s.(*ast.ValueSpec); ok {
						for _, n := range vs.Names {
							declared[kind+" "+n.Name] = file
						}
					}
				}
			}
		}
	}
	for _, want := range apiKeyUnit {
		if at := declared[want]; at != "add_apikey.go" {
			t.Errorf("%s is declared in %q, want add_apikey.go", want, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range ak.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("add_apikey.go declares exported func %s", d.Name.Name)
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
						t.Errorf("add_apikey.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}

// TestAddAPIKeyUnitKeepsNoSoleUseHelper closes the class the layout list can
// miss: a private helper that lives outside add_apikey.go yet is reached only
// from production code inside it belongs to the unit and must move with it.
// Any unexported top-level declaration elsewhere in package cli with that
// shape fails here, so the extraction cannot leave the unit's own helper
// behind the way #1700's first cut left the label method. Reference tracking
// is syntactic: a method is reached through selector expressions naming it, a
// free declaration through bare identifiers outside its own declaring
// position. Same-named fields and locals only ever add references, never hide
// one, so the guard can lag a rename but never excuse a straggler.
func TestAddAPIKeyUnitKeepsNoSoleUseHelper(t *testing.T) {
	fset := token.NewFileSet()
	pkg, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !fi.IsDir() && !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := pkg["cli"]
	if p == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	// A declaration's own name position is not a call of it.
	ownName := map[token.Pos]bool{}
	// key is "method T.N" or "func|var|const|type N"; value is the declaring
	// file, for unexported declarations only.
	candidates := map[string]string{}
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
	for name, f := range p.Files {
		file := path.Base(name)
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				ownName[d.Name.Pos()] = true
				if d.Name.IsExported() {
					continue
				}
				if d.Recv == nil {
					candidates["func "+d.Name.Name] = file
					continue
				}
				if len(d.Recv.List) == 1 {
					if id := typeIdent(d.Recv.List[0].Type); id != nil {
						candidates["method "+id.Name+"."+d.Name.Name] = file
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
						ownName[s.Name.Pos()] = true
						ids = []*ast.Ident{s.Name}
					}
					for _, id := range ids {
						ownName[id.Pos()] = true
						if !id.IsExported() {
							candidates[kind+" "+id.Name] = file
						}
					}
				}
			}
		}
	}
	for name, f := range p.Files {
		file := path.Base(name)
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
	for key, at := range candidates {
		if at == "add_apikey.go" {
			continue
		}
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
			if file != "add_apikey.go" {
				stranded = false
			}
		}
		if stranded {
			t.Errorf("%s is declared in %s but production code reaches it only from add_apikey.go: it belongs to the moved unit", key, at)
		}
	}
}
