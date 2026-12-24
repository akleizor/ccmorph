package cli

// Guards for the GH-1755 extraction: the two pure sign-in menu helpers —
// signInInputEnded and methodAction — moved from add.go to add_menu.go, and
// their answers are pinned here. The placement guard names only those two
// declarations; it asserts nothing else about add.go's layout, as the issue
// asks (#1755 acceptance criterion 3).

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// addMenuMovedDecls are the declarations the GH-1755 extraction moved from
// add.go to add_menu.go.
var addMenuMovedDecls = []string{"signInInputEnded", "methodAction"}

// addMenuTopLevelFuncs returns the names of every top-level function declared
// in the named source file of this package, or an error when the file cannot
// be parsed — before the move, that is add_menu.go not existing.
func addMenuTopLevelFuncs(path string) (map[string]bool, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil {
			names[fn.Name.Name] = true
		}
	}
	return names, nil
}

// TestAddMenuMovedDeclsLiveInAddMenu guards the placement the extraction asked
// for: each moved helper is declared in add_menu.go and no longer in add.go.
// The one package clause is not asserted: files with differing package clauses
// in one directory fail to build, so this test binary compiling is the tool
// that holds it. Before the move add_menu.go does not exist, so this test
// fails on the pre-change tree.
func TestAddMenuMovedDeclsLiveInAddMenu(t *testing.T) {
	add, err := addMenuTopLevelFuncs("add.go")
	if err != nil {
		t.Fatalf("parse add.go: %v", err)
	}
	menu, err := addMenuTopLevelFuncs("add_menu.go")
	if err != nil {
		t.Fatalf("parse add_menu.go: %v", err)
	}
	for _, name := range addMenuMovedDecls {
		if !menu[name] {
			t.Errorf("%s is not declared in add_menu.go", name)
		}
		if add[name] {
			t.Errorf("%s is still declared in add.go", name)
		}
	}
}

// TestMethodActionAnswers pins every sign-in menu answer methodAction accepts:
// the three fixed rows first by number and by each spelling, provider numbers,
// provider names case-insensitively, the sub* prefix fallback, and the More
// sign-ins row only while the bridge is off PATH (#727).
func TestMethodActionAnswers(t *testing.T) {
	two := []string{"clip", "agy"}
	one := []string{"token"}
	cases := []struct {
		choice     string
		providers  []string
		haveBridge bool
		kind       string
		provider   string
		ok         bool
	}{
		// Fixed rows: number first, then each spelling the row accepts.
		{"1", nil, true, "sub", "", true},
		{"sub", nil, true, "sub", "", true},
		{"subscription", nil, true, "sub", "", true},
		{"2", nil, true, "token", "", true},
		{"token", nil, true, "token", "", true},
		{"oauth_token", nil, true, "token", "", true},
		{"oauth-token", nil, true, "token", "", true},
		{"3", nil, true, "apikey", "", true},
		{"apikey", nil, true, "apikey", "", true},
		{"api_key", nil, true, "apikey", "", true},
		{"api-key", nil, true, "apikey", "", true},
		// Provider numbers: 4 up to the last provider; the next number is the
		// More row's only when that row is on the menu (bridge off PATH).
		{"4", two, true, "provider", "clip", true},
		{"5", two, true, "provider", "agy", true},
		{"6", two, true, "", "", false},
		{"6", two, false, "more", "", true},
		{"4", nil, false, "more", "", true},
		{"4", nil, true, "", "", false},
		{"3", two, true, "apikey", "", true},
		{"7", two, true, "", "", false},
		{"0", two, true, "", "", false},
		{"-1", two, true, "", "", false},
		// Provider names answer case-insensitively, but the fixed rows answer
		// first: a provider that could also answer "token" keeps resolving to
		// the token row it always did.
		{"clip", two, true, "provider", "clip", true},
		{"AGY", two, false, "provider", "agy", true},
		{"token", one, true, "token", "", true},
		// Sub prefix fallback, after the provider list missed.
		{"subscribe", two, true, "sub", "", true},
		{"subway", nil, false, "sub", "", true},
		// More sign-ins exists without the bridge alone; with the bridge on
		// PATH it is no answer at all and the menu re-asks.
		{"more", two, false, "more", "", true},
		{"more", two, true, "", "", false},
		// Words no row carries — q included, which the menu loop takes before
		// this match — answer nothing.
		{"agy x", two, true, "", "", false},
		{"q", nil, false, "", "", false},
		{"", nil, false, "", "", false},
	}
	for _, c := range cases {
		kind, provider, ok := methodAction(c.choice, c.providers, c.haveBridge)
		if kind != c.kind || provider != c.provider || ok != c.ok {
			t.Errorf("methodAction(%q, %v, %v) = (%q, %q, %v), want (%q, %q, %v)",
				c.choice, c.providers, c.haveBridge, kind, provider, ok,
				c.kind, c.provider, c.ok)
		}
	}
}

// TestSignInInputEndedNamesPipedAnswer pins the refusal the first add menu
// gives a piped stream that ends: the reason, the profile's own name, and one
// runnable example answer (#1246) — and never a spelled credential (#5).
func TestSignInInputEndedNamesPipedAnswer(t *testing.T) {
	for _, name := range []string{"myprof", "a-b_1"} {
		got := signInInputEnded(name)
		want := "selection needs a terminal; pass the value directly: pipe one answer per line to ccmorph add " +
			name + " (for example, 2 then the Claude token)"
		if got != want {
			t.Errorf("signInInputEnded(%q) = %q, want %q", name, got, want)
		}
		if strings.Contains(got, "sk-ant") {
			t.Errorf("signInInputEnded(%q) spells a credential: %q", name, got)
		}
	}
}
