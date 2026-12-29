package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unicode"
)

func docLeadingWord(doc *ast.CommentGroup) (name string, quoted bool) {
	fields := strings.Fields(doc.Text())
	if len(fields) == 0 {
		return "", false
	}
	name = strings.Trim(fields[0], "`")
	if !token.IsIdentifier(name) || name == "_" {
		return "", false
	}
	return name, fields[0] == "`"+name+"`"
}

func docNamesIdentifier(name string) bool {
	// Standard acronyms, product names and hook events can lead prose.
	switch name {
	case "ADR", "HTTP", "JSON", "URL", "API", "CLI", "TTY", "SSH", "PID", "OS", "MCP", "OAuth", "RC", "UI", "SQL", "CSV", "TLS", "CA", "EOF", "INTENT",
		"Claude", "Anthropic", "Darwin", "Linux", "macOS", "POSIX", "Go", "Note", "TODO", "FIXME", "BUG", "WARNING", "IMPORTANT", "DeepSeek", "OpenRouter", "SessionStart":
		return false
	}
	runes := []rune(name)
	for i, r := range runes {
		if r == '_' || (i > 0 && unicode.IsUpper(r) &&
			(unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1])))) {
			return true
		}
	}
	return false
}

func docPrefix(name, decl string) bool {
	if len([]rune(name)) < 3 || strings.ToLower(name) != name {
		return false
	}
	suffix, ok := strings.CutPrefix(decl, name)
	for _, r := range suffix {
		return ok && unicode.IsUpper(r)
	}
	return false
}

func docProseWord(name string) bool {
	switch strings.ToLower(name) {
	case "a", "an", "and", "for", "from", "if", "in", "is", "it", "of", "on", "or", "the", "this", "to", "when", "with":
		return true
	}
	return false
}

func docTopLevelNames(files []*ast.File) map[string]bool {
	names := map[string]bool{}
	for _, f := range files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					names[d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						names[s.Name.Name] = true
					case *ast.ValueSpec:
						for _, id := range s.Names {
							names[id.Name] = true
						}
					}
				}
			}
		}
	}
	return names
}

func checkDocDecl(fset *token.FileSet, top map[string]bool, doc *ast.CommentGroup, ids ...*ast.Ident) string {
	if doc == nil || len(ids) == 0 {
		return ""
	}
	name, quoted := docLeadingWord(doc)
	if name == "" {
		return ""
	}
	declared := make([]string, 0, len(ids))
	identifier := quoted || docNamesIdentifier(name)
	prose := !quoted && docProseWord(name)
	for _, id := range ids {
		if id.Name == name {
			return ""
		}
		declared = append(declared, id.Name)
		identifier = identifier || (!prose && docPrefix(name, id.Name))
	}
	if identifier || (!prose && top[name]) {
		return fmt.Sprintf("%s: doc comment names %s, declaration is %s", fset.PositionFor(doc.Pos(), false), name, strings.Join(declared, ", "))
	}
	return ""
}

func scanDocTypeFields(typ ast.Expr, visit func(*ast.CommentGroup, ...*ast.Ident)) {
	for node := range ast.Preorder(typ) {
		var fields *ast.FieldList
		switch t := node.(type) {
		case *ast.StructType:
			fields = t.Fields
		case *ast.InterfaceType:
			fields = t.Methods
		}
		if fields != nil {
			for _, field := range fields.List {
				visit(field.Doc, field.Names...)
			}
		}
	}
}

func scanDocComments(fset *token.FileSet, files []*ast.File, _ *types.Package, _ *types.Info) []string {
	top := docTopLevelNames(files)
	var findings []string
	check := func(doc *ast.CommentGroup, ids ...*ast.Ident) {
		if msg := checkDocDecl(fset, top, doc, ids...); msg != "" {
			findings = append(findings, msg)
		}
	}
	for _, f := range files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				check(d.Doc, d.Name)
			case *ast.GenDecl:
				if d.Tok == token.IMPORT {
					continue
				}
				var names []*ast.Ident
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						names = append(names, s.Name)
						check(s.Doc, s.Name)
						scanDocTypeFields(s.Type, check)
					case *ast.ValueSpec:
						names = append(names, s.Names...)
						check(s.Doc, s.Names...)
					}
				}
				check(d.Doc, names...)
			}
		}
	}
	return findings
}

func TestDocCommentsMatchDeclaration(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanDocComments)
}

func TestDocCommentsMatchDeclarationFixture(t *testing.T) {
	t.Parallel()
	var buf strings.Builder
	var want []string
	line := 2
	buf.WriteString("package fixture\n")
	add := func(doc, decl, badName, badDecl string) {
		fmt.Fprintf(&buf, "// %s\n%s\n", doc, decl)
		if badName != "" {
			want = append(want, fmt.Sprintf("pkg/doc.go:%d:1: doc comment names %s, declaration is %s", line, badName, badDecl))
		}
		line += 2
	}
	add("adapterReadyLimit bounds startup.", "var adapterNow = 1", "adapterReadyLimit", "adapterNow")
	add("fooBar is old.", "func baz() {}", "fooBar", "baz")
	add("WrongName labels.", "type Option int", "WrongName", "Option")
	add("`old` is stale.", "var current = 2", "old", "current")
	add("reasons returns causes.", "func reasonsImpl() {}", "reasons", "reasonsImpl")
	add("recycles records reuse.", "func recyclesImpl() {}", "recycles", "recyclesImpl")
	add("delta returns difference.", "func deltaOf() {}", "delta", "deltaOf")
	add("Runtime installs.", "func runtimeInstall() {}", "Runtime", "runtimeInstall")
	add("facts names other.", "func next() {}", "facts", "next")
	for _, ok := range [][2]string{
		{"AdapterNow ok.", "var AdapterNow = 2"},
		{"macOS cache.", "func cache() {}"},
		{"OAuth login.", "func login() {}"},
		{"GH-123 ref.", "func followUp() {}"},
		{"NOTE constraint.", "func constraint() {}"},
		{"The plain sentence.", "func english() {}"},
		{"DeepSeek wallets.", "func wallet() {}"},
		{"OpenRouter credits.", "func credits() {}"},
		{"SessionStart cursor.", `var usageEvents = []string{"SessionStart", "Stop"}`},
		{"firstValue and secondValue relate.", "var firstValue, secondValue = 1, 2"},
		{"secondValueCopy belongs here.", "var ( firstAlias = firstValue; secondValueCopy = secondValue )"},
		{"The caller supplies.", "func explanation() {}"},
		{"difference returns delta.", "func difference() {}"},
		{"with cache ready.", "func withCache() {}"},
	} {
		add(ok[0], ok[1], "", "")
	}
	buf.WriteString("const (\n// stale_name v\nvalue = 1\n// HTTP limits\nhttpLimit = 2\n)\n")
	buf.WriteString("type Nested struct {\nConfig struct {\n// OldField\nNewField int\n// ReadLimit\nReadLimit, WriteLimit int\n// The opt\nEnabled bool\n}\nCallback interface {\n// OldMethod\nNewMethod()\n// ReadNext\nReadNext() int\n// The close\nCloseNow()\n}\n}\n")
	want = append(want,
		fmt.Sprintf("pkg/doc.go:%d:1: doc comment names stale_name, declaration is value", line+1),
		fmt.Sprintf("pkg/doc.go:%d:1: doc comment names OldField, declaration is NewField", line+8),
		fmt.Sprintf("pkg/doc.go:%d:1: doc comment names OldMethod, declaration is NewMethod", line+16),
	)
	got := typedGuardFixture(t, fstest.MapFS{
		"pkg/doc.go":       {Data: []byte(buf.String())},
		"pkg/names.go":     {Data: []byte("package fixture; type Runtime struct{}; var facts = 1; type The struct{}")},
		"pkg/skip_test.go": {Data: []byte("package fixture\n// testMismatch should not be scanned.\nfunc fixture() {}")},
	}, nil, scanDocComments)
	if !slices.Equal(got, want) {
		t.Fatalf("fixture findings = %q, want %q", got, want)
	}
}

// TestEntropyProgressListsAllCoreGuards verifies every primary guard test in
// cmd/ccmorph-core/*_guard*_test.go is listed in docs/entropy-progress.md.
func TestEntropyProgressListsAllCoreGuards(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "entropy-progress.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	matches, err := filepath.Glob(filepath.Join(root, "cmd", "ccmorph-core", "*_guard*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, path := range matches {
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || !strings.HasPrefix(fd.Name.Name, "Test") {
				continue
			}
			name := fd.Name.Name
			if strings.HasSuffix(name, "Fixture") || strings.HasSuffix(name, "Canaries") ||
				strings.HasSuffix(name, "DetectsViolations") || strings.Contains(name, "CountsExternal") ||
				strings.Contains(name, "RejectsMissing") || strings.Contains(name, "WalksHarness") {
				continue
			}
			if !strings.Contains(doc, "`"+name+"`") {
				t.Errorf("%s: guard test %s is not listed in docs/entropy-progress.md", filepath.Base(path), name)
			}
		}
	}
}
