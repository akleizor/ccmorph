package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strings"
	"testing"
)

// uiInputUnit is the fzf-search and line-input unit #1700 moved from ui.go
// into ui_input.go: the thirteen helpers the issue names, plus the
// declarations that serve only them — fzfChrome and fzfRowChrome (the fzf
// window's own size, used by fzfArgs and searchRows), fzfVersionRE (what
// fzfAtLeast parses), pickerHasTerminal (what search probes), fzfTheme (what
// search colors with) and the label method (what searchRows renders each row
// with). A method is keyed by receiver and name so the layout guard proves
// the method, not a same-named free function.
var uiInputUnit = []string{
	"func fzfArgs", "func fzfVersion", "func fzfAtLeast", "func ttyUsable",
	"method uiTheme.searchRows", "method uiTheme.search", "func publicRows",
	"method uiTheme.refuseNoTerminal", "func uiInput", "func uiInputShown",
	"func readLine", "func readKeyLine", "func uiConfirm",
	"method uiTheme.label",
	"const fzfChrome", "const fzfRowChrome", "var fzfVersionRE",
	"var pickerHasTerminal", "var fzfTheme",
}

// TestUIInputLayoutLivesInUIInput is the record of the boundary #1700 drew:
// every declaration of the unit resolves in ui_input.go and nowhere else, the
// file belongs to package cli, and it declares no exported symbol — the
// extraction stays mechanical and adds no surface.
func TestUIInputLayoutLivesInUIInput(t *testing.T) {
	t.Parallel()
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
	var input *ast.File
	for name, f := range p.Files {
		if path.Base(name) == "ui_input.go" {
			input = f
		}
	}
	if input == nil {
		t.Fatal("ui_input.go is not part of package cli")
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
	for _, want := range uiInputUnit {
		if at := declared[want]; at != "ui_input.go" {
			t.Errorf("%s is declared in %q, want ui_input.go", want, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range input.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("ui_input.go declares exported func %s", d.Name.Name)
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
						t.Errorf("ui_input.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}

// typeIdent is the named type of a receiver expression, a pointer stripped.
func typeIdent(e ast.Expr) *ast.Ident {
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	id, _ := e.(*ast.Ident)
	return id
}

// TestUIInputUnitKeepsNoSoleUseHelper closes the class the layout list can
// miss: a private helper that lives outside ui_input.go yet is reached only
// from production code inside it belongs to the unit and must move with it.
// Any unexported top-level declaration elsewhere in package cli with that
// shape fails here, so a future extraction cannot leave one behind the way
// #1700's first cut left the label method. Reference tracking is syntactic:
// a method is reached through selector expressions naming it, a free
// declaration through bare identifiers outside its own declaring position.
// Same-named fields and locals only ever add references, never hide one, so
// the guard can lag a rename but never excuse a straggler.
func TestUIInputUnitKeepsNoSoleUseHelper(t *testing.T) {
	t.Parallel()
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
		if at == "ui_input.go" {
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
			if file != "ui_input.go" {
				stranded = false
			}
		}
		if stranded {
			t.Errorf("%s is declared in %s but production code reaches it only from ui_input.go: it belongs to the moved unit", key, at)
		}
	}
}
