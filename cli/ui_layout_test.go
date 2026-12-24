package cli

// Guards for the GH-1728 extraction: the terminal layout unit — text
// measurement, wrapping and row layout — must live in ui_layout.go, while the
// pre-existing cli tests keep exercising its behavior untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strings"
	"testing"
)

// layoutUnit is the unit #1728 moved from ui.go into ui_layout.go: the
// twenty-one declarations the issue names — the theme factory and its error
// line, the width measurement and control folding, the row cut and the
// window fit, the row ID and label-column widths, the answered-prompt fold
// count, the terminal size reader, and the theme's heading, row, cancelled
// and footer renderings with the row splitter and line eraser between them.
// A method is keyed by receiver and name so the layout guard proves the
// method, not a same-named free function.
var layoutUnit = []string{
	"func rgb", "func themeFor", "func uiErr",
	"func cells", "func noCntrl", "func fit", "func visible",
	"func rowID", "func labelWidth", "func columnWidth", "func typedLines",
	"func termSize", "method uiTheme.heading", "func wrapDetail",
	"func visibleWindow", "func rowHeight", "method uiTheme.rowLines",
	"func splitRows", "method uiTheme.cancelled", "func eraseLines",
	"method uiTheme.footLine",
}

// TestLayoutUnitLivesInUILayoutFile witnesses the move #1728 asks for, and
// nothing more: each of the unit's twenty-one declarations resolves in
// ui_layout.go and nowhere else — a declaration in any other file, or
// declared twice anywhere, fails — and ui_layout.go declares no exported
// symbol, so the extraction adds no surface. Where any other declaration of
// the package lives — the uiTheme type, the menu margins and the rest of
// ui.go included — is left entirely open. Before the move ui_layout.go does
// not exist, so this test fails on the pre-change tree.
func TestLayoutUnitLivesInUILayoutFile(t *testing.T) {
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
	var unit *ast.File
	for name, f := range p.Files {
		if path.Base(name) == "ui_layout.go" {
			unit = f
		}
	}
	if unit == nil {
		t.Fatal("ui_layout.go is not part of package cli")
	}
	// A second declaration of one name would make "and nowhere else" a
	// question of which file a map happens to keep, so duplicates are
	// recorded as their own answer and refused below.
	const twice = "*"
	declared := map[string]string{}
	add := func(key, file string) {
		if _, seen := declared[key]; seen {
			declared[key] = twice // any second declaration, same file or not
			return
		}
		declared[key] = file
	}
	for _, f := range p.Files {
		file := path.Base(fset.Position(f.Pos()).Filename)
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					add("func "+d.Name.Name, file)
					continue
				}
				if len(d.Recv.List) == 1 {
					if id := typeIdent(d.Recv.List[0].Type); id != nil {
						add("method "+id.Name+"."+d.Name.Name, file)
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
					switch s := s.(type) {
					case *ast.ValueSpec:
						for _, n := range s.Names {
							add(kind+" "+n.Name, file)
						}
					case *ast.TypeSpec:
						add(kind+" "+s.Name.Name, file)
					}
				}
			}
		}
	}
	if len(layoutUnit) != 21 {
		t.Errorf("layoutUnit lists %d declarations, want the issue's 21", len(layoutUnit))
	}
	for _, want := range layoutUnit {
		if at := declared[want]; at != "ui_layout.go" {
			t.Errorf("%s is declared in %q, want ui_layout.go and nowhere else", want, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range unit.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("ui_layout.go declares exported func %s", d.Name.Name)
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
						t.Errorf("ui_layout.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}
