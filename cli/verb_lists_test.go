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

// Public dispatch cases and retired replacements together define the reserved verbs.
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
		if !slices.Contains(realVerbs, w) {
			t.Errorf("dispatch has a public case for unlisted verb %q", w)
		}
	}
	for _, w := range realVerbs {
		if !cased[w] {
			t.Errorf("public verb %q has no dispatch case", w)
		}
	}
	want := maps.Clone(cased)
	for w := range sharedClaudeVerbs {
		if !cased[w] {
			t.Errorf("sharedClaudeVerbs lists %q, which has no public dispatch case", w)
		}
		delete(want, w)
	}
	for w := range retiredVerbs {
		if cased[w] {
			t.Errorf("retired verb %q also has a public dispatch case", w)
		}
		want[w] = true
	}
	if !maps.Equal(ownVerbs, want) {
		t.Errorf("reserved verbs = %v, want %v", ownVerbs, want)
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

func TestRetiredTopLevelVerbsPointToReplacements(t *testing.T) {
	dir := t.TempDir()
	l := &launcher{dir: dir, profileDirs: t.TempDir()}
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"start", "work"}, "Run: ccmorph run work"},
		{[]string{"default", "work"}, "Run: ccmorph use work"},
		{[]string{"show", "work"}, "Run: ccmorph inspect work"},
		{[]string{"cred"}, "Run: ccmorph get <profile> api_key"},
		{[]string{"cred", "work"}, "Run: ccmorph get work api_key"},
		{[]string{"creds", "work"}, "Run: ccmorph get work api_key"},
		{[]string{"secret", "work"}, "Run: ccmorph get work api_key"},
		{[]string{"price", "claude-sonnet"}, "Run: ccmorph models price claude-sonnet"},
		{[]string{"context", "work", "m", "200000"}, "Run: ccmorph models context work m 200000"},
		{[]string{"probe", "work", "--check"}, "Run: ccmorph models probe work --check"},
		{[]string{retiredVerb, "work"}, "Run: ccmorph models probe work"},
		{[]string{"check", "work", "m"}, "Run: ccmorph doctor check work m"},
	}
	for _, tc := range cases {
		_, errText, rc := dispatchOutput(t, l, tc.args...)
		if rc != 1 {
			t.Errorf("dispatch(%v): rc = %d, want 1 (stderr=%q)", tc.args, rc, errText)
		}
		if !strings.Contains(errText, tc.want) {
			t.Errorf("dispatch(%v): stderr = %q, want %q", tc.args, errText, tc.want)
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
