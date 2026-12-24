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

// TestRemoteControlUnitLivesInDoctorRCFile witnesses the move #1719 asks for,
// and nothing more: each of the unit's three declarations resolves in
// doctor_rc.go and nowhere else — a declaration in any other file, or
// declared twice anywhere, fails. Where any other declaration of the package
// lives — unrelated or future helpers included — is left entirely open.
// Before the move doctor_rc.go does not exist, so this test fails on the
// pre-change tree.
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
}
