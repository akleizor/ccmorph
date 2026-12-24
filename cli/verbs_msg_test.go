package cli

// Guards for the GH-1759 extraction: the four pure profile-message helpers —
// providerLabel, noProfilesMsg, caseClashMsg and existsMsg — moved out of
// verbs.go into verbs_msg.go, and their answers are pinned here. The placement
// guard names only those four declarations; it asserts nothing else about
// verbs.go's layout, as the issue asks (#1759 acceptance criteria 1 and 3).

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/ctxwindow"
)

// verbsMsgMovedFuncs and verbsMsgMovedConsts are the declarations the GH-1759
// extraction moved from verbs.go to verbs_msg.go.
var (
	verbsMsgMovedFuncs  = []string{"providerLabel", "caseClashMsg", "existsMsg"}
	verbsMsgMovedConsts = []string{"noProfilesMsg"}
)

// verbsMsgTopLevelNames returns the names of every top-level function without a
// receiver and every top-level const declared in the named source file of this
// package, or an error when the file cannot be parsed — before the move, that
// is verbs_msg.go not existing.
func verbsMsgTopLevelNames(path string) (map[string]bool, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				names[d.Name.Name] = true
			}
		case *ast.GenDecl:
			if d.Tok != token.CONST {
				continue
			}
			for _, spec := range d.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, n := range vs.Names {
						names[n.Name] = true
					}
				}
			}
		}
	}
	return names, nil
}

// TestVerbsMsgPlacement guards the placement the extraction asked for: each
// moved helper is declared in verbs_msg.go and no longer in verbs.go, and the
// moved const is still the one sentence owned by ctxwindow. The one package
// clause is not asserted: files with differing package clauses in one
// directory fail to build, so this test binary compiling is the tool that
// holds it. Before the move verbs_msg.go does not exist, so this test fails on
// the pre-change tree.
func TestVerbsMsgPlacement(t *testing.T) {
	verbs, err := verbsMsgTopLevelNames("verbs.go")
	if err != nil {
		t.Fatalf("parse verbs.go: %v", err)
	}
	msg, err := verbsMsgTopLevelNames("verbs_msg.go")
	if err != nil {
		t.Fatalf("parse verbs_msg.go: %v", err)
	}
	for _, name := range verbsMsgMovedFuncs {
		if !msg[name] {
			t.Errorf("%s is not declared in verbs_msg.go", name)
		}
		if verbs[name] {
			t.Errorf("%s is still declared in verbs.go", name)
		}
	}
	for _, name := range verbsMsgMovedConsts {
		if !msg[name] {
			t.Errorf("%s is not declared in verbs_msg.go", name)
		}
		if verbs[name] {
			t.Errorf("%s is still declared in verbs.go", name)
		}
	}
	if noProfilesMsg != ctxwindow.NoProfilesMsg {
		t.Errorf("noProfilesMsg no longer says the sentence owned by ctxwindow: %q", noProfilesMsg)
	}
}

// TestExistsMsg pins every answer add gives for a name already taken (#391):
// the browser sign-ins (sub and provider) hear login and config and never rm,
// apikey and token each name the thing their config changes and offer starting
// over, and any other type — an empty or broken conf type included — takes the
// plain config line with the same offer. Every line is pinned by exact string.
func TestExistsMsg(t *testing.T) {
	name := "work"
	restart := "To start over instead: ccmorph rm work deletes the profile and its saved credential for good, then ccmorph add work"
	cases := []struct {
		typ  string
		want []string
	}{
		{"sub", []string{
			"'work' already exists. Sign in to it again: ccmorph login work",
			"To change its model or effort: ccmorph config work",
		}},
		{"provider", []string{
			"'work' already exists. Sign in to it again: ccmorph login work",
			"To change its model or effort: ccmorph config work",
		}},
		{"apikey", []string{
			"'work' already exists. To change its key, endpoint, model or effort: ccmorph config work",
			restart,
		}},
		{"token", []string{
			"'work' already exists. To replace its token or change its model or effort: ccmorph config work",
			restart,
		}},
		{"", []string{
			"'work' already exists. To change it: ccmorph config work",
			restart,
		}},
		// The branches are exact names: a type that merely starts like one
		// is no browser sign-in and takes the default answer.
		{"subscription", []string{
			"'work' already exists. To change it: ccmorph config work",
			restart,
		}},
	}
	for _, c := range cases {
		got := existsMsg(name, c.typ)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("existsMsg(%q, %q) = %q, want %q", name, c.typ, got, c.want)
		}
		// A browser sign-in is renewed by login and never hears rm; the other
		// answers name config in the same breath as their own line.
		if c.typ == "sub" || c.typ == "provider" {
			for _, line := range got {
				if strings.Contains(line, "ccmorph rm") {
					t.Errorf("existsMsg(%q, %q) offers rm to a browser sign-in: %q", name, c.typ, line)
				}
			}
		}
	}
}

// TestCaseClashMsg pins the one line a case-insensitive volume's clash gets:
// both names and the reason, a rename prompt — and never an rm that would
// delete the profile it clashes with.
func TestCaseClashMsg(t *testing.T) {
	got := caseClashMsg("Work", "work")
	want := "'Work' clashes with the existing profile 'work' (the names differ only by letter case). Choose another name."
	if got != want {
		t.Errorf("caseClashMsg(%q, %q) = %q, want %q", "Work", "work", got, want)
	}
	if strings.Contains(got, "ccmorph rm") {
		t.Errorf("caseClashMsg offers rm: %q", got)
	}
}

// TestVerbsMsgProviderLabel pins both halves of the label every provider screen
// reads: the manifest's own name while an external bridge driver answers for
// the provider, and profile.ProviderName's spelling when none does.
func TestVerbsMsgProviderLabel(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "drivers"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The shape add's own external-driver guard writes: a schema-1 manifest
	// whose Name is the label the driver asks to be called.
	spec := `{
        "schema_version":1,"provider":"demo","name":"Example Harness","binary":"fake-driver",
        "start_args":["{{port}}","--tmp={{tmp}}",
                      "{{profile}}","{{auth_dir}}","{{bridge_state}}"],
        "env_prefixes":["DEMO_"],"key_env":"DEMO_KEY","health_path":"/ready"
    }`
	if err := os.WriteFile(filepath.Join(dir, "drivers", "demo.json"), []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := providerLabel(dir, "demo"); got != "Example Harness" {
		t.Errorf("providerLabel with a driver manifest = %q, want %q", got, "Example Harness")
	}
	for _, c := range []struct{ provider, want string }{
		{"xai", "xAI"},
		{"anthropic", "Anthropic"},
	} {
		if got := providerLabel(dir, c.provider); got != c.want {
			t.Errorf("providerLabel with no manifest = %q, want %q", got, c.want)
		}
	}
}
