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
	for _, violation := range functionLimitViolations(sources, fset, 15, 100) {
		t.Error(violation)
	}
}

const moduleImportPrefix = "github.com/akleizor/ccmorph/"

type structDef struct {
	pkg     string
	imports map[string]string
	st      *ast.StructType
}

type structKey struct {
	pkg  string
	name string
}

func fileImportDirs(f *ast.File) map[string]string {
	dirs := make(map[string]string)
	for _, spec := range f.Imports {
		imp, err := strconv.Unquote(spec.Path.Value)
		if err != nil || !strings.HasPrefix(imp, moduleImportPrefix) {
			continue
		}
		dir := strings.TrimPrefix(imp, moduleImportPrefix)
		alias := path.Base(dir)
		if spec.Name != nil {
			alias = spec.Name.Name
		}
		if alias != "" && alias != "_" && alias != "." {
			dirs[alias] = dir
		}
	}
	return dirs
}

func indexStructDefs(sources []guardSource) map[structKey]structDef {
	defs := make(map[structKey]structDef)
	for _, src := range sources {
		pkg := path.Dir(src.name)
		imports := fileImportDirs(src.file)
		ast.Inspect(src.file, func(node ast.Node) bool {
			decl, ok := node.(*ast.TypeSpec)
			if !ok {
				return true
			}
			if st, ok := decl.Type.(*ast.StructType); ok && st.Fields != nil {
				defs[structKey{pkg: pkg, name: decl.Name.Name}] = structDef{pkg: pkg, imports: imports, st: st}
			}
			return true
		})
	}
	return defs
}

func embeddedStructKey(expr ast.Expr, pkg string, imports map[string]string) (structKey, bool) {
	switch n := ast.Unparen(expr).(type) {
	case *ast.StarExpr:
		return embeddedStructKey(n.X, pkg, imports)
	case *ast.IndexExpr:
		return embeddedStructKey(n.X, pkg, imports)
	case *ast.IndexListExpr:
		return embeddedStructKey(n.X, pkg, imports)
	case *ast.Ident:
		return structKey{pkg: pkg, name: n.Name}, true
	case *ast.SelectorExpr:
		if id, ok := n.X.(*ast.Ident); ok {
			if dir, found := imports[id.Name]; found {
				return structKey{pkg: dir, name: n.Sel.Name}, true
			}
		}
	}
	return structKey{}, false
}

func effectiveStructFields(def structDef, defs map[structKey]structDef, visiting map[structKey]bool) int {
	if def.st == nil || def.st.Fields == nil {
		return 0
	}
	total := 0
	for _, field := range def.st.Fields.List {
		if len(field.Names) > 0 {
			total += len(field.Names)
			continue
		}
		if key, ok := embeddedStructKey(field.Type, def.pkg, def.imports); ok && !visiting[key] {
			if embedded, found := defs[key]; found {
				visiting[key] = true
				n := effectiveStructFields(embedded, defs, visiting)
				delete(visiting, key)
				if n == 0 {
					n = 1
				}
				total += n
				continue
			}
		}
		total++
	}
	return total
}

func structFieldLimitViolations(sources []guardSource, fset *token.FileSet, maxFields int) []string {
	defs := indexStructDefs(sources)
	var violations []string
	for _, src := range sources {
		pkg := path.Dir(src.name)
		imports := fileImportDirs(src.file)
		ast.Inspect(src.file, func(node ast.Node) bool {
			decl, ok := node.(*ast.TypeSpec)
			if !ok {
				return true
			}
			if st, ok := decl.Type.(*ast.StructType); ok && st.Fields != nil {
				key := structKey{pkg: pkg, name: decl.Name.Name}
				visiting := map[structKey]bool{key: true}
				fields := effectiveStructFields(structDef{pkg: pkg, imports: imports, st: st}, defs, visiting)
				if fields > maxFields {
					violations = append(violations, fmt.Sprintf("%s: %s has %d fields (limit %d)", fset.PositionFor(decl.Pos(), false), decl.Name, fields, maxFields))
				}
			}
			return true
		})
	}
	return violations
}

func typeMethodLimitViolations(sources []guardSource, maxTypeMethods int) []string {
	methodCounts := make(map[string]int)
	for _, src := range sources {
		pkgPrefix := path.Dir(src.name)
		for _, decl := range src.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil && len(fn.Recv.List) > 0 {
				if recv := receiverName(fn.Recv.List[0].Type); recv != "" {
					methodCounts[pkgPrefix+"."+recv]++
				}
			}
		}
	}
	typeNames := make([]string, 0, len(methodCounts))
	for name := range methodCounts {
		typeNames = append(typeNames, name)
	}
	slices.Sort(typeNames)
	var violations []string
	for _, name := range typeNames {
		if count := methodCounts[name]; count > maxTypeMethods {
			violations = append(violations, fmt.Sprintf("%s has %d methods (limit %d)", name, count, maxTypeMethods))
		}
	}
	return violations
}

func TestNoStructExceedsFieldLimit(t *testing.T) {
	t.Parallel()
	sources, fset, err := readGuardSources(os.DirFS(repoRoot(t)), ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, violation := range structFieldLimitViolations(sources, fset, 15) {
		t.Error(violation)
	}

	var b15, b16 strings.Builder
	b15.WriteString("package sample\ntype okStruct struct {\n")
	b16.WriteString("package sample\ntype bigStruct struct {\n")
	for i := 1; i <= 15; i++ {
		fmt.Fprintf(&b15, "\tf%d int\n", i)
		fmt.Fprintf(&b16, "\tf%d int\n", i)
	}
	b15.WriteString("}\n")
	b16.WriteString("\tf16 int\n}\n")
	embedSamePkg := `package sample
type inner struct { a, b, c, d, e, f, g, h int }
type embedOK struct { inner; x1, x2, x3, x4, x5, x6, x7 int }
type embedBig struct { *inner; x1, x2, x3, x4, x5, x6, x7, x8 int }
`
	embedCrossPkgA := `package shared
type Base struct { a, b, c, d, e, f, g, h, i int }
`
	embedCrossPkgB := `package consumer
import "github.com/akleizor/ccmorph/shared"
type CrossBig struct { shared.Base; x1, x2, x3, x4, x5, x6, x7 int }
`
	synSources, synFset, err := readGuardSources(fstest.MapFS{
		"ok.go":             {Data: []byte(b15.String())},
		"big.go":            {Data: []byte(b16.String())},
		"big_test.go":       {Data: []byte(b16.String())},
		"embed.go":          {Data: []byte(embedSamePkg)},
		"shared/base.go":    {Data: []byte(embedCrossPkgA)},
		"consumer/cross.go": {Data: []byte(embedCrossPkgB)},
	}, ".")
	if err != nil {
		t.Fatalf("self-test read failed: %v", err)
	}
	want := []string{
		"big.go:2:6: bigStruct has 16 fields (limit 15)",
		"consumer/cross.go:3:6: CrossBig has 16 fields (limit 15)",
		"embed.go:4:6: embedBig has 16 fields (limit 15)",
	}
	if got := structFieldLimitViolations(synSources, synFset, 15); !slices.Equal(got, want) {
		t.Fatalf("self-test violations = %q, want %q", got, want)
	}
}

func TestNoTypeExceedsMethodLimit(t *testing.T) {
	t.Parallel()
	sources, _, err := readGuardSources(os.DirFS(repoRoot(t)), ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, violation := range typeMethodLimitViolations(sources, 40) {
		t.Error(violation)
	}

	var okPkg, bigPkg strings.Builder
	okPkg.WriteString("package alpha\ntype Ok struct{}\n")
	bigPkg.WriteString("package beta\ntype Big struct{}\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&okPkg, "func (*Ok) m%d() {}\n", i)
		fmt.Fprintf(&bigPkg, "func (*Big) m%d() {}\n", i)
	}
	bigPkg.WriteString("func (Big) m41() {}\n")
	synSources, _, err := readGuardSources(fstest.MapFS{
		"alpha/ok.go":       {Data: []byte(okPkg.String())},
		"beta/big.go":       {Data: []byte(bigPkg.String())},
		"beta/big_test.go":  {Data: []byte("package beta\nfunc (*Big) mTest() {}\n")},
		"gamma/ok_other.go": {Data: []byte("package gamma\ntype Big struct{}\nfunc (*Big) m1() {}\n")},
	}, ".")
	if err != nil {
		t.Fatalf("self-test read failed: %v", err)
	}
	want := []string{"beta.Big has 41 methods (limit 40)"}
	if got := typeMethodLimitViolations(synSources, 40); !slices.Equal(got, want) {
		t.Fatalf("self-test violations = %q, want %q", got, want)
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
	if lines >= 2000 {
		t.Errorf("util has %d production lines, want fewer than 2000", lines)
	}
	if len(exclusive) > 5 {
		t.Errorf("util has %d exports used only by cli/ or cmd/ (limit 5): %s", len(exclusive), strings.Join(exclusive, ", "))
	}
	t.Logf("util: %d production lines; %d exports used only by cli/ or cmd/", lines, len(exclusive))
}

func TestCLIStructAndMethodLimits(t *testing.T) {
	t.Parallel()
	for _, violation := range checkCLIStructAndMethodLimits(repoRoot(t), 15, 40) {
		t.Error(violation)
	}
}

func checkCLIStructAndMethodLimits(root string, maxStructFields, maxTypeMethods int) []string {
	return cliStructAndMethodViolations(os.DirFS(root), maxStructFields, maxTypeMethods)
}

func forbiddenCLIFieldType(expr ast.Expr, controllers map[string]bool) (string, bool) {
	e := ast.Unparen(expr)
	prefix := ""
	if star, ok := e.(*ast.StarExpr); ok {
		prefix = "*"
		e = ast.Unparen(star.X)
	}
	id, ok := e.(*ast.Ident)
	if !ok {
		return "", false
	}
	if id.Name == "launcher" || id.Name == "launchController" || controllers[id.Name] {
		return prefix + id.Name, true
	}
	return "", false
}

// liveSessionControllers finds controller types by the session state they own,
// not their names. Scope each set to its package so equal names do not leak.
func liveSessionControllers(sources []guardSource) map[string]map[string]bool {
	controllers := map[string]map[string]bool{}
	for _, src := range sources {
		pkg := path.Dir(src.name)
		if controllers[pkg] == nil {
			controllers[pkg] = map[string]bool{}
		}
		ast.Inspect(src.file, func(node ast.Node) bool {
			decl, ok := node.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := decl.Type.(*ast.StructType)
			if !ok || st.Fields == nil {
				return true
			}
			for _, field := range st.Fields.List {
				if receiverName(field.Type) == "sessionState" {
					controllers[pkg][decl.Name.Name] = true
				}
			}
			return true
		})
	}
	return controllers
}

func cliStructAndMethodViolations(tree fs.FS, maxStructFields, maxTypeMethods int) []string {
	sources, fset, err := readGuardSources(tree, "cli")
	if err != nil {
		return []string{err.Error()}
	}
	defs := indexStructDefs(sources)
	var violations []string
	controllers := liveSessionControllers(sources)
	for _, src := range sources {
		pkgPrefix := path.Dir(src.name)
		imports := fileImportDirs(src.file)
		ast.Inspect(src.file, func(node ast.Node) bool {
			decl, ok := node.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := decl.Type.(*ast.StructType)
			if !ok || st.Fields == nil {
				return true
			}
			key := structKey{pkg: pkgPrefix, name: decl.Name.Name}
			fields := effectiveStructFields(structDef{pkg: pkgPrefix, imports: imports, st: st}, defs, map[structKey]bool{key: true})
			if fields > maxStructFields {
				violations = append(violations, fmt.Sprintf("%s: %s has %d fields (limit %d)", fset.PositionFor(decl.Pos(), false), decl.Name, fields, maxStructFields))
			}
			for _, field := range st.Fields.List {
				if bad, ok := forbiddenCLIFieldType(field.Type, controllers[pkgPrefix]); ok {
					violations = append(violations, fmt.Sprintf("%s: %s holds forbidden field type %s", fset.PositionFor(field.Pos(), false), decl.Name, bad))
				}
			}
			return true
		})
	}
	violations = append(violations, typeMethodLimitViolations(sources, maxTypeMethods)...)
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
	t.Run("ratchet limits 15 CC and 100 lines", func(t *testing.T) {
		var cc15, cc16 strings.Builder
		cc15.WriteString("package sample\nfunc cc15(a bool) {\n")
		cc16.WriteString("package sample\nfunc cc16(a bool) {\n")
		for range 14 {
			cc15.WriteString("\tif a {}\n")
			cc16.WriteString("\tif a {}\n")
		}
		cc15.WriteString("}\n")
		cc16.WriteString("\tif a {}\n}\n")

		var lines100, lines101 strings.Builder
		lines100.WriteString("package sample\nfunc lines100() {\n")
		lines101.WriteString("package sample\nfunc lines101() {\n")
		for range 98 {
			lines100.WriteByte('\n')
			lines101.WriteByte('\n')
		}
		lines100.WriteString("}\n")
		lines101.WriteString("\n}\n")

		rSources, rFset, err := readGuardSources(fstest.MapFS{
			"cc15.go":     {Data: []byte(cc15.String())},
			"cc16.go":     {Data: []byte(cc16.String())},
			"lines100.go": {Data: []byte(lines100.String())},
			"lines101.go": {Data: []byte(lines101.String())},
		}, ".")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"cc16.go:2:1: cc16 complexity 16 > 15",
			"lines101.go:2:1: lines101 length 101 > 100 lines",
		}
		if got := functionLimitViolations(rSources, rFset, 15, 100); !slices.Equal(got, want) {
			t.Errorf("violations = %q, want %q", got, want)
		}
	})
}

func TestCLIStructAndMethodLimitsDetectsViolations(t *testing.T) {
	tree := fstest.MapFS{
		"cli/launch.go": {Data: []byte(`package cli
 type runner struct { first, second int; embedded }
 type embedded struct{}
 func (runner) start() {}
 func (*runner) stop() {}
 func (embedded) ignore() {}
`)},
		"cli/more.go":        {Data: []byte("package cli; func (*runner) reload() {}")},
		"cli/launch_test.go": {Data: []byte("package cli; type testWrap struct { c *launchController }; func (*runner) testOnly() {}")},
		"cli/ops/helper.go":  {Data: []byte("package ops; func (*runner) otherPackage() {}")},
	}
	for _, tc := range []struct {
		name            string
		fields, methods int
		want            []string
	}{
		{"reject over budget", 2, 2, []string{"cli/launch.go:2:7: runner has 3 fields (limit 2)", "cli.runner has 3 methods (limit 2)"}},
		{"accept at limit", 3, 3, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cliStructAndMethodViolations(tree, tc.fields, tc.methods); !slices.Equal(got, tc.want) {
				t.Errorf("violations = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("rejects forbidden launcher and launchController fields", func(t *testing.T) {
		badTree := fstest.MapFS{
			"cli/wrap.go": {Data: []byte(`package cli
type wrapA struct { l launcher }
type wrapB struct { l *launcher }
type wrapC struct { c launchController }
type wrapD struct { *launchController }
type okStruct struct { x int }
type runManager struct { s *sessionState }
type badWrap struct { m *runManager }
`)},
			"cli/wrap_test.go": {Data: []byte(`package cli
type testWrap struct { l *launcher; c *launchController }
`)},
		}
		want := []string{
			"cli/wrap.go:2:21: wrapA holds forbidden field type launcher",
			"cli/wrap.go:3:21: wrapB holds forbidden field type *launcher",
			"cli/wrap.go:4:21: wrapC holds forbidden field type launchController",
			"cli/wrap.go:5:21: wrapD holds forbidden field type *launchController",
			"cli/wrap.go:8:23: badWrap holds forbidden field type *runManager",
		}
		if got := cliStructAndMethodViolations(badTree, 15, 40); !slices.Equal(got, want) {
			t.Errorf("violations = %q, want %q", got, want)
		}
	})
	t.Run("dir wrapper", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "cli"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "cli", "ok.go"), []byte("package cli\ntype small struct{ a int }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := checkCLIStructAndMethodLimits(root, 15, 40); len(got) != 0 {
			t.Fatalf("unexpected violations: %v", got)
		}
	})
}
