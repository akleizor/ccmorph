package cli

// Guard for the GH-1705 extraction as redrawn by GH-1758: the numbered-menu
// unit spans ui_numbered.go (the interactive painting and key loops with the
// sole-use declarations that serve them) and ui_numbered_helpers.go (the pure
// helpers), each declaration resolving in its named file, while the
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

// numberedUnitDecls are the declarations of the interactive half of the
// numbered-menu unit: the six declarations #1705 moved out of ui.go that
// #1758 left in ui_numbered.go — the painting and key loops, the hint
// numberedKeys echoes, and the receiptHeight method what numbered's fold
// erases a round with (#449). A method is keyed by receiver and name so the
// guard proves the method, not a same-named free function. The pure-helper
// half is pinned to ui_numbered_helpers.go by its sibling guard in
// ui_numbered_helpers_test.go.
var numberedUnitDecls = []string{
	"method uiTheme.numberList", "method uiTheme.numbered", "method uiTheme.numberedKeys",
	"const numberKeysHint", "method uiTheme.receiptHeight",
}

// numberedParsePackage parses the non-test files of this directory as one
// package, keyed by base file name.
func numberedParsePackage() (*token.FileSet, map[string]*ast.File, error) {
	fset := token.NewFileSet()
	pkg, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !fi.IsDir() && !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		return nil, nil, err
	}
	p := pkg["cli"]
	if p == nil {
		return nil, nil, nil
	}
	files := map[string]*ast.File{}
	for name, f := range p.Files {
		files[path.Base(name)] = f
	}
	return fset, files, nil
}

// numberedDeclNames are the guard's keys for a declaration: "func N",
// "method T.N", or the const/var/type keyword with each name as spelled.
func numberedDeclNames(d ast.Decl) []string {
	switch d := d.(type) {
	case *ast.FuncDecl:
		if d.Recv == nil {
			return []string{"func " + d.Name.Name}
		}
		if len(d.Recv.List) == 1 {
			if id := typeIdent(d.Recv.List[0].Type); id != nil {
				return []string{"method " + id.Name + "." + d.Name.Name}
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
		if kind != "" {
			var names []string
			for _, s := range d.Specs {
				var ids []*ast.Ident
				switch s := s.(type) {
				case *ast.ValueSpec:
					ids = s.Names
				case *ast.TypeSpec:
					ids = []*ast.Ident{s.Name}
				}
				for _, id := range ids {
					names = append(names, kind+" "+id.Name)
				}
			}
			return names
		}
	}
	return nil
}

// TestUINumberedLayoutLivesInUINumbered is the record of the boundary #1705
// draws and #1758 redraws: every declaration of the interactive half resolves
// in ui_numbered.go and nowhere else; the pure-helper half is pinned to
// ui_numbered_helpers.go by its sibling guard. Both files belong to package
// cli, and neither declares an exported symbol — the extraction stays
// mechanical and adds no surface. Before either move its file is not part of
// the package, so this test fails on a tree missing it.
func TestUINumberedLayoutLivesInUINumbered(t *testing.T) {
	t.Parallel()
	_, files, err := numberedParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	numbered := files["ui_numbered.go"]
	if numbered == nil {
		t.Fatal("ui_numbered.go is not part of package cli")
	}
	helpers := files["ui_numbered_helpers.go"]
	if helpers == nil {
		t.Fatal("ui_numbered_helpers.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range numberedDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range numberedUnitDecls {
		if at := declared[want]; at != "ui_numbered.go" {
			t.Errorf("%s is declared in %q, want ui_numbered.go", want, at)
		}
	}
	// The moved unit is not a surface: neither file declares an exported symbol.
	for _, f := range []struct {
		name string
		f    *ast.File
	}{{"ui_numbered.go", numbered}, {"ui_numbered_helpers.go", helpers}} {
		for _, d := range f.f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Name.IsExported() {
					t.Errorf("%s declares exported func %s", f.name, d.Name.Name)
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
							t.Errorf("%s declares exported %s", f.name, id.Name)
						}
					}
				}
			}
		}
	}
}

// TestUINumberedUnitKeepsNoSoleUseHelper closes the class the layout list can
// miss: a private helper that lives outside the unit's files (ui_numbered.go
// and, since #1758, ui_numbered_helpers.go) yet is reached only from
// production code inside them belongs to the unit and must move with it.
// Any unexported top-level declaration elsewhere in package cli with that
// shape fails here, so an extraction cannot leave one behind the way #1700's
// first cut left the label method. Reference tracking is syntactic: a method
// is reached through selector expressions naming it, a free declaration
// through bare identifiers outside its own declaring position. Same-named
// fields and locals only ever add references, never hide one, so the guard
// can lag a rename but never excuse a straggler.
func TestUINumberedUnitKeepsNoSoleUseHelper(t *testing.T) {
	t.Parallel()
	_, files, err := numberedParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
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
	for file, f := range files {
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
	// The unit's files after #1758: the interactive half and the pure half.
	// A declaration in neither, reached from production code only in them,
	// is a straggler of the unit.
	inUnit := map[string]bool{"ui_numbered.go": true, "ui_numbered_helpers.go": true}
	for key, at := range candidates {
		if inUnit[at] {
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
			if !inUnit[file] {
				stranded = false
			}
		}
		if stranded {
			t.Errorf("%s is declared in %s but production code reaches it only from the numbered-menu unit: it belongs to the moved unit", key, at)
		}
	}
}
