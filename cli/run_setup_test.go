package cli

// Guard for the GH-1709 extraction: the listing-cache, project-picker and
// profile-setup unit must live in run_setup.go, its sole-use helpers with it,
// while the pre-existing cli tests keep exercising its behavior untouched.

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// setupUnitDecls are the declarations the GH-1709 extraction moves out of
// run.go into run_setup.go: the fourteen listing, picker and profile-setup
// helpers the issue names, plus the declarations that serve only them — the
// pickerOutcome type with its three pass verdicts (what projectPicker returns
// and awaitListing's caller switches on), gatewayListingRetries and
// gatewayListingPause (the bounds awaitListing waits by), and the livePolicy
// type with liveRefuse/liveSilent/liveNote (the live-lock policies setupDir,
// holdLive and takeLive take). A method is keyed by receiver and name so the
// guard proves the method, not a same-named free function.
var setupUnitDecls = []string{
	"func authKey", "func listingKey",
	"method launcher.listed", "method launcher.listing", "method launcher.forgetListing",
	"method launcher.awaitListing", "method launcher.projectPicker",
	"method launcher.profileEnvironment", "method launcher.setupDir",
	"method launcher.holdLive", "method launcher.takeLive", "method launcher.prelaunch",
	"method launcher.foldSettings", "method launcher.settingsArgv",
	"type pickerOutcome", "const pickerDone", "const pickerRefused", "const pickerUnreached",
	"const gatewayListingRetries", "const gatewayListingPause",
	"type livePolicy", "const liveRefuse", "const liveSilent", "const liveNote",
}

// setupParsePackage parses the non-test files of this directory as one
// package, keyed by base file name.
func setupParsePackage() (*token.FileSet, map[string]*ast.File, error) {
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

// setupDeclNames are the guard's keys for a declaration: "func N",
// "method T.N", or the const/var/type keyword with each name as spelled.
func setupDeclNames(d ast.Decl) []string {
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

// TestRunSetupLayoutLivesInRunSetup is the record of the boundary #1709
// draws: every declaration of the listing, picker and profile-setup unit
// resolves in run_setup.go and nowhere else, the file belongs to package cli,
// and it declares no exported symbol — the extraction stays mechanical and
// adds no surface. Before the move run_setup.go is not part of the package,
// so this test fails on the pre-change tree.
func TestRunSetupLayoutLivesInRunSetup(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	setup := files["run_setup.go"]
	if setup == nil {
		t.Fatal("run_setup.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range setupDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range setupUnitDecls {
		if at := declared[want]; at != "run_setup.go" {
			t.Errorf("%s is declared in %q, want run_setup.go", want, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range setup.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("run_setup.go declares exported func %s", d.Name.Name)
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
						t.Errorf("run_setup.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}

// TestRunSetupUnitKeepsNoSoleUseHelper closes the class the layout list can
// miss: a private helper that lives outside run_setup.go yet is reached only
// from production code inside it belongs to the unit and must move with it.
// Any unexported top-level declaration elsewhere in package cli with that
// shape fails here, so the extraction cannot leave one behind the way #1700's
// first cut left the label method. Reference tracking is syntactic: a method
// is reached through selector expressions naming it, a free declaration
// through bare identifiers outside its own declaring position. Same-named
// fields and locals only ever add references, never hide one, so the guard
// can lag a rename but never excuse a straggler.
func TestRunSetupUnitKeepsNoSoleUseHelper(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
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
	for key, at := range candidates {
		if at == "run_setup.go" {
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
			if file != "run_setup.go" {
				stranded = false
			}
		}
		if stranded {
			t.Errorf("%s is declared in %s but production code reaches it only from run_setup.go: it belongs to the moved unit", key, at)
		}
	}
}

func TestPrelaunchEscalatesPastIgnoredSIGALRM(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	l := &launcher{profileDirs: filepath.Join(dir, "profiles")}

	t.Run("normal hook completes", func(t *testing.T) {
		outFile := filepath.Join(dir, "ran")
		t.Setenv("CCMORPH_PRELAUNCH", exe)
		t.Setenv("CCMORPH_TEST_PRELAUNCH_MODE", "ok")
		t.Setenv("CCMORPH_TEST_PRELAUNCH_OUT", outFile)
		l.prelaunch("demo")
		got, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read hook output: %v", err)
		}
		cwd, _ := os.Getwd()
		want := "prelaunch|" + cwd + "|" + filepath.Join(l.profileDirs, "demo")
		if string(got) != want {
			t.Fatalf("hook output = %q, want %q", string(got), want)
		}
	})

	t.Run("hook ignoring SIGALRM is killed after grace", func(t *testing.T) {
		origTimeout, origGrace := prelaunchTimeout, prelaunchGrace
		prelaunchTimeout, prelaunchGrace = 250*time.Millisecond, 100*time.Millisecond
		t.Cleanup(func() { prelaunchTimeout, prelaunchGrace = origTimeout, origGrace })

		pidFile := filepath.Join(dir, "pid")
		t.Setenv("CCMORPH_PRELAUNCH", exe)
		t.Setenv("CCMORPH_TEST_PRELAUNCH_MODE", "ignore-alrm")
		t.Setenv("CCMORPH_TEST_PRELAUNCH_OUT", pidFile)
		l.prelaunch("demo")

		raw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("hook never started (missing pidfile): %v", err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			t.Fatalf("invalid pid %q: %v", string(raw), err)
		}
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("hook pid %d still alive after prelaunch returned (kill 0 err=%v)", pid, err)
		}
	})
}
