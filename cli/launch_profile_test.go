package cli

// Guards for the GH-1724 extraction: the profile-config read/write and
// active-resolution unit must live in launch_profile.go, while the pre-existing
// cli and pytest tests keep exercising its behavior untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strings"
	"testing"
)

// profileUnit is the unit #1724 moved from launch.go into launch_profile.go:
// the eighteen declarations the issue names — the file-ownership predicate,
// the conf path, the exact-spelling and case-twin resolvers, the active-file
// readers and the one answer to which profile runs by default, the conf
// read/write family, the settings-source readers, withEnv for the readers that
// take their state from the environment, and the store-arg builder — plus the
// one private type confMemo that serves only the conf read family and moves
// with it, the way #1719's hostedSupervisor moved with its two readers. A
// method is keyed by receiver and name so the layout guard proves the method,
// not a same-named free function.
var profileUnit = []string{
	"func owned", "method launcher.conf", "method launcher.exists",
	"method launcher.caseTwin", "method launcher.readActiveFile",
	"method launcher.readActiveSpelling", "method launcher.readActive",
	"method launcher.resolveDefault", "method launcher.readRaw",
	"method launcher.readQuiet", "type confMemo", "method launcher.readProfile",
	"method launcher.writeConf", "method launcher.read",
	"method launcher.profileLayer", "method launcher.canonical",
	"method launcher.settingsSources", "func withEnv",
	"method launcher.storeArgs",
}

// TestProfileUnitLivesInLaunchProfileFile witnesses the move #1724 asks for:
// each of the unit's declarations resolves in launch_profile.go and nowhere
// else — a declaration in any other file, or declared twice anywhere, fails —
// and the file declares no exported symbol, so the extraction adds no surface.
// Before the move launch_profile.go does not exist, so this test fails on the
// pre-change tree.
func TestProfileUnitLivesInLaunchProfileFile(t *testing.T) {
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
		if path.Base(name) == "launch_profile.go" {
			unit = f
		}
	}
	if unit == nil {
		t.Fatal("launch_profile.go is not part of package cli")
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
	for _, want := range profileUnit {
		if at := declared[want]; at != "launch_profile.go" {
			t.Errorf("%s is declared in %q, want launch_profile.go and nowhere else", want, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range unit.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("launch_profile.go declares exported func %s", d.Name.Name)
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
						t.Errorf("launch_profile.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}
