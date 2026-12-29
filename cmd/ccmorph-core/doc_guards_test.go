package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unicode"
)

func docLeadingWord(doc *ast.CommentGroup) (name string, quoted bool) {
	text := strings.TrimSpace(doc.Text())
	word := text
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		word = text[:i]
	}
	name = strings.Trim(word, "`")
	if !token.IsIdentifier(name) || name == "_" {
		return "", false
	}
	return name, word == "`"+name+"`"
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
	if !ok {
		return false
	}
	for _, r := range suffix {
		return unicode.IsUpper(r)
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

func scanDocComments(fset *token.FileSet, files []*ast.File, _ *types.Package, _ *types.Info) []string {
	topLevel := map[string]bool{}
	for _, f := range files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					topLevel[d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						topLevel[s.Name.Name] = true
					case *ast.ValueSpec:
						for _, id := range s.Names {
							topLevel[id.Name] = true
						}
					}
				}
			}
		}
	}
	var findings []string
	check := func(doc *ast.CommentGroup, ids ...*ast.Ident) {
		if doc == nil || len(ids) == 0 {
			return
		}
		name, quoted := docLeadingWord(doc)
		if name == "" {
			return
		}
		var declared []string
		identifier := quoted || docNamesIdentifier(name)
		prose := !quoted && docProseWord(name)
		for _, id := range ids {
			if id.Name == name {
				return
			}
			declared = append(declared, id.Name)
			identifier = identifier || (!prose && docPrefix(name, id.Name))
		}
		if identifier || (!prose && topLevel[name]) {
			findings = append(findings, fmt.Sprintf("%s: doc comment names %s, declaration is %s", fset.PositionFor(doc.Pos(), false), name, strings.Join(declared, ", ")))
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
						for node := range ast.Preorder(s.Type) {
							var fields *ast.FieldList
							switch typ := node.(type) {
							case *ast.StructType:
								fields = typ.Fields
							case *ast.InterfaceType:
								fields = typ.Methods
							}
							if fields != nil {
								for _, field := range fields.List {
									check(field.Doc, field.Names...)
								}
							}
						}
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
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, b := range builds {
		for _, p := range b.pkgs {
			for _, finding := range scanDocComments(p.fset, p.files, p.pkg, p.info) {
				if !seen[finding] {
					t.Error(finding)
					seen[finding] = true
				}
			}
		}
	}
}

func TestDocCommentsMatchDeclarationFixture(t *testing.T) {
	t.Parallel()
	got := typedGuardFixture(t, fstest.MapFS{
		"pkg/doc.go": {Data: []byte(`package fixture
// adapterReadyLimit bounds adapter startup.
var adapterNow = 1
// fooBar is the old name.
func baz() {}
// WrongName labels an option.
type Option int
const (
 // stale_name is a value.
 value = 1
 // HTTP limits are separate.
 httpLimit = 2
)
// ` + "`old`" + ` is stale.
var current = 2
// AdapterNow is exported.
var AdapterNow = 2
// macOS keeps a separate cache.
func cache() {}
// OAuth handles credentials.
func login() {}
// GH-123 tracks a follow-up.
func followUp() {}
// NOTE explains a constraint.
func constraint() {}
// The declaration uses a plain English sentence.
func english() {}
// DeepSeek lists one wallet per currency.
func wallet() {}
// OpenRouter reports credits bought and spent.
func credits() {}
// SessionStart sets the cursor, Stop reads flushed rows.
var usageEvents = []string{"SessionStart", "Stop"}
// firstValue and secondValue are related.
var firstValue, secondValue = 1, 2
// secondValueCopy also belongs to this declaration group.
var (
 firstAlias = firstValue
 secondValueCopy = secondValue
)
type Nested struct {
 Config struct {
  // OldField is a stale name.
  NewField int
  // ReadLimit and WriteLimit share a default.
  ReadLimit, WriteLimit int
  // The value is optional.
  Enabled bool
 }
 Callback interface {
  // OldMethod is a stale name.
  NewMethod()
  // ReadNext returns the next item.
  ReadNext() int
  // The operation does not block.
  CloseNow()
 }
}
// reasons returns the causes.
func reasonsImpl() {}
// recycles records reuse.
func recyclesImpl() {}
// delta returns the difference.
func deltaOf() {}
// Runtime installs the launcher.
func runtimeInstall() {}
// facts names a different lowercase declaration.
func next() {}
// The caller supplies a value.
func explanation() {}
// difference returns the delta.
func difference() {}
// with the cache ready, startup is immediate.
func withCache() {}
`)},
		"pkg/names.go": {Data: []byte(`package fixture
 type Runtime struct{}
 var facts = 1
 type The struct{}
`)},
		"pkg/skip_test.go": {Data: []byte("package fixture\n// testMismatch should not be scanned.\nfunc fixture() {}")},
	}, nil, scanDocComments)
	want := []string{
		"pkg/doc.go:2:1: doc comment names adapterReadyLimit, declaration is adapterNow",
		"pkg/doc.go:4:1: doc comment names fooBar, declaration is baz",
		"pkg/doc.go:6:1: doc comment names WrongName, declaration is Option",
		"pkg/doc.go:9:2: doc comment names stale_name, declaration is value",
		"pkg/doc.go:14:1: doc comment names old, declaration is current",
		"pkg/doc.go:43:3: doc comment names OldField, declaration is NewField",
		"pkg/doc.go:51:3: doc comment names OldMethod, declaration is NewMethod",
		"pkg/doc.go:59:1: doc comment names reasons, declaration is reasonsImpl",
		"pkg/doc.go:61:1: doc comment names recycles, declaration is recyclesImpl",
		"pkg/doc.go:63:1: doc comment names delta, declaration is deltaOf",
		"pkg/doc.go:65:1: doc comment names Runtime, declaration is runtimeInstall",
		"pkg/doc.go:67:1: doc comment names facts, declaration is next",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("fixture findings = %q, want %q", got, want)
	}
}
