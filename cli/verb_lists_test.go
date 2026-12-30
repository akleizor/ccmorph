package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func realVerbs() []string {
	verbs := slices.Collect(maps.Keys(commandArity))
	slices.Sort(verbs)
	return verbs
}

// The command registry defines the public dispatch and reserved vocabulary.
func TestDispatchAnswersExactlyTheListedVerbs(t *testing.T) {
	t.Parallel()
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	cased := map[string]bool{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "dispatch" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			if c, ok := n.(*ast.CaseClause); ok {
				for _, e := range c.List {
					if lit, ok := e.(*ast.BasicLit); ok {
						w, _ := strconv.Unquote(lit.Value)
						if w != "" && !strings.HasPrefix(w, "_") && !strings.HasPrefix(w, "-") {
							cased[w] = true
						}
					}
				}
			}
			return true
		})
	}
	if len(cased) == 0 {
		t.Fatal("found no dispatch cases")
	}
	for w := range cased {
		if !slices.Contains(realVerbs(), w) {
			t.Errorf("dispatch has a public case for unlisted verb %q", w)
		}
	}
	handlers, err := parser.ParseFile(token.NewFileSet(), "verbs.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range handlers.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "verb" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			if c, ok := n.(*ast.CaseClause); ok {
				for _, expr := range c.List {
					if lit, ok := expr.(*ast.BasicLit); ok {
						w, _ := strconv.Unquote(lit.Value)
						if !strings.HasPrefix(w, "_") {
							cased[w] = true
						}
					}
				}
			}
			return true
		})
	}
	for _, w := range realVerbs() {
		if !cased[w] {
			t.Errorf("public verb %q has no dispatch handler", w)
		}
	}
	for w := range cased {
		if _, ok := commandArity[w]; !ok {
			t.Errorf("dispatch has unlisted public handler %q", w)
		}
	}
	want := map[string]bool{}
	for _, w := range realVerbs() {
		want[w] = true
	}
	for w := range sharedClaudeVerbs {
		if _, ok := commandArity[w]; !ok {
			t.Errorf("sharedClaudeVerbs lists %q, which has no public dispatch handler", w)
		}
		delete(want, w)
	}
	if !maps.Equal(ownVerbs(), want) {
		t.Errorf("reserved verbs = %v, want %v", ownVerbs(), want)
	}
}

func dispatchOutput(t *testing.T, l *launcher, args ...string) (string, string, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	out, rc := captureStdout(t, func() int { return l.dispatch(args) })
	os.Stderr = old
	w.Close()
	errText, _ := io.ReadAll(r)
	return out, string(errText), rc
}

func TestRetiredTopLevelVerbsAreUnknown(t *testing.T) {
	l := &launcher{dir: t.TempDir(), profileDirs: t.TempDir()}
	for _, word := range []string{"start", "default", "show", "cred", "creds", "secret", "key", "price", "context", "probe", "measure", "check"} {
		_, errText, rc := dispatchOutput(t, l, word, "work")
		if rc != 1 || !strings.Contains(errText, "unknown command '"+word+"'. Run: ccmorph --help") {
			t.Errorf("dispatch(%q): rc=%d stderr=%q", word, rc, errText)
		}
	}
}

func TestSubcommandHelpAnswersBeforeStateProvisioning(t *testing.T) {
	// Non-existent dir: --help must succeed without creating it.
	state := t.TempDir() + "/missing"
	l := &launcher{dir: state, profileDirs: t.TempDir() + "/missing-profiles"}
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"models", "price", "--help"}, "Usage: ccmorph models price <model>... [--json]"},
		{[]string{"models", "context", "--help"}, "Usage: ccmorph models context <profile> <model> [tokens|auto]"},
		{[]string{"models", "probe", "--help"}, "Usage: ccmorph models probe [profile] [options]"},
		{[]string{"doctor", "check", "--help"}, "Usage: ccmorph doctor check <profile> <model> [--json]"},
		{[]string{"help", "models", "probe"}, "Usage: ccmorph models probe [profile] [options]"},
		{[]string{"help", "doctor", "check"}, "Usage: ccmorph doctor check <profile> <model> [--json]"},
	}
	for _, tc := range cases {
		out, errText, rc := dispatchOutput(t, l, tc.args...)
		if rc != 0 {
			t.Errorf("dispatch(%v): rc = %d, stderr=%q", tc.args, rc, errText)
		}
		if !strings.HasPrefix(out, tc.want+"\n") {
			t.Errorf("dispatch(%v): stdout = %q, want prefix %q", tc.args, out, tc.want)
		}
	}
}
