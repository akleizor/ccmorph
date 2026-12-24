package cli

// Guards and behavior pins for the GH-1737 extraction: the context helper
// unit — engineInt, withheld, projectionArgs and (*launcher).reportInvariant —
// must live in context_helpers.go, under the same package clause as
// context.go, and the focused tests here pin what those four helpers do.
// The guards place no rule on where context.go's other declarations live.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util"
)

// contextHelpersUnitDecls are the declarations the GH-1737 extraction moves
// out of context.go into context_helpers.go: the four context helpers the
// issue names. A method is keyed by receiver and name so the guard proves the
// method, not a same-named free function.
var contextHelpersUnitDecls = []string{
	"func engineInt", "func withheld", "func projectionArgs",
	"method launcher.reportInvariant",
}

// TestContextHelpersUnitLivesInContextHelpersFile is the record of the
// boundary #1737 draws: every declaration of the context helper unit resolves
// in context_helpers.go and nowhere else in package cli. Before the move
// context_helpers.go is not part of the package, so this test fails on the
// pre-change tree.
func TestContextHelpersUnitLivesInContextHelpersFile(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	if files["context_helpers.go"] == nil {
		t.Fatal("context_helpers.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range setupDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range contextHelpersUnitDecls {
		if at := declared[want]; at != "context_helpers.go" {
			t.Errorf("%s is declared in %q, want context_helpers.go", want, at)
		}
	}
}

// TestContextHelpersFileSamePackageClause guards that context_helpers.go joins
// cli's package exactly as context.go names it: cli holds one package clause,
// so the moved helpers stay package-private to cli and reachable from its
// tests.
func TestContextHelpersFileSamePackageClause(t *testing.T) {
	for _, path := range []string{"context.go", "context_helpers.go"} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if f.Name.Name != "cli" {
			t.Errorf("%s declares package %s, want the clause context.go uses (cli)", path, f.Name.Name)
		}
	}
}

// TestContextHelpersFileDeclaresNoExportedSymbols guards the GH-1737 promise
// that the extraction adds no exported API: every top-level declaration in
// context_helpers.go — function, method, and each name of a const, var or type
// block — stays package-private.
func TestContextHelpersFileDeclaresNoExportedSymbols(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "context_helpers.go", nil, 0)
	if err != nil {
		t.Fatalf("parse context_helpers.go: %v", err)
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				t.Errorf("context_helpers.go declares exported func %s", d.Name.Name)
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
						t.Errorf("context_helpers.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}

// TestEngineIntNormalizesEngineIntegers pins engineInt: a value the engine
// reads comes back as its plain decimal form (a grouped spelling normalized),
// and anything the engine rejects — unparseable, empty, non-positive — comes
// back as "".
func TestEngineIntNormalizesEngineIntegers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"200000", "200000"},
		{"100,000", "100000"},
		{"1e5", "100000"},
		{"abc", ""},
		{"", ""},
		{"0", ""},
		{"-5", ""},
	} {
		if got := engineInt(tc.in); got != tc.want {
			t.Errorf("engineInt(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestWithheldDefaultsToZeroAndHonorsEnv pins withheld: the fatal-withhold
// flag reads "0" when CCMORPH_WITHHOLD_FATAL carries nothing, and the
// variable's own value when it carries one.
func TestWithheldDefaultsToZeroAndHonorsEnv(t *testing.T) {
	t.Setenv("CCMORPH_WITHHOLD_FATAL", "")
	if got := withheld(); got != "0" {
		t.Errorf("withheld() with the variable unset-read = %q, want \"0\"", got)
	}
	t.Setenv("CCMORPH_WITHHOLD_FATAL", "1")
	if got := withheld(); got != "1" {
		t.Errorf("withheld() with CCMORPH_WITHHOLD_FATAL=1 = %q, want \"1\"", got)
	}
}

// TestProjectionArgsPreservesOptionsAndAppendsStrips pins projectionArgs: the
// launch's options lead in their own order, every penv entry with an "=" adds
// one --strip <key> pair after them, an entry without "=" adds nothing, and
// the caller's option slice is not the answer's backing store.
func TestProjectionArgsPreservesOptionsAndAppendsStrips(t *testing.T) {
	t.Parallel()
	opts := []string{"--acw", "200000", "--model-acw", "{}"}
	got := projectionArgs(opts, []string{"A=1", "junk", "B=", "C=2"})
	want := []string{"--acw", "200000", "--model-acw", "{}", "--strip", "A", "--strip", "B", "--strip", "C"}
	if !slices.Equal(got, want) {
		t.Fatalf("projectionArgs = %q, want %q", got, want)
	}
	if !slices.Equal(opts, []string{"--acw", "200000", "--model-acw", "{}"}) {
		t.Fatalf("caller's opts were mutated: %q", opts)
	}
	if got := projectionArgs(nil, nil); len(got) != 0 {
		t.Fatalf("projectionArgs(nil, nil) = %q, want no args", got)
	}
}

// TestReportInvariantWarnsDisguisedAndMultilineUnsafe pins reportInvariant: a
// disguised record warns once naming the profile and the suggested id, an
// unsafe record warns once per non-empty line, and records of other kinds
// print nothing. A warning, never a refusal: the launcher keeps running.
func TestReportInvariantWarnsDisguisedAndMultilineUnsafe(t *testing.T) {
	l := &launcher{}
	saved := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	l.reportInvariant("p", []util.Record{
		{Kind: "disguised", Text: "claude-opus-5-5"},
		{Kind: "unsafe", Text: "first line\n\nsecond line\n"},
		{Kind: "policy", Text: "75"},
	})
	w.Close()
	os.Stderr = saved
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	want := []string{
		"ccmorph: 'p' uses a disguised model id (capped at 200k) — select claude-opus-5-5",
		"ccmorph: 'p': first line",
		"ccmorph: 'p': second line",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("reportInvariant printed\n%q\nwant\n%q", got, want)
	}
}
