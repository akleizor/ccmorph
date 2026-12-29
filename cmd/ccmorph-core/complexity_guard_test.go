package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

const (
	moduleImportPrefix = "github.com/akleizor/ccmorph/"
	maxFunctionCC      = 15
	maxFunctionLines   = 100
	maxStructFields    = 15
	maxTypeMethods     = 25
)

type budgetFile struct {
	*ast.File
	dir     string
	imports []budgetImport
}
type budgetImport struct{ alias, dir string }
type budgetType struct {
	spec *ast.TypeSpec
	file *budgetFile
}
type budgetTree struct {
	*token.FileSet
	files []*budgetFile
	types map[string]budgetType
}

// Parse production source without build filtering so every platform counts.
func loadBudgetTree(t *testing.T, tree fs.FS) budgetTree {
	t.Helper()
	b, names := budgetTree{FileSet: token.NewFileSet(), types: map[string]budgetType{}}, map[string]string{}
	if err := fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if slices.Contains([]string{".git", ".claude", "vendor", "testdata", "tmp"}, d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		data, err := fs.ReadFile(tree, name)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(b.FileSet, name, data, 0)
		if err != nil {
			return err
		}
		dir := path.Dir(name)
		b.files, names[dir] = append(b.files, &budgetFile{File: f, dir: dir}), f.Name.Name
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, f := range b.files {
		f.indexImports(names)
		for name, obj := range f.Scope.Objects {
			if spec, ok := obj.Decl.(*ast.TypeSpec); ok {
				b.types[f.dir+"/"+name] = budgetType{spec, f}
			}
		}
	}
	return b
}

func (f *budgetFile) indexImports(names map[string]string) {
	for _, spec := range f.Imports {
		value, _ := strconv.Unquote(spec.Path.Value)
		imp, ok := strings.CutPrefix(value, moduleImportPrefix)
		if !ok {
			continue
		}
		alias := names[imp]
		if spec.Name != nil {
			alias = spec.Name.Name
		}
		if alias != "" && alias != "_" {
			f.imports = append(f.imports, budgetImport{alias, imp})
		}
	}
}

func (f *budgetFile) importDir(alias string) string {
	for _, imp := range f.imports {
		if imp.alias == alias {
			return imp.dir
		}
	}
	return ""
}

func (b budgetTree) pos(n ast.Node) token.Position { return b.PositionFor(n.Pos(), false) }

func (b budgetTree) under(root string) []*budgetFile {
	var out []*budgetFile
	for _, f := range b.files {
		if packageUnder(f.dir, root) {
			out = append(out, f)
		}
	}
	return out
}

func packageUnder(dir, root string) bool { return dir == root || strings.HasPrefix(dir, root+"/") }

func functionComplexity(fn ast.Node) int {
	cc := 1
	for n := range ast.Preorder(fn) {
		switch n := n.(type) {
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
	}
	return cc
}

func (b budgetTree) checkFunctions(report func(string, ...any), maxCC, maxLines int) {
	for _, f := range b.files {
		for fn := range ast.Preorder(f.File) {
			name := "function literal"
			switch n := fn.(type) {
			case *ast.FuncDecl:
				name = n.Name.Name
			case *ast.FuncLit:
			default:
				continue
			}
			start := b.pos(fn)
			if cc := functionComplexity(fn); cc > maxCC {
				report("%s: %s complexity %d > %d", start, name, cc, maxCC)
			}
			if lines := b.PositionFor(fn.End(), false).Line - start.Line + 1; lines > maxLines {
				report("%s: %s length %d > %d lines", start, name, lines, maxLines)
			}
		}
	}
}

func (b budgetTree) resolve(e ast.Expr, f *budgetFile) budgetType {
	switch n := ast.Unparen(e).(type) {
	case *ast.IndexExpr:
		return b.resolve(n.X, f)
	case *ast.IndexListExpr:
		return b.resolve(n.X, f)
	case *ast.Ident:
		if n.Obj != nil {
			spec, _ := n.Obj.Decl.(*ast.TypeSpec)
			return budgetType{spec, f}
		}
		if def := b.types[f.dir+"/"+n.Name]; def.spec != nil {
			return def
		}
		if n.IsExported() {
			for _, imp := range f.imports {
				if def := b.types[imp.dir+"/"+n.Name]; imp.alias == "." && def.spec != nil {
					return def
				}
			}
		}
	case *ast.SelectorExpr:
		if id, ok := n.X.(*ast.Ident); ok && id.Obj == nil {
			return b.types[f.importDir(id.Name)+"/"+n.Sel.Name]
		}
	}
	return budgetType{}
}

func (b budgetTree) fieldCount(e ast.Expr, f *budgetFile, seen map[*ast.TypeSpec]bool) int {
	switch n := ast.Unparen(e).(type) {
	case *ast.StarExpr:
		return b.fieldCount(n.X, f, seen)
	case *ast.StructType:
		count := 0
		for _, field := range n.Fields.List {
			if len(field.Names) != 0 {
				count += len(field.Names)
			} else {
				count += max(1, b.fieldCount(field.Type, f, seen))
			}
		}
		return count
	default:
		def := b.resolve(e, f)
		if def.spec == nil || seen[def.spec] {
			return 0
		}
		seen[def.spec] = true
		defer delete(seen, def.spec)
		return b.fieldCount(def.spec.Type, def.file, seen)
	}
}

func (b budgetTree) structs(f *budgetFile) func(func(*ast.StructType, *ast.TypeSpec) bool) {
	return func(yield func(*ast.StructType, *ast.TypeSpec) bool) {
		named := map[ast.Expr]*ast.TypeSpec{}
		for n := range ast.Preorder(f.File) {
			switch n := n.(type) {
			case *ast.TypeSpec:
				named[ast.Unparen(n.Type)] = n
			case *ast.StructType:
				if !yield(n, named[n]) {
					return
				}
			}
		}
	}
}

func (b budgetTree) checkFields(report func(string, ...any), files []*budgetFile, limit int) {
	for _, f := range files {
		for st, spec := range b.structs(f) {
			seen, name, pos := map[*ast.TypeSpec]bool{}, "anonymous struct", b.pos(st)
			if spec != nil {
				seen[spec], name, pos = true, spec.Name.Name, b.pos(spec)
			}
			if count := b.fieldCount(st, f, seen); count > limit {
				report("%s: %s has %d fields (limit %d)", pos, name, count, limit)
			}
		}
	}
}

func (b budgetTree) surfaceType(e ast.Expr, file *budgetFile) string {
	seen, pointer := map[*ast.TypeSpec]bool{}, false
	for {
		if ptr, ok := ast.Unparen(e).(*ast.StarExpr); ok {
			if pointer {
				return "" // **T is not part of T's surface.
			}
			pointer, e = true, ptr.X
		}
		def := b.resolve(e, file)
		if def.spec == nil || def.file.dir != file.dir || seen[def.spec] {
			return ""
		}
		key := file.dir + "/" + def.spec.Name.Name
		if b.types[key].spec == nil {
			return ""
		}
		if !def.spec.Assign.IsValid() {
			return key
		}
		seen[def.spec], file, e = true, def.file, def.spec.Type
	}
}

func (b budgetTree) checkMethods(report func(string, ...any), files []*budgetFile, limit int) {
	counts := map[string]int{}
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			params := fn.Recv
			if params == nil {
				params = fn.Type.Params
			}
			if len(params.List) > 0 {
				if key := b.surfaceType(params.List[0].Type, f); key != "" {
					counts[key]++
				}
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(counts)) {
		if n := counts[key]; n > limit {
			report("%s has %d methods and first-parameter functions (limit %d)", key, n, limit)
		}
	}
}

func (b budgetTree) utilScope() (int, []string) {
	lines, exports, higher, other := 0, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, f := range b.files {
		if f.dir == "util" {
			lines += b.File(f.Pos()).LineCount()
			for name, obj := range f.Scope.Objects {
				if ast.IsExported(name) && obj.Kind != ast.Bad {
					exports[name] = true
				}
			}
			continue
		}
		refs := other
		if packageUnder(f.dir, "cli") || packageUnder(f.dir, "cmd") {
			refs = higher
		}
		f.utilRefs(refs)
	}
	var exclusive []string
	for name := range higher {
		if exports[name] && !other[name] {
			exclusive = append(exclusive, name)
		}
	}
	slices.Sort(exclusive)
	return lines, exclusive
}

func (f *budgetFile) utilRefs(refs map[string]bool) {
	for _, imp := range f.imports {
		if imp.dir != "util" {
			continue
		}
		if imp.alias == "." {
			for _, id := range f.Unresolved {
				refs[id.Name] = true
			}
			continue
		}
		for n := range ast.Preorder(f.File) {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Obj == nil && id.Name == imp.alias {
					refs[sel.Sel.Name] = true
				}
			}
		}
	}
}

func cliFieldName(e ast.Expr) (name, ptr string) {
	for {
		switch n := ast.Unparen(e).(type) {
		case *ast.StarExpr:
			ptr, e = "*", n.X
		case *ast.IndexExpr:
			e = n.X
		case *ast.IndexListExpr:
			e = n.X
		case *ast.Ident:
			return n.Name, ptr
		default:
			return "", ""
		}
	}
}

func (b budgetTree) checkCLIControllers(report func(string, ...any), files []*budgetFile) {
	controllers := map[string]bool{}
	for _, f := range files {
		for st, spec := range b.structs(f) {
			if spec == nil {
				continue
			}
			for _, field := range st.Fields.List {
				if name, _ := cliFieldName(field.Type); name == "sessionState" {
					controllers[f.dir+"/"+spec.Name.Name] = true
				}
			}
		}
	}
	for _, f := range files {
		for st, spec := range b.structs(f) {
			if spec == nil {
				continue
			}
			for _, field := range st.Fields.List {
				if name, ptr := cliFieldName(field.Type); name == "launcher" || name == "launchController" || controllers[f.dir+"/"+name] {
					report("%s: %s holds forbidden field type %s%s", b.pos(field), spec.Name, ptr, name)
				}
			}
		}
	}
}

func repoBudget(t *testing.T) budgetTree { return loadBudgetTree(t, os.DirFS(repoRoot(t))) }

func collect(run func(func(string, ...any))) []string {
	var out []string
	run(func(f string, a ...any) { out = append(out, fmt.Sprintf(f, a...)) })
	return out
}

func assertEqual(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("violations = %q, want %q", got, want)
	}
}

func fieldList(prefix string, n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%d", prefix, i+1)
	}
	return strings.Join(out, ",")
}

func TestNoFunctionExceedsComplexityOrLength(t *testing.T) {
	t.Parallel()
	repoBudget(t).checkFunctions(t.Errorf, maxFunctionCC, maxFunctionLines)
}

func TestNoStructExceedsFieldLimit(t *testing.T) {
	t.Parallel()
	b := repoBudget(t)
	b.checkFields(t.Errorf, b.files, maxStructFields)
	big := "package s\ntype bigStruct struct{" + fieldList("f", 16) + " int}\n"
	embed := "package s\n" +
		"type inner struct{" + fieldList("a", 8) + " int}\n" +
		"type embedOK struct{inner;" + fieldList("x", 7) + " int}\n" +
		"type embedBig struct{*inner;" + fieldList("x", 8) + " int}\n" +
		"type Base struct{" + fieldList("a", 10) + " int}\ntype aliasBase Base\n" +
		"type definedBig struct{aliasBase;" + fieldList("x", 6) + " int}\n" +
		"var anon struct{" + fieldList("f", 16) + " int}\n" +
		"func local(){type aliasBase=*struct{" + fieldList("a", 11) + " int};var _ struct{I struct{aliasBase;" + fieldList("x", 5) + " int}}}\n" +
		"type cycleA cycleB\ntype cycleB=cycleA\ntype cycleHost struct{cycleA}\n"
	syn := loadBudgetTree(t, fstest.MapFS{
		"ok.go":             {Data: []byte("package s\ntype okStruct struct{" + fieldList("f", 15) + " int}\n")},
		"big.go":            {Data: []byte(big)},
		"big_test.go":       {Data: []byte(big)},
		"embed.go":          {Data: []byte(embed)},
		"shared/base.go":    {Data: []byte("package shared\ntype Base struct{" + fieldList("a", 9) + " int}\ntype Defined Base\ntype Alias=Defined\n")},
		"consumer/cross.go": {Data: []byte("package consumer\nimport o \"" + moduleImportPrefix + "shared\"\ntype CrossBig struct{o.Alias;" + fieldList("x", 7) + " int}\n")},
	})
	assertEqual(t, collect(func(r func(string, ...any)) { syn.checkFields(r, syn.files, maxStructFields) }), []string{
		"big.go:2:6: bigStruct has 16 fields (limit 15)",
		"consumer/cross.go:3:6: CrossBig has 16 fields (limit 15)",
		"embed.go:4:6: embedBig has 16 fields (limit 15)",
		"embed.go:7:6: definedBig has 16 fields (limit 15)",
		"embed.go:8:10: anonymous struct has 16 fields (limit 15)",
		"embed.go:9:92: anonymous struct has 16 fields (limit 15)",
	})
}

func TestNoTypeExceedsMethodLimit(t *testing.T) {
	t.Parallel()
	b := repoBudget(t)
	b.checkMethods(t.Errorf, b.files, maxTypeMethods)
}

func TestNoTypeExceedsMethodLimitFixture(t *testing.T) {
	t.Parallel()
	var ok, big, helpers strings.Builder
	ok.WriteString("package alpha\ntype Ok struct{}\n")
	big.WriteString("package beta\ntype Big struct{}\n")
	helpers.WriteString("package beta\ntype alias=Big\nfunc last(alias){}\n")
	for i := 1; i <= maxTypeMethods; i++ {
		fmt.Fprintf(&ok, "func(*Ok)m%d(){}\n", i)
		if i <= 15 {
			fmt.Fprintf(&big, "func(*Big)m%d(){}\n", i)
		}
		if i <= 10 {
			fmt.Fprintf(&helpers, "func f%d(*Big,int){}\n", i)
		}
	}
	syn := loadBudgetTree(t, fstest.MapFS{
		"alpha/ok.go":       {Data: []byte(ok.String())},
		"beta/big.go":       {Data: []byte(big.String())},
		"beta/helpers.go":   {Data: []byte(helpers.String())},
		"beta/big_test.go":  {Data: []byte("package beta\nfunc(*Big)mTest(){}\n")},
		"gamma/ok_other.go": {Data: []byte("package gamma\ntype Big struct{}\nfunc(*Big)m1(){}\n")},
		"alpha/ignored.go":  {Data: []byte("package alpha\nimport(\"context\";\"" + moduleImportPrefix + "beta\")\nfunc b(int,*Ok){}\nfunc e(context.Context,*Ok){}\nfunc m(*beta.Big,*Ok){}\nfunc d(**Ok){}\nfunc s[Ok any](Ok){}\n")},
	})
	assertEqual(t, collect(func(r func(string, ...any)) { syn.checkMethods(r, syn.files, maxTypeMethods) }), []string{"beta/Big has 26 methods and first-parameter functions (limit 25)"})
}

func TestUtilPackageScopeBudget(t *testing.T) {
	t.Parallel()
	lines, exclusive := repoBudget(t).utilScope()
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
	b := repoBudget(t)
	cli := b.under("cli")
	b.checkFields(t.Errorf, cli, maxStructFields)
	b.checkMethods(t.Errorf, cli, maxTypeMethods)
	b.checkCLIControllers(t.Errorf, cli)
}

func TestUtilPackageScopeCountsExternalProductionReferences(t *testing.T) {
	imp := `"` + moduleImportPrefix + `util"`
	b := loadBudgetTree(t, fstest.MapFS{
		"util/helpers.go":       {Data: []byte("package util\nfunc Shared(){}\nfunc Scoped(){}\nfunc Unused(){}\nfunc TestReferenceOnly(){}\nfunc(T)NotTopLevel(){}\ntype T struct{}\nvar CmdOnly=1\n")},
		"util/sub/consumer.go":  {Data: []byte("package sub\nimport " + imp + "\nfunc f(){util.Shared()}\n")},
		"cli/ops/consumer.go":   {Data: []byte("package ops\nimport u " + imp + "\nfunc f(){u.Shared();u.Scoped();u.TestReferenceOnly()}\n")},
		"cmd/tool/main.go":      {Data: []byte("package main\nimport . " + imp + "\nvar _=CmdOnly\n")},
		"peer/consumer.go":      {Data: []byte("package peer\nimport " + imp + "\nfunc f(){util.Shared()}\nfunc g(util struct{Scoped func()}){util.Scoped()}\n")},
		"peer/consumer_test.go": {Data: []byte("package peer\nimport " + imp + "\nfunc test(){util.TestReferenceOnly()}\n")},
	})
	if lines, only := b.utilScope(); lines != 8 || !slices.Equal(only, []string{"CmdOnly", "Scoped", "TestReferenceOnly"}) {
		t.Errorf("util scope = (%d, %q), want (8, [CmdOnly Scoped TestReferenceOnly])", lines, only)
	}
}

func TestComplexityGuardDetectsViolations(t *testing.T) {
	bad := []byte("not Go")
	b := loadBudgetTree(t, fstest.MapFS{
		"branch.go":           {Data: []byte("package s\nfunc branching(a,b bool,xs []int,ch chan int){\nif a&&b||a{}\nfor a{}\nfor range xs{}\nswitch{case a,b:default:}\nselect{case<-ch:default:}\n}\n")},
		"long.go":             {Data: []byte("package s\nfunc long(){" + strings.Repeat("\n", 4) + "}\n")},
		"ok.go":               {Data: []byte("package s;func ok(){}")},
		"ignored_test.go":     {Data: bad},
		".git/ignored.go":     {Data: bad},
		".claude/ignored.go":  {Data: bad},
		"vendor/ignored.go":   {Data: bad},
		"testdata/ignored.go": {Data: bad},
		"nested/tmp/bad.go":   {Data: bad},
	})
	assertEqual(t, collect(func(r func(string, ...any)) { b.checkFunctions(r, 7, 4) }), []string{"branch.go:2:1: branching complexity 8 > 7", "branch.go:2:1: branching length 7 > 4 lines", "long.go:2:1: long length 5 > 4 lines"})
	assertEqual(t, collect(func(r func(string, ...any)) { b.checkFunctions(r, 8, 7) }), nil)
	r := loadBudgetTree(t, fstest.MapFS{
		"cc15.go":      {Data: []byte("package s\nfunc cc15(a bool){" + strings.Repeat("if a{};", 14) + "}\n")},
		"cc16.go":      {Data: []byte("package s\nfunc cc16(a bool){" + strings.Repeat("if a{};", 15) + "}\n")},
		"lit_cc.go":    {Data: []byte("package s\nvar l=func(a bool){" + strings.Repeat("if a{};", 15) + "}\n")},
		"lit_lines.go": {Data: []byte("package s\nvar h=map[string]func(){\"b\":func(){" + strings.Repeat("\n", 100) + "}}\n")},
		"lines100.go":  {Data: []byte("package s\nfunc lines100(){" + strings.Repeat("\n", 99) + "}\n")},
		"lines101.go":  {Data: []byte("package s\nfunc lines101(){" + strings.Repeat("\n", 100) + "}\n")},
	})
	assertEqual(t, collect(func(rfn func(string, ...any)) { r.checkFunctions(rfn, maxFunctionCC, maxFunctionLines) }), []string{
		"cc16.go:2:1: cc16 complexity 16 > 15",
		"lines101.go:2:1: lines101 length 101 > 100 lines",
		"lit_cc.go:2:7: function literal complexity 16 > 15",
		"lit_lines.go:2:29: function literal length 101 > 100 lines",
	})
}

func TestCLIStructAndMethodLimitsDetectsViolations(t *testing.T) {
	b := loadBudgetTree(t, fstest.MapFS{
		"cli/launch.go":      {Data: []byte("package cli\ntype runner struct{first,second int;embedded}\ntype embedded struct{}\nfunc(runner)start(){}\nfunc(*runner)stop(){}\nfunc(embedded)ignore(){}\n")},
		"cli/more.go":        {Data: []byte("package cli;func(*runner)reload(){}")},
		"cli/launch_test.go": {Data: []byte("package cli;type testWrap struct{c *launchController};func(*runner)testOnly(){}")},
		"cli/ops/helper.go":  {Data: []byte("package ops;func(*runner)otherPackage(){}")},
	})
	check := func(b budgetTree, fs []*budgetFile, fields, methods int) []string {
		return collect(func(r func(string, ...any)) {
			b.checkFields(r, fs, fields)
			b.checkMethods(r, fs, methods)
			b.checkCLIControllers(r, fs)
		})
	}
	cli := b.under("cli")
	assertEqual(t, check(b, cli, 2, 2), []string{"cli/launch.go:2:6: runner has 3 fields (limit 2)", "cli/runner has 3 methods and first-parameter functions (limit 2)"})
	assertEqual(t, check(b, cli, 3, 3), nil)
	bad := loadBudgetTree(t, fstest.MapFS{
		"cli/wrap.go":      {Data: []byte("package cli\ntype a struct{l launcher}\ntype b struct{l *launcher}\ntype c struct{c launchController}\ntype d struct{*launchController}\ntype ok struct{x int}\ntype rm struct{s *sessionState}\ntype bad struct{m *rm}\n")},
		"cli/wrap_test.go": {Data: []byte("package cli\ntype t struct{l *launcher;c *launchController}\n")},
	})
	assertEqual(t, check(bad, bad.files, maxStructFields, maxTypeMethods), []string{
		"cli/wrap.go:2:15: a holds forbidden field type launcher",
		"cli/wrap.go:3:15: b holds forbidden field type *launcher",
		"cli/wrap.go:4:15: c holds forbidden field type launchController",
		"cli/wrap.go:5:15: d holds forbidden field type *launchController",
		"cli/wrap.go:8:17: bad holds forbidden field type *rm",
	})
}
