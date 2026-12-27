package util

// Guards for the GH-2036 extraction: util/compinit.go was replaced by five
// focused zsh parser files in package util. The guards check that split and the
// exported API types; they intentionally do not pin private helpers, temporary
// verbs or parameter names, so later parser refactors can reorganize internals.

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
)

// Compile-time pins of the exported Go API types. Parameter names and private
// verb wiring are not part of the API and stay unconstrained.
var (
	_ func([]byte) bool                 = CompinitRuns
	_ func([]byte, string, string) bool = FpathBound
)

var zshSplitFiles = []string{
	"zsh_compinit.go",
	"zsh_lexer.go",
	"zsh_patterns.go",
	"zsh_heredoc.go",
	"zsh_fpath.go",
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

// fieldTypeNames prints each parameter or result type, repeated once per named
// field, without recording parameter names.
func fieldTypeNames(t *testing.T, fset *token.FileSet, list *ast.FieldList) []string {
	t.Helper()
	var out []string
	if list == nil {
		return out
	}
	for _, field := range list.List {
		var b strings.Builder
		if err := printer.Fprint(&b, fset, field.Type); err != nil {
			t.Fatal(err)
		}
		n := len(field.Names)
		if n == 0 {
			n = 1
		}
		for range n {
			out = append(out, b.String())
		}
	}
	return out
}

// TestZshSplitReplacesCompinit witnesses the file split #2036 asks for:
// util/compinit.go is gone and all five focused files are part of package util.
// Before the split the new files do not exist, so this test fails on the
// pre-change tree.
func TestZshSplitReplacesCompinit(t *testing.T) {
	files, _ := parseUtilPackage(t)
	if _, ok := files["compinit.go"]; ok {
		t.Fatal("util/compinit.go still exists; its zsh parser was split into five files")
	}
	for _, name := range zshSplitFiles {
		if files[name] == nil {
			t.Errorf("%s is not part of package util", name)
		}
	}
}

// TestZshSplitExportedAPITypes checks the exported entry points kept their Go
// API types in the files the split assigned them, without pinning parameter
// names or the temporary verb signatures.
func TestZshSplitExportedAPITypes(t *testing.T) {
	files, fset := parseUtilPackage(t)
	for _, want := range []struct {
		file    string
		name    string
		params  []string
		results []string
	}{
		{"zsh_compinit.go", "CompinitRuns", []string{"[]byte"}, []string{"bool"}},
		{"zsh_fpath.go", "FpathBound", []string{"[]byte", "string", "string"}, []string{"bool"}},
	} {
		f := files[want.file]
		if f == nil {
			t.Errorf("%s is not part of package util", want.file)
			continue
		}
		found := false
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Name.Name != want.name {
				continue
			}
			found = true
			gotParams := fieldTypeNames(t, fset, fd.Type.Params)
			gotResults := fieldTypeNames(t, fset, fd.Type.Results)
			if !slices.Equal(gotParams, want.params) || !slices.Equal(gotResults, want.results) {
				t.Errorf("%s: %s signature types changed: params %v, results %v; want params %v, results %v",
					want.file, want.name, gotParams, gotResults, want.params, want.results)
			}
		}
		if !found {
			t.Errorf("%s does not declare %s", want.file, want.name)
		}
	}
}

// TestZshSplitPreservesExistingTestNames keeps the done-when promise that the
// pre-existing compinit and fpath-bound tests keep their names.
func TestZshSplitPreservesExistingTestNames(t *testing.T) {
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
