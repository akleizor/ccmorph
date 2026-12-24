package cli

// Guards for the GH-1718 extraction: the help-formatting, word-wrapping and
// usage-text unit must live in main_help.go, while the pre-existing cli
// tests keep exercising its behavior untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strings"
	"testing"
)

// helpUnit is the unit #1718 moved from main.go into main_help.go: the
// help/usage declarations the issue names — the width a page wraps to, the
// word wrapper and body wrapper, the grid row a page prints, the page
// printers (usage, usageAt) and the two spellings a page resolves at print
// time (confDirSpelling, profileTemplate/templateNote) — plus helpAsked and
// usageLine, and the three private declarations that carry what the pages
// say: pickerNote and pickerTopics (the picker keys note and the pages it
// ends) and usageTopics, the usage text every page and every usage: line
// reads. A method is keyed by receiver and name so the layout guard proves
// the method, not a same-named free function.
var helpUnit = []string{
	"func helpAsked", "func usageLine", "func helpWidth", "func wrapWords",
	"func wrapBody", "func helpGrid", "method launcher.usage",
	"method launcher.confDirSpelling", "method launcher.profileTemplate",
	"method launcher.templateNote", "method launcher.usageAt",
	"const pickerNote", "var pickerTopics", "var usageTopics",
}

// parseCLIProduction parses package cli's non-test files, the way #1715's
// guard parses it: only production code says where a declaration lives and
// who reaches it.
func parseCLIProduction(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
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
	return fset, p.Files
}

// declaredIn maps every top-level func, method, const and var name of the
// parsed files to its declaring file's base name.
func declaredIn(fset *token.FileSet, files map[string]*ast.File) map[string]string {
	declared := map[string]string{}
	for _, f := range files {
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
	return declared
}

// TestHelpUnitLivesInMainHelpFile is the record of the boundary #1718 drew:
// every declaration of the unit resolves in main_help.go and nowhere else,
// and the file declares no exported symbol — the extraction stays
// mechanical and adds no surface. Before the move main_help.go does not
// exist, so this test fails on the pre-change tree.
func TestHelpUnitLivesInMainHelpFile(t *testing.T) {
	fset, files := parseCLIProduction(t)
	var mh *ast.File
	for name, f := range files {
		if path.Base(name) == "main_help.go" {
			mh = f
		}
	}
	if mh == nil {
		t.Fatal("main_help.go is not part of package cli")
	}
	declared := declaredIn(fset, files)
	for _, want := range helpUnit {
		if at := declared[want]; at != "main_help.go" {
			t.Errorf("%s is declared in %q, want main_help.go", want, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range mh.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("main_help.go declares exported func %s", d.Name.Name)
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
						t.Errorf("main_help.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}

// TestMainFileKeepsNoSoleUseHelper closes the class the layout list can miss:
// a private helper that lives in main.go yet is reached only from production
// code inside main_help.go belongs to the unit and must move with it, the
// way #1700's first cut left the label method behind #1715's unit. The scan
// covers main.go's own declarations, because main.go is the file this unit
// was extracted from: a private declaration another unit owns — say
// providerSignInHelpGroups, which #1699 pinned to add_providers.go and the
// add help page alone reads — stays with its family and is no straggler.
// Reference tracking is syntactic: a method is reached through selector
// expressions naming it, a free declaration through bare identifiers
// outside its own declaring position. Same-named fields and locals only ever
// add references, never hide one, so the guard can lag a rename but never
// excuse a straggler.
func TestMainFileKeepsNoSoleUseHelper(t *testing.T) {
	_, files := parseCLIProduction(t)
	mainHelp := false
	for name := range files {
		if path.Base(name) == "main_help.go" {
			mainHelp = true
		}
	}
	if !mainHelp {
		t.Fatal("main_help.go is not part of package cli")
	}
	// A declaration's own name position is not a call of it.
	ownName := map[token.Pos]bool{}
	// key is "method T.N" or "func|var N"; only main.go's unexported
	// declarations are candidates.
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
	for name, f := range files {
		file := path.Base(name)
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				ownName[d.Name.Pos()] = true
				if d.Name.IsExported() || file != "main.go" {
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
				}
				if kind == "" {
					continue
				}
				for _, s := range d.Specs {
					vs, ok := s.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, n := range vs.Names {
						ownName[n.Pos()] = true
						if !n.IsExported() && file == "main.go" {
							candidates[kind+" "+n.Name] = true
						}
					}
				}
			}
		}
	}
	for name, f := range files {
		file := path.Base(name)
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Field:
				for _, id := range n.Names {
					ownName[id.Pos()] = true
				}
			case *ast.ImportSpec:
				if n.Name != nil {
					ownName[n.Pos()] = true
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
			if file != "main_help.go" {
				stranded = false
			}
		}
		if stranded {
			t.Errorf("%s is declared in main.go but production code reaches it only from main_help.go: it belongs to the moved unit", key)
		}
	}
}
