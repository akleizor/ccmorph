package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate go.mod above " + dir)
		}
		dir = parent
	}
}

func skipGuardDir(path string, d fs.DirEntry) bool {
	if !d.IsDir() || path == "." {
		return false
	}
	name := d.Name()
	return strings.HasPrefix(name, ".") || name == "testdata"
}

// importNames reports the local package identifiers bound to importPath in f,
// and whether importPath was dot-imported.
func importNames(f *ast.File, importPath string) (names map[string]bool, dot bool) {
	names = map[string]bool{}
	for _, spec := range f.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil || p != importPath {
			continue
		}
		if spec.Name == nil {
			base := importPath
			if i := strings.LastIndexByte(base, '/'); i >= 0 {
				base = base[i+1:]
			}
			names[base] = true
			continue
		}
		switch spec.Name.Name {
		case "_":
		case ".":
			dot = true
		default:
			names[spec.Name.Name] = true
		}
	}
	return names, dot
}

func scanHTTPServersReadHeaderTimeout(tree fs.FS) ([]token.Position, error) {
	fset := token.NewFileSet()
	var findings []token.Position
	files := 0
	err := fs.WalkDir(tree, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if skipGuardDir(path, d) {
			return fs.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(tree, path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		for _, pos := range httpServerTimeoutFindings(f) {
			findings = append(findings, fset.PositionFor(pos, false))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ReadHeaderTimeout guard scan failed: %w", err)
	}
	if files == 0 {
		return nil, fmt.Errorf("ReadHeaderTimeout guard scanned zero non-test Go files")
	}
	return findings, nil
}

func httpServerTimeoutFindings(f *ast.File) []token.Pos {
	httpNames, dot := importNames(f, "net/http")
	if len(httpNames) == 0 && !dot {
		return nil
	}
	var findings []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		isHTTPServer := false
		switch typ := lit.Type.(type) {
		case *ast.SelectorExpr:
			if id, ok := typ.X.(*ast.Ident); ok && httpNames[id.Name] && typ.Sel.Name == "Server" {
				isHTTPServer = true
			}
		case *ast.Ident:
			if dot && typ.Name == "Server" {
				isHTTPServer = true
			}
		}
		if !isHTTPServer {
			return true
		}
		hasTimeout := false
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "ReadHeaderTimeout" {
				hasTimeout = true
				break
			}
		}
		if !hasTimeout {
			findings = append(findings, lit.Pos())
		}
		return true
	})
	return findings
}

func scanLibraryOsExit(tree fs.FS) ([]token.Position, error) {
	fset := token.NewFileSet()
	var findings []token.Position
	files := 0
	err := fs.WalkDir(tree, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if skipGuardDir(path, d) {
			return fs.SkipDir
		}
		if d.IsDir() {
			if path == "cmd" || strings.HasPrefix(path, "cmd/") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(tree, path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		for _, pos := range osExitFindings(f) {
			findings = append(findings, fset.PositionFor(pos, false))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("os.Exit guard scan failed: %w", err)
	}
	if files == 0 {
		return nil, fmt.Errorf("os.Exit guard scanned zero non-test library Go files")
	}
	return findings, nil
}

func osExitFindings(f *ast.File) []token.Pos {
	osNames, dot := importNames(f, "os")
	if len(osNames) == 0 && !dot {
		return nil
	}
	var findings []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && osNames[id.Name] && x.Sel.Name == "Exit" {
				findings = append(findings, x.Pos())
			}
		case *ast.CallExpr:
			if dot {
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "Exit" {
					findings = append(findings, id.Pos())
				}
			}
		}
		return true
	})
	return findings
}

func TestHTTPServersSetReadHeaderTimeout(t *testing.T) {
	t.Parallel()
	findings, err := scanHTTPServersReadHeaderTimeout(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: http.Server literal lacks ReadHeaderTimeout; set an explicit ReadHeaderTimeout", pos)
	}

	// Self-test: a synthetic http.Server without ReadHeaderTimeout must be flagged,
	// while one with ReadHeaderTimeout (and non-net/http Server literals) must pass.
	synthetic := fstest.MapFS{
		"pkg/bad.go": {Data: []byte(`package pkg
import "net/http"
func f(h http.Handler) *http.Server { return &http.Server{Handler: h} }
`)},
		"pkg/bad_alias.go": {Data: []byte(`package pkg
import nh "net/http"
func g(h nh.Handler) nh.Server { return nh.Server{Handler: h} }
`)},
		"pkg/ok.go": {Data: []byte(`package pkg
import (
	"net/http"
	"time"
)
type Server struct{ Handler http.Handler }
func ok(h http.Handler) (*http.Server, *Server) {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}, &Server{Handler: h}
}
`)},
		"pkg/bad_test.go":     {Data: []byte(`package pkg; import "net/http"; var _ = http.Server{}`)},
		"testdata/ignored.go": {Data: []byte(`package td; import "net/http"; var _ = http.Server{}`)},
		".claude/ignored.go":  {Data: []byte(`package cl; import "net/http"; var _ = http.Server{}`)},
	}
	got, err := scanHTTPServersReadHeaderTimeout(synthetic)
	if err != nil {
		t.Fatalf("self-test scan failed: %v", err)
	}
	if len(got) != 2 || got[0].Filename != "pkg/bad.go" || got[1].Filename != "pkg/bad_alias.go" {
		t.Fatalf("self-test findings = %v, want [pkg/bad.go, pkg/bad_alias.go]", got)
	}
}

func TestNoLibraryOsExit(t *testing.T) {
	t.Parallel()
	findings, err := scanLibraryOsExit(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: os.Exit called or referenced outside cmd/; return an exit code or error to cmd/ instead", pos)
	}

	// Self-test: synthetic os.Exit calls/references outside cmd/ must be flagged,
	// while cmd/ and test files are permitted.
	synthetic := fstest.MapFS{
		"pkg/bad.go": {Data: []byte(`package pkg
import "os"
func fail() { os.Exit(1) }
`)},
		"pkg/bad_ref.go": {Data: []byte(`package pkg
import sysos "os"
var fn = sysos.Exit
`)},
		"pkg/ok.go": {Data: []byte(`package pkg
type runner struct{}
func (runner) Exit(int) {}
func ok(r runner) { r.Exit(1) }
`)},
		"cmd/tool/main.go":    {Data: []byte(`package main; import "os"; func main() { os.Exit(0) }`)},
		"pkg/bad_test.go":     {Data: []byte(`package pkg; import "os"; func f() { os.Exit(1) }`)},
		"testdata/ignored.go": {Data: []byte(`package td; import "os"; func f() { os.Exit(1) }`)},
		".git/ignored.go":     {Data: []byte(`package g; import "os"; func f() { os.Exit(1) }`)},
	}
	got, err := scanLibraryOsExit(synthetic)
	if err != nil {
		t.Fatalf("self-test scan failed: %v", err)
	}
	if len(got) != 2 || got[0].Filename != "pkg/bad.go" || got[1].Filename != "pkg/bad_ref.go" {
		t.Fatalf("self-test findings = %v, want [pkg/bad.go, pkg/bad_ref.go]", got)
	}
}
