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
// fzfAtLeast parses), pickerHasTerminal (what search probes) and fzfTheme
// (what search colors with). A method is keyed by receiver and name so the
// layout guard proves the method, not a same-named free function.
var uiInputUnit = []string{
	"func fzfArgs", "func fzfVersion", "func fzfAtLeast", "func ttyUsable",
	"method uiTheme.searchRows", "method uiTheme.search", "func publicRows",
	"method uiTheme.refuseNoTerminal", "func uiInput", "func uiInputShown",
	"func readLine", "func readKeyLine", "func uiConfirm",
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
