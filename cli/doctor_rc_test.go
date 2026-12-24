package cli

// Guards for the GH-1719 extraction: the remote-control supervisor health
// unit must live in doctor_rc.go, while the pre-existing cli and pytest tests
// keep exercising its behavior untouched.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strings"
	"testing"
)

// remoteControlUnit is the unit #1719 moved from doctor.go into doctor_rc.go:
// the two declarations the issue names, plus the one private type that serves
// only them — hostedSupervisor, the supervisor identity doctorRemoteControl
// decodes from hosted.json and hostedSupervisorRuns takes. A method is keyed
// by receiver and name so the layout guard proves the method, not a
// same-named free function.
var remoteControlUnit = []string{
	"type hostedSupervisor",
	"func hostedSupervisorRuns",
	"method launcher.doctorRemoteControl",
}

// TestRemoteControlUnitLivesInDoctorRCFile is the record of the boundary #1719
// drew: every declaration of the unit resolves in doctor_rc.go and nowhere
// else — a declaration in any other file, or declared twice anywhere, fails —
// and the file declares no exported symbol: the extraction stays mechanical
// and adds no surface. Before the move doctor_rc.go does not exist, so this
// test fails on the pre-change tree.
func TestRemoteControlUnitLivesInDoctorRCFile(t *testing.T) {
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
	var rc *ast.File
	for name, f := range p.Files {
		if path.Base(name) == "doctor_rc.go" {
			rc = f
		}
	}
	if rc == nil {
		t.Fatal("doctor_rc.go is not part of package cli")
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
	for _, want := range remoteControlUnit {
		if at := declared[want]; at != "doctor_rc.go" {
			t.Errorf("%s is declared in %q, want doctor_rc.go and nowhere else", want, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range rc.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("doctor_rc.go declares exported func %s", d.Name.Name)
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
						t.Errorf("doctor_rc.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}

// TestRemoteControlUnitKeepsNoSoleUseHelper closes the class the layout list
// can miss: a private helper that lives outside doctor_rc.go yet is reached
// only from production code inside it belongs to the unit and must move with
// it. Any unexported top-level declaration elsewhere in package cli with that
// shape fails here, so the extraction cannot strand the unit's own helper
// behind the moved block. Reference tracking is syntactic: a method is
// reached through selector expressions naming it, a free declaration through
// bare identifiers outside its own declaring position. Same-named fields and
// locals only ever add references, never hide one, so the guard can lag a
// rename but never excuse a straggler.
func TestRemoteControlUnitKeepsNoSoleUseHelper(t *testing.T) {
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
		if at == "doctor_rc.go" {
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
			if file != "doctor_rc.go" {
				stranded = false
			}
		}
		if stranded {
			t.Errorf("%s is declared in %s but production code reaches it only from doctor_rc.go: it belongs to the moved unit", key, at)
		}
	}
}
