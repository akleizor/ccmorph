package util

// Guards for the GH-2036 extraction: util/compinit.go's zsh parser is split
// into five focused files in package util, with every declaration moving to
// its one named home and no behavioral or API change.

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path"
	"strings"
	"testing"
)

// zshSplitOwners is every declaration of the old util/compinit.go mapped to
// the file the split assigns it to. A method is keyed by receiver and name so
// the guard proves the method, not a same-named free function.
var zshSplitOwners = map[string]string{
	// util/zsh_compinit.go: CompinitRuns and its command-position,
	// declaration, assignment and detection helpers, plus compinitRunsVerb.
	"func CompinitRuns":     "zsh_compinit.go",
	"func occurrences":      "zsh_compinit.go",
	"func crTouches":        "zsh_compinit.go",
	"func quoteMark":        "zsh_compinit.go",
	"func autoloadOperand":  "zsh_compinit.go",
	"func commandStart":     "zsh_compinit.go",
	"func unquoted":         "zsh_compinit.go",
	"func leadsCommand":     "zsh_compinit.go",
	"func declares":         "zsh_compinit.go",
	"func assignment":       "zsh_compinit.go",
	"func namePrefix":       "zsh_compinit.go",
	"func compinitRunsVerb": "zsh_compinit.go",

	// util/zsh_lexer.go: zshCode, frame definitions, lexer state, nested
	// frames, command/word/substitution/quote/function parsing and the
	// text-comment rule the lexer cut uses.
	"func zshCode":           "zsh_lexer.go",
	"type frameKind":         "zsh_lexer.go",
	"const codeFrame":        "zsh_lexer.go",
	"const arrayFrame":       "zsh_lexer.go",
	"const caseFrame":        "zsh_lexer.go",
	"const wordFrame":        "zsh_lexer.go",
	"const braceFrame":       "zsh_lexer.go",
	"const dquoteFrame":      "zsh_lexer.go",
	"const squoteFrame":      "zsh_lexer.go",
	"const ansiFrame":        "zsh_lexer.go",
	"type lexFrame":          "zsh_lexer.go",
	"func newCode":           "zsh_lexer.go",
	"type lexer":             "zsh_lexer.go",
	"func newLexer":          "zsh_lexer.go",
	"method lexer.run":       "zsh_lexer.go",
	"method lexer.cut":       "zsh_lexer.go",
	"method lexer.parses":    "zsh_lexer.go",
	"method lexer.push":      "zsh_lexer.go",
	"method lexer.pop":       "zsh_lexer.go",
	"method lexer.inText":    "zsh_lexer.go",
	"method lexer.step":      "zsh_lexer.go",
	"method lexer.code":      "zsh_lexer.go",
	"method lexer.wordByte":  "zsh_lexer.go",
	"method lexer.comment":   "zsh_lexer.go",
	"method lexer.endWord":   "zsh_lexer.go",
	"func funcDef":           "zsh_lexer.go",
	"method lexer.open":      "zsh_lexer.go",
	"method lexer.dollar":    "zsh_lexer.go",
	"method lexer.inWord":    "zsh_lexer.go",
	"method lexer.backquote": "zsh_lexer.go",
	"func textComment":       "zsh_lexer.go",

	// util/zsh_patterns.go: pattern and case syntax parsing.
	"type casePhase":        "zsh_patterns.go",
	"const caseSubject":     "zsh_patterns.go",
	"const casePatterns":    "zsh_patterns.go",
	"const casePattern":     "zsh_patterns.go",
	"const caseBody":        "zsh_patterns.go",
	"method lexer.patterns": "zsh_patterns.go",
	"method lexer.pattern":  "zsh_patterns.go",

	// util/zsh_heredoc.go: heredoc delimiters, quoted expansions, ANSI
	// escapes, body and newline handling.
	"type heredoc":             "zsh_heredoc.go",
	"method lexer.heredoc":     "zsh_heredoc.go",
	"method lexer.unclosed":    "zsh_heredoc.go",
	"func ansiEnd":             "zsh_heredoc.go",
	"func dquoteWord":          "zsh_heredoc.go",
	"func dquoteEscape":        "zsh_heredoc.go",
	"func substEnd":            "zsh_heredoc.go",
	"func ansiDecode":          "zsh_heredoc.go",
	"func ansiNumber":          "zsh_heredoc.go",
	"method lexer.newline":     "zsh_heredoc.go",
	"method lexer.heredocBody": "zsh_heredoc.go",

	// util/zsh_fpath.go: FpathBound and fpathBoundVerb.
	"func FpathBound":     "zsh_fpath.go",
	"func fpathBoundVerb": "zsh_fpath.go",
}

// parseUtilPackage parses the non-test Go files of package util in this
// directory, keyed by file base name.
func parseUtilPackage(t *testing.T) (map[string]*ast.File, *token.FileSet) {
	t.Helper()
	fset := token.NewFileSet()
	pkg, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !fi.IsDir() && !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := pkg["util"]
	if p == nil {
		t.Fatal("package util does not parse in this directory")
	}
	files := map[string]*ast.File{}
	for name, f := range p.Files {
		files[path.Base(name)] = f
	}
	return files, fset
}

// declarationKeys returns declaration keys for one parsed file.
func declarationKeys(f *ast.File) []string {
	var keys []string
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				keys = append(keys, "func "+d.Name.Name)
				continue
			}
			if len(d.Recv.List) == 1 {
				if id := typeIdent(d.Recv.List[0].Type); id != nil {
					keys = append(keys, "method "+id.Name+"."+d.Name.Name)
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
						keys = append(keys, kind+" "+n.Name)
					}
				case *ast.TypeSpec:
					keys = append(keys, kind+" "+s.Name.Name)
				}
			}
		}
	}
	return keys
}

// TestZshSplitFilesOwnEveryDeclaration witnesses the move #2036 asks for:
// util/compinit.go is gone, the five zsh_*.go files are part of package util,
// each of the old file's declarations resolves in its assigned file and
// nowhere else, and the five files declare nothing beyond those moved
// declarations. Before the split the new files do not exist, so this test
// fails on the pre-change tree.
func TestZshSplitFilesOwnEveryDeclaration(t *testing.T) {
	files, _ := parseUtilPackage(t)
	if _, ok := files["compinit.go"]; ok {
		t.Fatal("util/compinit.go still exists; its declarations belong in the five zsh_*.go files")
	}
	for _, name := range []string{"zsh_compinit.go", "zsh_lexer.go", "zsh_patterns.go", "zsh_heredoc.go", "zsh_fpath.go"} {
		if files[name] == nil {
			t.Errorf("%s is not part of package util", name)
		}
	}
	if t.Failed() {
		t.FailNow()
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
	for file, f := range files {
		for _, key := range declarationKeys(f) {
			add(key, file)
		}
	}
	for want, file := range zshSplitOwners {
		if at := declared[want]; at != file {
			t.Errorf("%s is declared in %q, want %s and nowhere else", want, at, file)
		}
	}
	for _, file := range []string{"zsh_compinit.go", "zsh_lexer.go", "zsh_patterns.go", "zsh_heredoc.go", "zsh_fpath.go"} {
		for _, key := range declarationKeys(files[file]) {
			if _, ok := zshSplitOwners[key]; !ok {
				t.Errorf("%s declares %s, which is not part of the #2036 split", file, key)
			}
		}
	}
}

// TestZshSplitPreservesAPI pins the exported surface and the pre-existing
// test names across the split: CompinitRuns and FpathBound keep their exact
// signatures in their new files, the two temporary verbs keep their shape,
// and every compinit/fpath test in util/compinit_test.go is still present
// and named as before.
func TestZshSplitPreservesAPI(t *testing.T) {
	files, fset := parseUtilPackage(t)
	for _, check := range []struct {
		file string
		name string
		sig  string
	}{
		{"zsh_compinit.go", "CompinitRuns", "func(rc []byte) bool"},
		{"zsh_compinit.go", "compinitRunsVerb", "func(args []string, _ io.Reader, _, _ io.Writer) int"},
		{"zsh_fpath.go", "FpathBound", "func(rc []byte, dir, fpath string) bool"},
		{"zsh_fpath.go", "fpathBoundVerb", "func(args []string, _ io.Reader, _, _ io.Writer) int"},
	} {
		f := files[check.file]
		if f == nil {
			t.Errorf("%s is not part of package util", check.file)
			continue
		}
		found := false
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Name.Name != check.name {
				continue
			}
			found = true
			var sig strings.Builder
			if err := printer.Fprint(&sig, fset, fd.Type); err != nil {
				t.Fatal(err)
			}
			if got := sig.String(); got != check.sig {
				t.Errorf("%s: %s signature changed: %q, want %q", check.file, check.name, got, check.sig)
			}
		}
		if !found {
			t.Errorf("%s does not declare %s", check.file, check.name)
		}
	}
	testSrc, err := fs.ReadFile(os.DirFS("."), "compinit_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"TestCompinitDetectionReadsOnlyLinesThatRun",
		"TestCompinitDetectionMatchesZshOnWordStartsAndCRs",
		"TestCompinitRunsVerbAnswersByExitStatus",
		"TestFpathBoundIsDoctorRule",
		"TestFpathBoundVerbAnswersByExitStatus",
	} {
		if !strings.Contains(string(testSrc), "func "+name+"(") {
			t.Errorf("util/compinit_test.go lost %s", name)
		}
	}
}

// typeIdent is the named type of a receiver expression, a pointer stripped.
func typeIdent(e ast.Expr) *ast.Ident {
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	id, _ := e.(*ast.Ident)
	return id
}
