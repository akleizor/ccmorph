package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
)

var docAllow = map[string]bool{"ADR": true, "HTTP": true, "JSON": true, "URL": true, "API": true, "CLI": true, "TTY": true, "SSH": true, "PID": true, "OS": true, "MCP": true, "OAuth": true, "RC": true, "UI": true, "SQL": true, "CSV": true, "TLS": true, "CA": true, "EOF": true, "INTENT": true, "Claude": true, "Anthropic": true, "Darwin": true, "Linux": true, "macOS": true, "POSIX": true, "Go": true, "Note": true, "TODO": true, "FIXME": true, "BUG": true, "WARNING": true, "IMPORTANT": true, "DeepSeek": true, "OpenRouter": true, "SessionStart": true}
var docProse = map[string]bool{"a": true, "an": true, "and": true, "for": true, "from": true, "if": true, "in": true, "is": true, "it": true, "of": true, "on": true, "or": true, "the": true, "this": true, "to": true, "when": true, "with": true}

func docNamesIdent(name string) bool {
	if docAllow[name] {
		return false
	}
	r := []rune(name)
	for i, c := range r {
		if c == '_' || (i > 0 && unicode.IsUpper(c) && (unicode.IsLower(r[i-1]) || (i+1 < len(r) && unicode.IsLower(r[i+1])))) {
			return true
		}
	}
	return false
}

func checkDocDecl(fset *token.FileSet, top map[string]bool, doc *ast.CommentGroup, ids []*ast.Ident) string {
	if doc == nil || len(ids) == 0 {
		return ""
	}
	fields := strings.Fields(doc.Text())
	if len(fields) == 0 {
		return ""
	}
	name := strings.Trim(fields[0], "`")
	if !token.IsIdentifier(name) || name == "_" {
		return ""
	}
	quoted, decls := fields[0] == "`"+name+"`", make([]string, len(ids))
	ident, prose := quoted || docNamesIdent(name), !quoted && docProse[strings.ToLower(name)]
	for i, id := range ids {
		if id.Name == name {
			return ""
		}
		decls[i] = id.Name
		suf, ok := strings.CutPrefix(id.Name, name)
		ident = ident || (!prose && len([]rune(name)) >= 3 && strings.ToLower(name) == name && ok && suf != "" && unicode.IsUpper([]rune(suf)[0]))
	}
	if ident || (!prose && top[name]) {
		return fmt.Sprintf("%s: doc comment names %s, declaration is %s", fset.PositionFor(doc.Pos(), false), name, strings.Join(decls, ", "))
	}
	return ""
}

func scanDocComments(fset *token.FileSet, files []*ast.File, _ *types.Package, _ *types.Info) []string {
	type docItem struct {
		doc *ast.CommentGroup
		ids []*ast.Ident
	}
	top, items := map[string]bool{}, []docItem(nil)
	add := func(isTop bool, doc *ast.CommentGroup, ids ...*ast.Ident) {
		items = append(items, docItem{doc, ids})
		for _, id := range ids {
			if isTop {
				top[id.Name] = true
			}
		}
	}
	for _, f := range files {
		for _, d := range f.Decls {
			switch x := d.(type) {
			case *ast.FuncDecl:
				add(x.Recv == nil, x.Doc, x.Name)
			case *ast.GenDecl:
				if x.Tok == token.IMPORT {
					continue
				}
				var all []*ast.Ident
				for _, sp := range x.Specs {
					switch s := sp.(type) {
					case *ast.TypeSpec:
						add(true, s.Doc, s.Name)
						all = append(all, s.Name)
						for n := range ast.Preorder(s.Type) {
							var fl *ast.FieldList
							if st, ok := n.(*ast.StructType); ok {
								fl = st.Fields
							} else if it, ok := n.(*ast.InterfaceType); ok {
								fl = it.Methods
							}
							if fl != nil {
								for _, field := range fl.List {
									add(false, field.Doc, field.Names...)
								}
							}
						}
					case *ast.ValueSpec:
						add(true, s.Doc, s.Names...)
						all = append(all, s.Names...)
					}
				}
				add(false, x.Doc, all...)
			}
		}
	}
	var out []string
	for _, it := range items {
		if msg := checkDocDecl(fset, top, it.doc, it.ids); msg != "" {
			out = append(out, msg)
		}
	}
	return out
}

func TestDocCommentsMatchDeclaration(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanDocComments)
}

func TestEntropyProgressListsAllCoreGuards(t *testing.T) {
	t.Parallel()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "entropy-progress.md"))
	must(err)
	matches, err := filepath.Glob(filepath.Join(root, "cmd", "ccmorph-core", "*_guard*_test.go"))
	must(err)
	for _, path := range matches {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		must(err)
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || !strings.HasPrefix(fd.Name.Name, "Test") {
				continue
			}
			n := fd.Name.Name
			if !strings.HasSuffix(n, "Fixture") && !strings.HasSuffix(n, "Canaries") && !strings.HasSuffix(n, "DetectsViolations") && !strings.Contains(n, "CountsExternal") && !strings.Contains(n, "RejectsMissing") && !strings.Contains(n, "WalksHarness") && !strings.Contains(string(raw), "`"+n+"`") {
				t.Errorf("%s: guard test %s is not listed in docs/entropy-progress.md", filepath.Base(path), n)
			}
		}
	}
}
