package cli

// Guards for the GH-1729 extraction: the CLI flag/word parsing and
// terminal-prompt unit must live in config_helpers.go, under the same package
// clause as config.go, while the pre-existing cli and zsh tests keep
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

// configHelpersUnit is the unit #1729 moved from config.go into
// config_helpers.go: the eleven declarations the issue names — the -i/--interactive
// flag word, the one terminal-identity question, the value-line row count, the
// settable-setting word and explicit-key predicates, the leading --json mover,
// and the config prompt family — plus const configNeedsTerminal, the sentence
// configInputEnded speaks, which sits inside the issue's 523-593 block and
// moves with its helpers the way #1723's brewCellarRE moved with stableCore;
// its other reader, add_apikey.go, reaches it across files unchanged. The
// guard pins this named set and the file's export surface only: it places no
// rule on where config.go's other declarations live. A method is keyed by
// receiver and name so the guard proves the method, not a same-named free
// function — and keeps free func valueRows apart from menus.go's method
// launcher.valueRows, which stays there.
var configHelpersUnit = []string{
	"func interactive", "func sameTerminal", "func valueRows",
	"func settingWord", "func explicitKey", "func jsonLast",
	"method launcher.promptDefault", "const configNeedsTerminal",
	"method launcher.configInputEnded", "method launcher.configAsk",
	"method launcher.configAskShown", "method launcher.configConfirm",
}

// TestConfigHelpersUnitLivesInConfigHelpersFile witnesses the move #1729 asks
// for: each of the unit's declarations resolves in config_helpers.go and
// nowhere else — a declaration in any other file, or declared twice anywhere,
// fails — and the file declares no exported symbol, so the extraction adds no
// surface. Before the move config_helpers.go does not exist, so this test
// fails on the pre-change tree.
func TestConfigHelpersUnitLivesInConfigHelpersFile(t *testing.T) {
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
		if path.Base(name) == "config_helpers.go" {
			unit = f
		}
	}
	if unit == nil {
		t.Fatal("config_helpers.go is not part of package cli")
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
	for _, want := range configHelpersUnit {
		if at := declared[want]; at != "config_helpers.go" {
			t.Errorf("%s is declared in %q, want config_helpers.go and nowhere else", want, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range unit.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("config_helpers.go declares exported func %s", d.Name.Name)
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
						t.Errorf("config_helpers.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}
