package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

type guardSource struct {
	name string
	file *ast.File
}

// Read source rather than buildable packages so the budgets cover all platforms.
func readGuardSources(tree fs.FS, dir string) ([]guardSource, *token.FileSet, error) {
	fset := token.NewFileSet()
	var sources []guardSource
	err := fs.WalkDir(tree, dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".claude", "vendor", "testdata", "tmp":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(tree, name)
		if err != nil {
			return err
		}
		mode := parser.SkipObjectResolution
		// Resolve local identifiers only in potential util consumers. This
		// distinguishes imported package names from shadowing locals.
		if strings.Contains(string(src), utilImportPath) {
			mode = 0
		}
		f, err := parser.ParseFile(fset, name, src, mode)
		if err != nil {
			return err
		}
		sources = append(sources, guardSource{name, f})
		return nil
	})
	return sources, fset, err
}

func functionComplexity(fn *ast.FuncDecl) int {
	cc := 1
	ast.Inspect(fn, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			cc++
		case *ast.CaseClause:
			if n.List != nil {
				cc++
			}
		case *ast.CommClause:
			if n.Comm != nil {
				cc++
			}
		case *ast.BinaryExpr:
			if n.Op == token.LAND || n.Op == token.LOR {
				cc++
			}
		}
		return true
	})
	return cc
}

func functionLimitViolations(sources []guardSource, fset *token.FileSet, maxCC, maxLines int) []string {
	var violations []string
	for _, src := range sources {
		for _, decl := range src.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			start := fset.PositionFor(fn.Pos(), false)
			lines := fset.PositionFor(fn.End(), false).Line - start.Line + 1
			if cc := functionComplexity(fn); cc > maxCC {
				violations = append(violations, fmt.Sprintf("%s: %s complexity %d > %d", start, fn.Name, cc, maxCC))
			}
			if lines > maxLines {
				violations = append(violations, fmt.Sprintf("%s: %s length %d > %d lines", start, fn.Name, lines, maxLines))
			}
		}
	}
	return violations
}

func TestNoFunctionExceedsComplexityOrLength(t *testing.T) {
	t.Parallel()
	sources, fset, err := readGuardSources(os.DirFS(repoRoot(t)), ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, violation := range functionLimitViolations(sources, fset, 20, 120) {
		t.Error(violation)
	}
}

const utilImportPath = "github.com/akleizor/ccmorph/util"

func topLevelExports(f *ast.File, names map[string]bool) {
	add := func(id *ast.Ident) {
		if id.IsExported() {
			names[id.Name] = true
		}
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				add(d.Name)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					add(s.Name)
				case *ast.ValueSpec:
					for _, name := range s.Names {
						add(name)
					}
				}
			}
		}
	}
}

func utilReferences(f *ast.File, use func(string)) {
	alias := ""
	for _, spec := range f.Imports {
		if imp, err := strconv.Unquote(spec.Path.Value); err == nil && imp == utilImportPath {
			alias = "util"
			if spec.Name != nil {
				alias = spec.Name.Name
			}
			break
		}
	}
	switch alias {
	case "", "_":
		return
	case ".":
		// A dot-import exposes identifiers directly in the file scope.
		for _, id := range f.Unresolved {
			use(id.Name)
		}
	default:
		ast.Inspect(f, func(node ast.Node) bool {
			if sel, ok := node.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == alias && id.Obj == nil {
					use(sel.Sel.Name)
				}
			}
			return true
		})
	}
}

func utilPackageScope(sources []guardSource, fset *token.FileSet) (int, []string) {
	var lines int
	exports := make(map[string]bool)
	for _, src := range sources {
		if path.Dir(src.name) == "util" {
			lines += fset.File(src.file.Pos()).LineCount()
			topLevelExports(src.file, exports)
		}
	}
	higher, other := make(map[string]bool), make(map[string]bool)
	for _, src := range sources {
		dir := path.Dir(src.name)
		if dir == "util" {
			continue
		}
		refs := other
		if dir == "cli" || strings.HasPrefix(dir, "cli/") || dir == "cmd" || strings.HasPrefix(dir, "cmd/") {
			refs = higher
		}
		utilReferences(src.file, func(name string) {
			if exports[name] {
				refs[name] = true
			}
		})
	}
	var exclusive []string
	for name := range higher {
		if !other[name] {
			exclusive = append(exclusive, name)
		}
	}
	slices.Sort(exclusive)
	return lines, exclusive
}

func TestUtilPackageScopeBudget(t *testing.T) {
	t.Parallel()
	sources, fset, err := readGuardSources(os.DirFS(repoRoot(t)), ".")
	if err != nil {
		t.Fatal(err)
	}
	lines, exclusive := utilPackageScope(sources, fset)
	if lines >= 5000 {
		t.Errorf("util has %d production lines, want fewer than 5000", lines)
	}
	if len(exclusive) > 5 {
		t.Errorf("util has %d exports used only by cli/ or cmd/ (limit 5): %s", len(exclusive), strings.Join(exclusive, ", "))
	}
	t.Logf("util: %d production lines; %d exports used only by cli/ or cmd/", lines, len(exclusive))
}

func TestCLIStructAndMethodLimits(t *testing.T) {
	t.Parallel()
	for _, violation := range checkCLIStructAndMethodLimits(repoRoot(t), 15, 60) {
		t.Error(violation)
	}
}

func checkCLIStructAndMethodLimits(root string, maxStructFields, maxLauncherMethods int) []string {
	return cliStructAndMethodViolations(os.DirFS(root), maxStructFields, maxLauncherMethods)
}

func cliStructAndMethodViolations(tree fs.FS, maxStructFields, maxLauncherMethods int) []string {
	sources, fset, err := readGuardSources(tree, "cli")
	if err != nil {
		return []string{err.Error()}
	}
	var violations []string
	var launcherMethods int
	for _, src := range sources {
		if path.Dir(src.name) != "cli" || src.file.Name.Name != "cli" {
			continue
		}
		for _, decl := range src.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil && receiverName(fn.Recv.List[0].Type) == "launcher" {
				launcherMethods++
			}
		}
		ast.Inspect(src.file, func(node ast.Node) bool {
			decl, ok := node.(*ast.TypeSpec)
			if !ok {
				return true
			}
			if st, ok := decl.Type.(*ast.StructType); ok {
				fields := st.Fields.NumFields()
				if fields > maxStructFields {
					violations = append(violations, fmt.Sprintf("%s: %s has %d fields (limit %d)", fset.PositionFor(decl.Pos(), false), decl.Name, fields, maxStructFields))
				}
			}
			return true
		})
	}
	if launcherMethods > maxLauncherMethods {
		violations = append(violations, fmt.Sprintf("cli.launcher has %d methods (limit %d)", launcherMethods, maxLauncherMethods))
	}
	return violations
}

func receiverName(expr ast.Expr) string {
	switch n := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return n.Name
	case *ast.StarExpr:
		return receiverName(n.X)
	case *ast.IndexExpr:
		return receiverName(n.X)
	case *ast.IndexListExpr:
		return receiverName(n.X)
	default:
		return ""
	}
}

func TestUtilPackageScopeCountsExternalProductionReferences(t *testing.T) {
	tree := fstest.MapFS{
		"util/helpers.go": {Data: []byte(`package util
func Shared() {}
func Scoped() {}
func Unused() {}
func TestReferenceOnly() {}
func (T) NotTopLevel() {}
type T struct{}
var CmdOnly = 1
`)},
		"util/sub/consumer.go": {Data: []byte(`package sub
import "github.com/akleizor/ccmorph/util"
func f() { util.Shared() }
`)},
		"cli/ops/consumer.go": {Data: []byte(`package ops
import u "github.com/akleizor/ccmorph/util"
func f() { u.Shared(); u.Scoped(); u.TestReferenceOnly() }
`)},
		"cmd/tool/main.go": {Data: []byte(`package main
import . "github.com/akleizor/ccmorph/util"
var _ = CmdOnly
`)},
		"peer/consumer.go": {Data: []byte(`package peer
import "github.com/akleizor/ccmorph/util"
func f() { util.Shared() }
func g(util struct{ Scoped func() }) { util.Scoped() }
`)},
		"peer/consumer_test.go": {Data: []byte(`package peer
import "github.com/akleizor/ccmorph/util"
func test() { util.TestReferenceOnly() }
`)},
	}
	sources, fset, err := readGuardSources(tree, ".")
	if err != nil {
		t.Fatal(err)
	}
	lines, exclusive := utilPackageScope(sources, fset)
	if want := []string{"CmdOnly", "Scoped", "TestReferenceOnly"}; lines != 8 || !slices.Equal(exclusive, want) {
		t.Errorf("util scope = (%d, %q), want (8, %q)", lines, exclusive, want)
	}
}

func TestComplexityGuardDetectsViolations(t *testing.T) {
	const branching = `package sample
func branching(a, b bool, xs []int, ch chan int) {
	if a && b || a {}
	for a {}
	for range xs {}
	switch { case a, b: default: }
	select { case <-ch: default: }
}
`
	const long = "package sample\nfunc long() {\n\n\n\n}\n"
	sources, fset, err := readGuardSources(fstest.MapFS{
		"branch.go":           {Data: []byte(branching)},
		"long.go":             {Data: []byte(long)},
		"ok.go":               {Data: []byte("package sample; func ok() {}")},
		"ignored_test.go":     {Data: []byte("intentionally unparseable")},
		".git/ignored.go":     {Data: []byte("intentionally unparseable")},
		".claude/ignored.go":  {Data: []byte("intentionally unparseable")},
		"vendor/ignored.go":   {Data: []byte("intentionally unparseable")},
		"testdata/ignored.go": {Data: []byte("intentionally unparseable")},
		"nested/tmp/bad.go":   {Data: []byte("intentionally unparseable")},
	}, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		maxCC, lines int
		want         []string
	}{
		{"reject over budget", 7, 4, []string{
			"branch.go:2:1: branching complexity 8 > 7",
			"branch.go:2:1: branching length 7 > 4 lines",
			"long.go:2:1: long length 5 > 4 lines",
		}},
		{"accept at limit", 8, 7, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := functionLimitViolations(sources, fset, tc.maxCC, tc.lines); !slices.Equal(got, tc.want) {
				t.Errorf("violations = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCLIStructAndMethodLimitsDetectsViolations(t *testing.T) {
	tree := fstest.MapFS{
		"cli/launch.go": {Data: []byte(`package cli
 type launcher struct { first, second int; embedded }
 type embedded struct{}
 func (launcher) start() {}
 func (*launcher) stop() {}
 func (embedded) ignore() {}
`)},
		"cli/more.go":        {Data: []byte("package cli; func (*launcher) reload() {}")},
		"cli/launch_test.go": {Data: []byte("package cli; func (*launcher) testOnly() {}")},
		"cli/ops/helper.go":  {Data: []byte("package ops; func (*launcher) otherPackage() {}")},
	}
	for _, tc := range []struct {
		name            string
		fields, methods int
		want            []string
	}{
		{"reject over budget", 2, 2, []string{"cli/launch.go:2:7: launcher has 3 fields (limit 2)", "cli.launcher has 3 methods (limit 2)"}},
		{"accept at limit", 3, 3, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cliStructAndMethodViolations(tree, tc.fields, tc.methods); !slices.Equal(got, tc.want) {
				t.Errorf("violations = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("dir wrapper", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "cli"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "cli", "ok.go"), []byte("package cli\ntype small struct{ a int }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := checkCLIStructAndMethodLimits(root, 15, 60); len(got) != 0 {
			t.Fatalf("unexpected violations: %v", got)
		}
	})
}
