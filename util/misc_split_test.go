package util

// Guards for the GH-2050 extraction: util/misc.go's profile home migration,
// plugin index normalization, settings validation and statusline cleanup
// helpers live in four focused files in package util. The guards check file
// ownership and exported signatures; they intentionally do not pin private
// implementation layout, so later refactors can reorganize internals.

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing"
)

// Compile-time pins of the moved Go API types.
var (
	_ func(string, string) (bool, error) = MigrateProfileHome
	_ func(string, string) bool          = NormalizePluginIndex
	_ func(...string) bool               = SettingsValid
	_ func(string, ...string) error      = UnwireStatusline
)

var miscSplitFiles = []string{
	"profile_home_migration.go",
	"plugin_index.go",
	"settings_validation.go",
	"statusline_cleanup.go",
}

// parseUtilPackageForMiscSplit parses the non-test Go files of package util
// keyed by file base name.
func parseUtilPackageForMiscSplit(t *testing.T) (map[string]*ast.File, *token.FileSet) {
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

// miscSplitTypeNames prints each parameter or result type, repeated once per
// named field, without recording parameter names.
func miscSplitTypeNames(t *testing.T, fset *token.FileSet, list *ast.FieldList) []string {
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

// miscSplitTopLevelVars lists the package-level variables declared in f.
func miscSplitTopLevelVars(f *ast.File) map[string]bool {
	names := map[string]bool{}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range vs.Names {
				names[name.Name] = true
			}
		}
	}
	return names
}

// TestMiscSplitReplacesGrabBagSymbols witnesses the extraction #2050 asks for:
// the four focused files are part of package util and util/misc.go no longer
// declares any moved symbol. Before the split the new files do not exist, so
// this test fails on the pre-change tree.
func TestMiscSplitReplacesGrabBagSymbols(t *testing.T) {
	files, _ := parseUtilPackageForMiscSplit(t)
	for _, name := range miscSplitFiles {
		if files[name] == nil {
			t.Errorf("%s is not part of package util", name)
		}
	}
	misc := files["misc.go"]
	if misc == nil {
		t.Fatal("util/misc.go is not part of package util")
	}
	moved := []string{
		"MigrateProfileHome", "rename", "symlink",
		"NormalizePluginIndex", "normalizePluginIndexVerb",
		"SettingsValid", "UnwireStatusline",
	}
	for _, d := range misc.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if slices.Contains(moved, d.Name.Name) {
				t.Errorf("util/misc.go still declares %s; it belongs in a focused file", d.Name.Name)
			}
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range vs.Names {
					if slices.Contains(moved, name.Name) {
						t.Errorf("util/misc.go still declares %s; it belongs in util/profile_home_migration.go", name.Name)
					}
				}
			}
		}
	}
}

// TestMiscSplitPlacesSymbolsInFocusedFiles checks each moved function kept its
// Go signature types and exact file assignment from the #2037 blueprint.
func TestMiscSplitPlacesSymbolsInFocusedFiles(t *testing.T) {
	files, fset := parseUtilPackageForMiscSplit(t)
	for _, want := range []struct {
		file    string
		name    string
		params  []string
		results []string
	}{
		{"profile_home_migration.go", "MigrateProfileHome", []string{"string", "string"}, []string{"bool", "error"}},
		{"plugin_index.go", "NormalizePluginIndex", []string{"string", "string"}, []string{"bool"}},
		{"plugin_index.go", "normalizePluginIndexVerb", []string{"[]string", "io.Reader", "io.Writer", "io.Writer"}, []string{"int"}},
		{"settings_validation.go", "SettingsValid", []string{"...string"}, []string{"bool"}},
		{"statusline_cleanup.go", "UnwireStatusline", []string{"string", "...string"}, []string{"error"}},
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
			gotParams := miscSplitTypeNames(t, fset, fd.Type.Params)
			gotResults := miscSplitTypeNames(t, fset, fd.Type.Results)
			if !slices.Equal(gotParams, want.params) || !slices.Equal(gotResults, want.results) {
				t.Errorf("%s: %s signature types changed: params %v, results %v; want params %v, results %v",
					want.file, want.name, gotParams, gotResults, want.params, want.results)
			}
		}
		if !found {
			t.Errorf("%s does not declare %s", want.file, want.name)
		}
	}
	for _, name := range []string{"rename", "symlink"} {
		f := files["profile_home_migration.go"]
		if f == nil {
			continue
		}
		if !miscSplitTopLevelVars(f)[name] {
			t.Errorf("profile_home_migration.go does not declare %s", name)
		}
	}
}
