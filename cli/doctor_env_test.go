package cli

// Guards for the GH-1733 extraction: the sign-in status, environment check
// and credential-storage unit must live in doctor_env.go, while the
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

// doctorEnvUnit is the unit #1733 moves from doctor.go into doctor_env.go:
// the six declarations the issue names — the bounded sign-in probe, the
// sub-account sign-in verdict, the status-line printer, the claude-executable
// row, the fresh-install environment check, and the credential-storage row.
// A method is keyed by receiver and name so the guard proves the method, not
// a same-named free function.
var doctorEnvUnit = []string{
	"method launcher.signInStatus", "func subSignInVerdict", "method launcher.status",
	"method launcher.doctorClaude", "method launcher.doctorEnvironment", "func credentialStorageRow",
}

// TestDoctorEnvUnitLivesInDoctorEnvFile witnesses the move #1733 asks for,
// and nothing more: each of the unit's six declarations resolves in
// doctor_env.go and nowhere else — a declaration in any other file, or
// declared twice anywhere, fails — and doctor_env.go declares no exported
// symbol, so the extraction adds no surface. Where any other declaration of
// the package lives — authStatusDeadline, doctorVerb, doctor and the rest of
// doctor.go included — is left entirely open. Before the move doctor_env.go
// does not exist, so this test fails on the pre-change tree.
func TestDoctorEnvUnitLivesInDoctorEnvFile(t *testing.T) {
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
		if path.Base(name) == "doctor_env.go" {
			unit = f
		}
	}
	if unit == nil {
		t.Fatal("doctor_env.go is not part of package cli")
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
	for _, want := range doctorEnvUnit {
		if at := declared[want]; at != "doctor_env.go" {
			t.Errorf("%s is declared in %q, want doctor_env.go and nowhere else", want, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range unit.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("doctor_env.go declares exported func %s", d.Name.Name)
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
						t.Errorf("doctor_env.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}
