package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"unicode"
	"unicode/utf8"
)

func walkNonTestGo(tree fs.FS, visit func(path string, f *ast.File, fset *token.FileSet)) (int, error) {
	fset := token.NewFileSet()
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
		f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return err
		}
		files++
		visit(path, f, fset)
		return nil
	})
	return files, err
}

// scanGuardNodes applies the same check to typed builds and fixture files.
func scanGuardNodes(fset *token.FileSet, files []*ast.File, owner string, match func(ast.Node, []ast.Node) bool) []string {
	var findings []string
	for _, f := range files {
		if strings.HasPrefix(fset.PositionFor(f.Pos(), false).Filename, owner+"/") {
			continue
		}
		ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
			if match(n, stack) {
				findings = append(findings, fset.PositionFor(n.Pos(), false).String())
			}
			return true
		})
	}
	return findings
}

func guardMember(id *ast.Ident, info *types.Info, pkg string) string {
	obj := info.Uses[id]
	if obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == pkg && obj.Parent() == obj.Pkg().Scope() {
		return obj.Name()
	}
	return ""
}

func guardIdent(e ast.Expr) *ast.Ident {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return x
	case *ast.SelectorExpr:
		return x.Sel
	}
	return nil
}

func directCallOperand(n ast.Node, stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		switch p := stack[i].(type) {
		case *ast.SelectorExpr:
			if p.Sel != n {
				return false
			}
		case *ast.ParenExpr:
		case *ast.CallExpr:
			return p.Fun == n
		default:
			return false
		}
		n = stack[i]
	}
	return false
}

// Prove values only when all recorded writes agree. This is package-wide
// assignment tracking, not control-flow or pointer analysis.
type guardValues struct {
	info    *types.Info
	pkg     *types.Package
	writes  map[*types.Var][]ast.Expr
	unknown map[*types.Var]bool
}

func guardVar(e ast.Expr, info *types.Info) *types.Var {
	if id := guardIdent(e); id != nil {
		if v, ok := info.ObjectOf(id).(*types.Var); ok && v.Name() != "_" {
			return v.Origin()
		}
	}
	return nil
}

func visitStructLiteral(lit *ast.CompositeLit, info *types.Info, visit func(*types.Var, ast.Expr)) {
	typ := info.TypeOf(lit)
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	if st, ok := typ.Underlying().(*types.Struct); ok {
		for i, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				visit(guardVar(kv.Key, info), kv.Value)
			} else {
				visit(st.Field(i).Origin(), elt)
			}
		}
	}
}

func collectGuardValues(files []*ast.File, pkg *types.Package, info *types.Info) guardValues {
	v := guardValues{info, pkg, map[*types.Var][]ast.Expr{}, map[*types.Var]bool{}}
	record := func(lhs *types.Var, rhs ast.Expr) {
		if lhs != nil {
			v.writes[lhs] = append(v.writes[lhs], rhs)
		}
	}
	assign := func(lhs ast.Expr, rhs []ast.Expr, i int) {
		obj := guardVar(lhs, info)
		if i < len(rhs) {
			record(obj, rhs[i])
		} else {
			v.unknown[obj] = true
		}
	}
	for _, file := range files {
		for n := range ast.Preorder(file) {
			switch n := n.(type) {
			case *ast.FuncType:
				for _, field := range n.Params.List {
					for _, id := range field.Names {
						v.unknown[guardVar(id, info)] = true
					}
				}
			case *ast.ValueSpec:
				for i, id := range n.Names {
					if len(n.Values) == 0 {
						record(guardVar(id, info), nil) // implicit zero
					} else {
						assign(id, n.Values, i)
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					if n.Tok == token.ASSIGN || n.Tok == token.DEFINE {
						assign(lhs, n.Rhs, i)
					} else {
						v.unknown[guardVar(lhs, info)] = true
					}
				}
			case *ast.RangeStmt:
				v.unknown[guardVar(n.Key, info)], v.unknown[guardVar(n.Value, info)] = true, true
			case *ast.IncDecStmt:
				v.unknown[guardVar(n.X, info)] = true
			case *ast.UnaryExpr:
				if n.Op == token.AND {
					v.unknown[guardVar(n.X, info)] = true
				}
			case *ast.CompositeLit:
				visitStructLiteral(n, info, record)
			}
		}
	}
	return v
}

func (v guardValues) matches(e ast.Expr, all bool, match func(ast.Expr, func(ast.Expr) bool) bool) bool {
	seen := map[*types.Var]bool{}
	var visit func(ast.Expr) bool
	visit = func(e ast.Expr) bool {
		if e != nil {
			e = ast.Unparen(e)
		}
		if match(e, visit) {
			return true
		}
		obj := guardVar(e, v.info)
		if obj == nil || (all && v.unknown[obj]) || seen[obj] {
			return false
		}
		writes := v.writes[obj]
		if len(writes) == 0 {
			return obj.IsField() && obj.Pkg() == v.pkg && match(nil, visit)
		}
		seen[obj] = true
		defer delete(seen, obj)
		if all {
			return !slices.ContainsFunc(writes, func(rhs ast.Expr) bool { return !visit(rhs) })
		}
		return slices.ContainsFunc(writes, visit)
	}
	return visit(e)
}

func (v guardValues) stableInt(e ast.Expr, want int64) bool {
	return v.matches(e, true, func(e ast.Expr, visit func(ast.Expr) bool) bool {
		if e == nil {
			return want == 0
		}
		if value := v.info.Types[e].Value; value != nil && value.Kind() == constant.Int {
			n, ok := constant.Int64Val(value)
			return ok && n == want
		}
		// A zero integer survives an integer conversion unchanged.
		call, ok := e.(*ast.CallExpr)
		return want == 0 && ok && len(call.Args) == 1 && v.info.Types[call.Fun].IsType() && visit(call.Args[0])
	})
}

func syscallTrap(pkg *types.Package, name string) (int64, bool) {
	for _, imp := range pkg.Imports() {
		if imp.Path() == "syscall" {
			if trap, ok := imp.Scope().Lookup(name).(*types.Const); ok {
				return constant.Int64Val(trap.Val())
			}
		}
	}
	return 0, false
}

func processSignalMethod(e ast.Expr, info *types.Info, kind types.SelectionKind) bool {
	sel, _ := e.(*ast.SelectorExpr)
	method := info.Selections[sel]
	if method == nil || method.Kind() != kind || method.Obj().Name() != "Signal" {
		return false
	}
	ptr, ok := types.Unalias(method.Obj().(*types.Func).Signature().Recv().Type()).(*types.Pointer)
	if !ok {
		return false
	}
	recv, ok := types.Unalias(ptr.Elem()).(*types.Named)
	return ok && recv.Obj().Name() == "Process" && recv.Obj().Pkg() != nil && recv.Obj().Pkg().Path() == "os"
}

// guardCallInputs records argument expressions at statically resolved calls to
// functions in this package. Unknown or external callers contribute no evidence.
func guardCallInputs(files []*ast.File, pkg *types.Package, info *types.Info) map[*types.Var][]ast.Expr {
	inputs := map[*types.Var][]ast.Expr{}
	for _, f := range files {
		for n := range ast.Preorder(f) {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				continue
			}
			fn := calleeFunc(call, info)
			if fn == nil || fn.Pkg() != pkg {
				continue
			}
			sig := fn.Origin().Signature()
			params, args := sig.Params(), call.Args
			if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && info.Selections[sel] != nil && info.Selections[sel].Kind() == types.MethodExpr {
				args = args[1:]
			}
			count := params.Len()
			if sig.Variadic() {
				count--
			} // the variadic parameter is a slice, not one argument
			if len(args) < count {
				continue
			} // tuple-valued argument
			for i := range count {
				inputs[params.At(i)] = append(inputs[params.At(i)], args[i])
			}
		}
	}
	return inputs
}

// indexedGuardValue resolves a constant key into a slice, array or map literal.
// A missing map key and an omitted in-bounds array/slice element read as zero.
func indexedGuardValue(lit *ast.CompositeLit, key constant.Value, info *types.Info) (ast.Expr, bool) {
	switch typ := info.TypeOf(lit).Underlying().(type) {
	case *types.Map:
		for _, elt := range lit.Elts {
			kv := elt.(*ast.KeyValueExpr)
			if k := info.Types[kv.Key].Value; k != nil && k.Kind() == key.Kind() && constant.Compare(k, token.EQL, key) {
				return kv.Value, true
			} else if k == nil {
				return nil, false
			}
		}
		return nil, true
	case *types.Array, *types.Slice:
		if key.Kind() != constant.Int {
			return nil, false
		}
		want, ok := constant.Int64Val(key)
		if !ok || want < 0 {
			return nil, false
		}
		var index, length int64
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				index, _ = constant.Int64Val(info.Types[kv.Key].Value)
				elt = kv.Value
			}
			if index == want {
				return elt, true
			}
			index++
			length = max(length, index)
		}
		if arr, ok := typ.(*types.Array); ok {
			return nil, want < arr.Len()
		}
		return nil, want < length
	}
	return nil, false
}

func zeroProbeSignal(e ast.Expr, values guardValues, inputs map[*types.Var][]ast.Expr) bool {
	info := values.info
	seenParams := map[*types.Var]bool{}
	seenIndexes := map[*ast.IndexExpr]bool{}
	return values.matches(e, true, func(e ast.Expr, visit func(ast.Expr) bool) bool {
		switch e := e.(type) {
		case nil:
			return true
		case *ast.CallExpr:
			return len(e.Args) == 1 && info.Types[e.Fun].IsType() && visit(e.Args[0])
		case *ast.IndexExpr:
			key := info.Types[e.Index].Value
			if key == nil || seenIndexes[e] {
				return false
			}
			seenIndexes[e] = true
			defer delete(seenIndexes, e)
			return values.matches(e.X, true, func(table ast.Expr, _ func(ast.Expr) bool) bool {
				lit, ok := table.(*ast.CompositeLit)
				if !ok {
					return false
				}
				elt, ok := indexedGuardValue(lit, key, info)
				return ok && visit(elt)
			})
		}
		if c := info.Types[e].Value; c != nil && c.Kind() == constant.Int && constant.Sign(c) == 0 {
			return true
		}
		param := guardVar(e, info)
		if len(inputs[param]) == 0 || len(values.writes[param]) != 0 || seenParams[param] {
			return false
		}
		seenParams[param] = true
		defer delete(seenParams, param)
		return slices.ContainsFunc(inputs[param], visit)
	})
}

func scanLivenessProbes(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	values := collectGuardValues(files, pkg, info)
	inputs := guardCallInputs(files, pkg, info)
	killTrap, hasKillTrap := syscallTrap(pkg, "SYS_KILL")
	return scanGuardNodes(fset, files, "util/proc", func(n ast.Node, stack []ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			return guardMember(x, info, "syscall") == "Kill" && !directCallOperand(x, stack)
		case *ast.CallExpr:
			switch guardMember(guardIdent(x.Fun), info, "syscall") {
			case "Kill":
				return len(x.Args) == 2 && zeroProbeSignal(x.Args[1], values, inputs)
			case "Syscall", "Syscall6", "RawSyscall", "RawSyscall6":
				return len(x.Args) >= 3 && hasKillTrap && values.stableInt(x.Args[0], killTrap) && zeroProbeSignal(x.Args[2], values, inputs)
			}
			switch len(x.Args) {
			case 1:
				return values.matches(x.Fun, true, func(e ast.Expr, _ func(ast.Expr) bool) bool { return processSignalMethod(e, info, types.MethodVal) }) && zeroProbeSignal(x.Args[0], values, inputs)
			case 2:
				return values.matches(x.Fun, true, func(e ast.Expr, _ func(ast.Expr) bool) bool { return processSignalMethod(e, info, types.MethodExpr) }) && zeroProbeSignal(x.Args[1], values, inputs)
			}
		}
		return false
	})
}

func scanDirectFlock(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	values := collectGuardValues(files, pkg, info)
	flock, hasFlock := syscallTrap(pkg, "SYS_FLOCK")
	fcntl, hasFcntl := syscallTrap(pkg, "SYS_FCNTL")
	return scanGuardNodes(fset, files, "util/paths", func(n ast.Node, _ []ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			name := guardMember(n, info, "syscall")
			return name == "Flock" || name == "FcntlFlock" || name == "SYS_FLOCK"
		case *ast.CallExpr:
			switch guardMember(guardIdent(n.Fun), info, "syscall") {
			case "Syscall", "Syscall6", "RawSyscall", "RawSyscall6":
				trap := n.Args[0]
				// Direct SYS_FLOCK references are already reported at the identifier.
				return (hasFcntl && values.stableInt(trap, fcntl)) ||
					(hasFlock && guardMember(guardIdent(trap), info, "syscall") != "SYS_FLOCK" && values.stableInt(trap, flock))
			}
		}
		return false
	})
}

func guardString(e ast.Expr, info *types.Info) string {
	v := info.Types[e].Value
	if v != nil && v.Kind() == constant.String {
		return constant.StringVal(v)
	}
	return ""
}

func shellQuotePair(old, replacement ast.Expr, info *types.Info) bool {
	s := guardString(replacement, info)
	return guardString(old, info) == "'" && (strings.Contains(s, `'\''`) || strings.Contains(s, `'"'"'`))
}

func shellQuoteCall(call *ast.CallExpr, info *types.Info) bool {
	switch guardMember(guardIdent(call.Fun), info, "strings") {
	case "ReplaceAll", "Replace":
		return shellQuotePair(call.Args[1], call.Args[2], info)
	case "NewReplacer":
		for i := 0; i+1 < len(call.Args); i += 2 {
			if shellQuotePair(call.Args[i], call.Args[i+1], info) {
				return true
			}
		}
	}
	return false
}

func scanShellQuote(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "util/paths", func(n ast.Node, _ []ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		return ok && shellQuoteCall(call, info)
	})
}

// shellUnquoteOperand reports whether the literal is the search operand of a
// strings.Replace/ReplaceAll undoing the shell requote idiom — a
// reader, not a writer.
func shellUnquoteOperand(lit ast.Expr, stack []ast.Node, info *types.Info) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		switch p := stack[i].(type) {
		case *ast.CallExpr:
			switch guardMember(guardIdent(p.Fun), info, "strings") {
			case "Replace", "ReplaceAll":
			default:
				return false
			}
			if len(p.Args) < 3 || p.Args[1] != lit {
				return false
			}
			return guardString(p.Args[2], info) == "'"
		case *ast.ParenExpr:
		default:
			return false
		}
	}
	return false
}

// scanShellQuoteIdiom catches literals that spell the shell requote idiom in
// any form, even when the quoting avoids the Replace family: a Join/Split
// rewrite rebuilds util/paths.ShellQuote word for word and the call-shape
// guard above cannot see it.
func scanShellQuoteIdiom(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "util/paths", func(n ast.Node, stack []ast.Node) bool {
		var expr ast.Expr
		switch n := n.(type) {
		case *ast.BasicLit:
			expr = n
		case *ast.BinaryExpr:
			expr = n
		default:
			return false
		}
		s := guardString(expr, info)
		if !strings.Contains(s, `'\''`) && !strings.Contains(s, `'\\''`) {
			return false
		}
		// settingscompose/fold.go only reads the idiom back off legacy usage
		// hooks (#638): the unquote Replace and the quoted-word pattern are
		// the two sanctioned reader uses.
		if fset.PositionFor(expr.Pos(), false).Filename != "settingscompose/fold.go" {
			return true
		}
		return !strings.Contains(s, `'\\''`) && !shellUnquoteOperand(expr, stack, info)
	})
}

type lockedImporter struct {
	mu  sync.Mutex
	imp types.Importer
}

func (l *lockedImporter) Import(path string) (*types.Package, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.imp.Import(path)
}

var sharedFixtureImporter = &lockedImporter{imp: importer.ForCompiler(token.NewFileSet(), "source", nil)}

func assertGuardFixture(t *testing.T, path, src string, scan typedGuardScan, lines ...int) {
	t.Helper()
	assertGuardFixtureFiles(t, fstest.MapFS{path: {Data: []byte(src)}}, path, scan, lines...)
}

func assertGuardFixtureFiles(t *testing.T, tree fstest.MapFS, path string, scan typedGuardScan, lines ...int) {
	t.Helper()
	got := typedGuardFixture(t, tree, sharedFixtureImporter, scan)
	var want []string
	for _, line := range lines {
		want = append(want, fmt.Sprintf("%s:%d", path, line))
	}
	for i, s := range got {
		pos, _, _ := strings.Cut(s, ": ")
		got[i] = pos[:strings.LastIndexByte(pos, ':')]
	}
	if !slices.Equal(got, want) {
		t.Fatalf("fixture findings = %v, want %v", got, want)
	}
}

func TestLivenessProbeSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanLivenessProbes)
	assertGuardFixture(t, "other/probe.go", `package sample
import s "syscall"
func probe(pid int) error { return s.Kill(pid, 0) } // bad
func terminate(pid int) error { return s.Kill(pid, s.SIGTERM) }
`, scanLivenessProbes, 3)
}
func TestFlockSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanDirectFlock)
	assertGuardFixture(t, "other/lock.go", `package sample
import s "syscall"
var _ = s.Flock // bad
var _ = s.Close
`, scanDirectFlock, 3)
}

const guardModulePrefix = "github.com/akleizor/ccmorph/"

// Index interface methods mentioned anywhere in this build, including the
// parameter and return types of imported calls. A matching name is not enough:
// the receiver must implement the entire interface.
func forwardingInterfaces(pkgs []typedBuildPkg) map[string][]*types.Interface {
	interfaces := map[string][]*types.Interface{}
	seen := map[types.Type]bool{}
	seenInterfaces := map[*types.Interface]bool{}
	var collect func(types.Type)
	collect = func(typ types.Type) {
		if typ == nil || seen[typ] {
			return
		}
		seen[typ] = true
		switch t := typ.Underlying().(type) {
		case *types.Interface:
			if t.IsMethodSet() && !seenInterfaces[t] {
				seenInterfaces[t] = true
				for i := range t.NumMethods() {
					id := t.Method(i).Id()
					interfaces[id] = append(interfaces[id], t)
				}
			}
		case *types.Signature:
			collect(t.Params())
			collect(t.Results())
		case *types.Tuple:
			for i := range t.Len() {
				collect(t.At(i).Type())
			}
		}
	}
	for _, p := range pkgs {
		for _, tv := range p.info.Types {
			collect(tv.Type)
		}
	}
	return interfaces
}

func forwardingCall(body *ast.BlockStmt, info *types.Info) *ast.CallExpr {
	if body == nil {
		return nil
	}
	var expr ast.Expr
	switch len(body.List) {
	case 1:
		switch stmt := body.List[0].(type) {
		case *ast.ReturnStmt:
			if len(stmt.Results) == 1 {
				expr = stmt.Results[0]
			}
		case *ast.ExprStmt:
			expr = stmt.X
		}
	case 2:
		assign, ok := body.List[0].(*ast.AssignStmt)
		ret, returns := body.List[1].(*ast.ReturnStmt)
		if !ok || !returns || assign.Tok != token.DEFINE || len(assign.Rhs) != 1 || len(assign.Lhs) != len(ret.Results) {
			return nil
		}
		for i, lhs := range assign.Lhs {
			temp := info.Defs[guardIdent(lhs)]
			if temp == nil || temp != info.Uses[guardIdent(ret.Results[i])] {
				return nil
			}
		}
		expr = assign.Rhs[0]
	}
	call, _ := ast.Unparen(expr).(*ast.CallExpr)
	return call
}

func internalForwardTarget(target *types.Func, pkg *types.Package) bool {
	return target != nil && target.Pkg() != nil && target.Pkg() != pkg &&
		strings.HasPrefix(target.Pkg().Path(), guardModulePrefix) && target.Signature().Recv() == nil
}

// These bindings are explicitly swapped by their owning package's tests.
// Pin both ends so an unrelated alias cannot inherit a seam exemption.
func forwardingTestSeam(v *types.Var, target *types.Func) bool {
	switch strings.TrimPrefix(v.Pkg().Path(), guardModulePrefix) + "." + v.Name() {
	case "adapter.freePortFn":
		return target.FullName() == guardModulePrefix+"util/bridge.FreePort"
	case "cli.probeDaemon":
		return target.FullName() == guardModulePrefix+"util/daemonclient.ProbeDaemonHealth"
	case "cli.probeListing":
		return target.FullName() == guardModulePrefix+"cli/ops.ProbeListing"
	case "cli.probeListingWhy":
		return target.FullName() == guardModulePrefix+"cli/ops.ProbeListingWhy"
	case "cli.launchListing":
		return target.FullName() == guardModulePrefix+"cli/ops.LaunchListing"
	case "cli.reachListing":
		return target.FullName() == guardModulePrefix+"cli/ops.ReachListing"
	case "cli.reachGatewayStatus":
		return target.FullName() == guardModulePrefix+"cli/ops.ReachGatewayStatus"
	case "cli.isTTY":
		return target.FullName() == guardModulePrefix+"util.IsTerminal"
	case "quota.readKeychain":
		return target.FullName() == guardModulePrefix+"util.ReadSigninKeychain"
	case "settingscompose.readFile":
		return target.FullName() == guardModulePrefix+"util/paths.ReadRegularFile"
	case "shim.priceCacheReadFile":
		return target.FullName() == guardModulePrefix+"util/paths.ReadRegularFile"
	case "util/bridge.argvOfPID":
		return target.FullName() == guardModulePrefix+"util.ArgvOf"
	}
	return false
}

func scanPureForwardingWrappers(pkgs []typedBuildPkg) []string {
	interfaces := forwardingInterfaces(pkgs)
	var findings []string
	for _, p := range pkgs {
		report := func(pos token.Pos, name string, target *types.Func) {
			findings = append(findings, fmt.Sprintf("%s: %s only forwards to %s", p.fset.PositionFor(pos, false), name, target.FullName()))
		}
		checkBody := func(pos token.Pos, name string, sig *types.Signature, body *ast.BlockStmt, methodID string) {
			call := forwardingCall(body, p.info)
			if call == nil {
				return
			}
			target := calleeFunc(call, p.info)
			if !internalForwardTarget(target, p.pkg) || len(call.Args) != sig.Params().Len() {
				return
			}
			for i, arg := range call.Args {
				id, ok := ast.Unparen(arg).(*ast.Ident)
				if !ok || p.info.Uses[id] != sig.Params().At(i) {
					return
				}
			}
			// A method may need to keep its signature for an actual interface.
			if recv := sig.Recv(); recv != nil && slices.ContainsFunc(interfaces[methodID], func(iface *types.Interface) bool {
				return types.Implements(recv.Type(), iface)
			}) {
				return
			}
			report(pos, name, target)
		}
		for _, f := range p.files {
			for _, decl := range f.Decls {
				switch decl := decl.(type) {
				case *ast.FuncDecl:
					fn := p.info.Defs[decl.Name].(*types.Func)
					checkBody(decl.Pos(), fn.FullName(), fn.Signature(), decl.Body, fn.Id())
				case *ast.GenDecl:
					if decl.Tok != token.VAR {
						continue
					}
					for _, spec := range decl.Specs {
						v := spec.(*ast.ValueSpec)
						if len(v.Names) != len(v.Values) {
							continue
						}
						for i, id := range v.Names {
							if id.Name == "_" {
								continue
							}
							obj := p.info.Defs[id].(*types.Var)
							name := p.pkg.Path() + "." + obj.Name()
							expr := ast.Unparen(v.Values[i])
							if lit, ok := expr.(*ast.FuncLit); ok {
								checkBody(id.Pos(), name, p.info.TypeOf(lit).(*types.Signature), lit.Body, "")
							} else if target := guardFunc(expr, p.info); internalForwardTarget(target, p.pkg) && !forwardingTestSeam(obj, target) {
								report(id.Pos(), name, target)
							}
						}
					}
				}
			}
		}
	}
	return findings
}

func TestNoPureForwardingWrappers(t *testing.T) {
	t.Parallel()
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, b := range builds {
		for _, finding := range scanPureForwardingWrappers(b.pkgs) {
			if !seen[finding] {
				t.Error(finding)
				seen[finding] = true
			}
		}
	}
}

func TestNoPureForwardingWrappersFixture(t *testing.T) {
	const leafPath = guardModulePrefix + "fixture/leaf"
	fset := token.NewFileSet()
	leaf, err := parser.ParseFile(fset, "leaf.go", "package leaf; func Run(s string) string { return s }", parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _ := guardTypeCheck(t, fset, types.Config{}, leafPath, []*ast.File{leaf})
	imp := guardBuildImporter{external: sharedFixtureImporter, checked: map[string]*types.Package{leafPath: pkg}}
	got := typedGuardFixture(t, fstest.MapFS{"wrapper.go": {Data: []byte(`package fixture
import "` + leafPath + `"
func forward(s string) string { return leaf.Run(s) }
func transform(s string) string { return leaf.Run(s+"!") }
`)}}, imp, func(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		return scanPureForwardingWrappers([]typedBuildPkg{{fset: fset, files: files, pkg: pkg, info: info}})
	})
	if len(got) != 1 || !strings.HasPrefix(got[0], "wrapper.go:3:") {
		t.Fatalf("fixture findings = %v, want only the forwarder", got)
	}
}
func TestShellQuoteSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanShellQuote)
	const fixture = `package sample
import s "strings"
func quote(v string) string { return s.ReplaceAll(v, "'", "'\\''") }
func shlex(v string) string { return s.ReplaceAll(v, "'", "'\"'\"'") }
func replace(v string) string { return s.Replace(v, "'", "'\\''", -1) }
var replacer = s.NewReplacer("a", "b", "'", "'\"'\"'")
func strip(v string) string { return s.ReplaceAll(v, "'", "") }
`
	assertGuardFixture(t, "other/quote.go", fixture, scanShellQuote, 3, 4, 5, 6)
	assertGuardFixture(t, "util/paths/quote.go", fixture, scanShellQuote)
}

func TestShellQuoteIdiomSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, func(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		findings := scanShellQuoteIdiom(fset, files, pkg, info)
		for i := range findings {
			findings[i] += `: quote through util/paths.ShellQuote; only its unquote readers may spell the '\'' idiom`
		}
		return findings
	})
	const idiomFixture = `package sample
import s "strings"
func joined(v string) string { return s.Join(s.Split(v, "'"), "'\\''") }
func requote(v string) string { return "'" + s.ReplaceAll(v, "'", "'\\''") + "'" }
func unquote(v string) string { return s.ReplaceAll(v, "'\\''", "'") }
var word = "'(?:[^']|'\\\\'')*'"
const splitIdiom = "'" + "\\''"
`
	assertGuardFixture(t, "other/quote.go", idiomFixture, scanShellQuoteIdiom, 3, 4, 5, 6, 7)
	assertGuardFixture(t, "util/paths/quote.go", idiomFixture, scanShellQuoteIdiom)
	assertGuardFixture(t, "settingscompose/fold.go", idiomFixture, scanShellQuoteIdiom, 3, 4, 7)
}

// confSeparator matches string constants and their explicit []byte conversions.
func confSeparator(expr ast.Expr, info *types.Info) string {
	if call, ok := ast.Unparen(expr).(*ast.CallExpr); ok && len(call.Args) == 1 &&
		info.Types[call.Fun].IsType() && types.Identical(info.TypeOf(call), types.NewSlice(types.Typ[types.Byte])) {
		expr = call.Args[0]
	}
	return guardString(expr, info)
}

type confFunction struct {
	callees, callers []*confFunction
	splits           []token.Pos
	reads, lines     bool
	names, confPath  bool
	canReturnContent bool
	returnsConf      bool
}

func confContentResult(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] || types.Identical(t, types.Universe.Lookup("error").Type()) {
		return false
	}
	seen[t] = true
	switch t := t.(type) {
	case *types.Named:
		return confContentResult(t.Underlying(), seen)
	case *types.Basic:
		return t.Kind() == types.String
	case *types.Slice:
		return confSequenceContent(t.Elem(), seen)
	case *types.Array:
		return confSequenceContent(t.Elem(), seen)
	case *types.Pointer:
		return confContentHandle(t.Elem()) || confContentResult(t.Elem(), seen)
	case *types.Struct:
		return confStructContent(t, seen)
	case *types.Map:
		return confContentResult(t.Key(), seen) || confContentResult(t.Elem(), seen)
	case *types.Chan:
		return confContentResult(t.Elem(), seen)
	case *types.Interface:
		return true // Includes io.Reader and interfaces carrying raw contents.
	}
	return false
}

func confSequenceContent(elem types.Type, seen map[types.Type]bool) bool {
	return types.Identical(elem, types.Typ[types.Byte]) || confContentResult(elem, seen)
}

func confContentHandle(elem types.Type) bool {
	named, ok := types.Unalias(elem).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	obj := named.Obj()
	switch obj.Pkg().Path() {
	case "os":
		return obj.Name() == "File"
	case "bufio":
		return obj.Name() == "Scanner" || obj.Name() == "Reader"
	}
	return false
}

func confStructContent(t *types.Struct, seen map[types.Type]bool) bool {
	for field := range t.Fields() {
		if confContentResult(field.Type(), seen) {
			return true
		}
	}
	return false
}

func hasConfContentResult(sig *types.Signature) bool {
	seen := map[types.Type]bool{}
	for result := range sig.Results().Variables() {
		if confContentResult(result.Type(), seen) {
			return true
		}
	}
	return false
}

func confReader(call *ast.CallExpr, info *types.Info) bool {
	callee := guardIdent(call.Fun)
	switch guardMember(callee, info, "os") {
	case "ReadFile", "Open", "OpenFile":
		return true
	}
	switch guardMember(callee, info, "github.com/akleizor/ccmorph/util/paths") {
	case "ReadRegularFile", "OpenRegular":
		return true
	}
	return false
}

func confFuncOrigin(fn *types.Func) *types.Func {
	if fn == nil {
		return nil
	}
	return fn.Origin()
}

// Resolve filename helpers and initializers only from a read's path argument.
func confPathArgument(expr ast.Expr, bodies map[*types.Func]*ast.BlockStmt, values guardValues) bool {
	seen := map[*ast.BlockStmt]bool{}
	return values.matches(expr, false, func(e ast.Expr, visit func(ast.Expr) bool) bool {
		if strings.HasSuffix(guardString(e, values.info), ".conf") {
			return true
		}
		switch e := e.(type) {
		case *ast.BinaryExpr:
			return visit(e.X) || visit(e.Y)
		case *ast.CallExpr:
			if guardMember(guardIdent(e.Fun), values.info, "path/filepath") == "Join" && len(e.Args) > 0 {
				// A fixed leaf determines the filename even if a directory is derived from a .conf name.
				leaf := guardString(e.Args[len(e.Args)-1], values.info)
				if filepath.IsLocal(leaf) && filepath.Base(leaf) == leaf && leaf != "." {
					return strings.HasSuffix(leaf, ".conf")
				}
			}
			return slices.ContainsFunc(e.Args, visit) || confPathResult(bodies[confFuncOrigin(calleeFunc(e, values.info))], seen, visit)
		}
		return false
	})
}

func confPathResult(body *ast.BlockStmt, seen map[*ast.BlockStmt]bool, visit func(ast.Expr) bool) bool {
	if body == nil || seen[body] {
		return false
	}
	seen[body] = true
	defer delete(seen, body)
	found := false
	ast.Inspect(body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			found = found || slices.ContainsFunc(n.Results, visit)
		}
		return !found
	})
	return found
}

func (f *confFunction) recordSplit(call *ast.CallExpr, info *types.Info) {
	callee := guardIdent(call.Fun)
	method := guardMember(callee, info, "strings")
	if method == "" {
		method = guardMember(callee, info, "bytes")
	}
	f.lines = f.lines || method == "Lines" || guardMember(callee, info, "bufio") == "NewScanner"
	if len(call.Args) < 2 {
		return
	}
	sep := confSeparator(call.Args[1], info)
	switch method {
	case "Split", "SplitSeq", "Cut", "SplitN", "SplitAfter", "SplitAfterN", "Index", "IndexAny":
		f.lines = f.lines || sep == "\n" && method != "Index" && method != "IndexAny"
		if sep == "=" {
			f.splits = append(f.splits, call.Pos())
		}
	case "CutPrefix", "HasPrefix", "TrimPrefix":
		if strings.Contains(sep, "=") {
			f.splits = append(f.splits, call.Pos())
		}
	case "IndexByte":
		if v := info.Types[call.Args[1]].Value; v != nil && v.Kind() == constant.Int && constant.Compare(v, token.EQL, constant.MakeInt64('=')) {
			f.splits = append(f.splits, call.Pos())
		}
	}
}

func confParserName(name string) bool {
	name = strings.ToLower(name)
	return strings.Contains(name, "conf") && slices.ContainsFunc([]string{"parse", "read", "load", "fields"}, func(word string) bool {
		return strings.Contains(name, word)
	})
}

// scanConfLineSplits guards the one conf-line grammar: profile.ParseConf.
func scanConfLineSplits(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	functions := map[*types.Func]*confFunction{}
	bodies := map[*types.Func]*ast.BlockStmt{}
	for _, file := range files {
		if strings.HasPrefix(fset.PositionFor(file.Pos(), false).Filename, "profile/") {
			continue
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				obj := info.Defs[fn.Name].(*types.Func)
				functions[obj] = &confFunction{canReturnContent: hasConfContentResult(obj.Signature())}
				bodies[obj] = fn.Body
			}
		}
	}
	values := collectGuardValues(files, pkg, info)
	var seeds, returners []*confFunction
	for fn, facts := range functions {
		// The walk also covers calls and splits inside nested function literals.
		facts.collect(bodies[fn], functions, bodies, values)
		readsConf := facts.reads && (facts.names || facts.confPath)
		if readsConf || facts.lines && confParserName(fn.Name()) {
			seeds = append(seeds, facts)
		}
		if readsConf && facts.canReturnContent {
			facts.returnsConf = true
			returners = append(returners, facts)
		}
	}
	return confSplitFindings(fset, appendConfCallerSeeds(seeds, returners))
}

// Walk up through content-returning wrappers. Every caller can parse the
// returned contents, even if it does not return those contents itself.
func appendConfCallerSeeds(seeds, returners []*confFunction) []*confFunction {
	for len(returners) > 0 {
		f := returners[len(returners)-1]
		returners = returners[:len(returners)-1]
		for _, caller := range f.callers {
			seeds = append(seeds, caller)
			if caller.canReturnContent && !caller.returnsConf {
				caller.returnsConf = true
				returners = append(returners, caller)
			}
		}
	}
	return seeds
}

func (f *confFunction) collect(body *ast.BlockStmt, functions map[*types.Func]*confFunction, bodies map[*types.Func]*ast.BlockStmt, values guardValues) {
	linked := map[*confFunction]bool{}
	for node := range ast.Preorder(body) {
		var callee *types.Func
		switch n := node.(type) {
		case *ast.Ident, *ast.SelectorExpr:
			// A function can carry conf content whether called directly, assigned, or passed on.
			callee = guardFunc(n.(ast.Expr), values.info)
		case *ast.CallExpr:
			callee = calleeFunc(n, values.info)
			if confReader(n, values.info) && len(n.Args) > 0 {
				f.reads = true
				f.confPath = f.confPath || confPathArgument(n.Args[0], bodies, values)
			}
			f.recordSplit(n, values.info)
		}
		if target := functions[confFuncOrigin(callee)]; target != nil && !linked[target] {
			linked[target] = true
			f.callees = append(f.callees, target)
			target.callers = append(target.callers, f)
		}
		if e, ok := node.(ast.Expr); ok && !f.names {
			f.names = strings.HasSuffix(guardString(e, values.info), ".conf")
		}
	}
}

func confSplitFindings(fset *token.FileSet, seeds []*confFunction) []string {
	var positions []token.Pos
	seen := map[*confFunction]bool{}
	for len(seeds) > 0 {
		f := seeds[len(seeds)-1]
		seeds = seeds[:len(seeds)-1]
		if seen[f] {
			continue
		}
		seen[f] = true
		positions = append(positions, f.splits...)
		seeds = append(seeds, f.callees...)
	}
	slices.Sort(positions)
	var findings []string
	for _, pos := range positions {
		findings = append(findings, fset.PositionFor(pos, false).String())
	}
	return findings
}

func TestConfParsingSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, func(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		findings := scanConfLineSplits(fset, files, pkg, info)
		for i := range findings {
			findings[i] += ": read <name>.conf through profile.ParseConf; only the profile package splits conf key=value lines"
		}
		return findings
	})
	testConfParserFixtures(t)
}

func testConfParserFixtures(t *testing.T) {
	assertGuardFixture(t, "other/conf.go", `package sample
import ("io"; "os"; "strings")
func raw[T any]() (*os.File, error) { return os.OpenFile("x.conf", os.O_RDONLY, 0) }
func load() { f,_:=raw[int](); b,_:=io.ReadAll(f); fields(string(b)) }
func fields(b string) { strings.Cut(b,"=") }
func readOnly() error { f,e:=os.Open("x.conf"); if e!=nil{return e}; return f.Close() }
func unrelated(env string) { _=readOnly(); strings.Cut(env,"=") }
`, scanConfLineSplits, 5)
}

func isPathText(s string) bool {
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~/") || !strings.ContainsAny(s, " \t\r\n")
}

func containsClaudeDir(s string) bool {
	return strings.Contains(s, "/") && isPathText(s) && slices.Contains(strings.Split(s, "/"), ".claude")
}

func stringPlus(e ast.Expr, info *types.Info) (*ast.BinaryExpr, bool) {
	b, ok := ast.Unparen(e).(*ast.BinaryExpr)
	if !ok || b.Op != token.ADD {
		return nil, false
	}
	t, ok := info.TypeOf(b).Underlying().(*types.Basic)
	return b, ok && t.Info()&types.IsString != 0
}

func splitClaudePath(e ast.Expr, info *types.Info) bool {
	var run strings.Builder
	parts := 0
	matched := func() bool {
		s := run.String()
		return containsClaudeDir(s) || (parts > 1 && strings.Contains(s, "/") && isOwnedSettingsPath(s))
	}
	var visit func(ast.Expr) bool
	visit = func(e ast.Expr) bool {
		if b, ok := stringPlus(e, info); ok {
			return visit(b.X) || visit(b.Y)
		}
		e = ast.Unparen(e)
		v := info.Types[e].Value
		if v != nil && v.Kind() == constant.String {
			s := constant.StringVal(v)
			if s != "" {
				run.WriteString(s)
				parts++
			}
			return false
		}
		found := matched()
		run.Reset()
		parts = 0
		return found
	}
	return visit(e) || matched()
}

// Router frontmatter reads a project-local agent before checking user config.
func projectFrontmatterJoin(file string, call *ast.CallExpr, stack []ast.Node, info *types.Info) bool {
	if file != "router/hook.go" || len(call.Args) != 2 || guardMember(guardIdent(call.Fun), info, "path/filepath") != "Join" || guardString(call.Args[1], info) != ".claude" {
		return false
	}
	for _, node := range stack {
		if fn, ok := node.(*ast.FuncDecl); ok && fn.Name.Name == "frontmatter" && fn.Recv == nil {
			params := fn.Type.Params.List
			if len(params) == 0 || len(params[0].Names) == 0 {
				return false
			}
			param := params[0].Names[0]
			id, ok := ast.Unparen(call.Args[0]).(*ast.Ident)
			return ok && info.Uses[id] == info.Defs[param]
		}
	}
	return false
}

// The saved host record lives under the named project's folder, not the user's
// Claude home. Match the actual call, not every join in pointer.go.
func projectSavedHostJoin(file string, call *ast.CallExpr, stack []ast.Node, info *types.Info) bool {
	if file != "rc/pointer.go" || len(call.Args) != 3 || guardMember(guardIdent(call.Fun), info, "path/filepath") != "Join" {
		return false
	}
	if guardString(call.Args[1], info) != ".claude" || guardString(call.Args[2], info) != "rc-host.json" {
		return false
	}
	for _, node := range stack {
		if fn, ok := node.(*ast.FuncDecl); ok && fn.Name.Name == "SavedHostPath" && fn.Recv == nil {
			params := info.Defs[fn.Name].(*types.Func).Signature().Params()
			id, ok := ast.Unparen(call.Args[0]).(*ast.Ident)
			return ok && params.Len() == 1 && info.Uses[id] == params.At(0)
		}
	}
	return false
}

func claudeJoin(call *ast.CallExpr, values guardValues) bool {
	info := values.info
	claudePart := func(e ast.Expr) bool {
		return values.matches(e, false, func(e ast.Expr, _ func(ast.Expr) bool) bool {
			s := guardString(e, info)
			return s == ".claude" || containsClaudeDir(s)
		})
	}
	id := guardIdent(call.Fun)
	if guardMember(id, info, "strings") == "Join" {
		if !values.matches(call.Args[1], false, func(e ast.Expr, _ func(ast.Expr) bool) bool {
			return guardString(e, info) == "/"
		}) {
			return false
		}
		return values.matches(call.Args[0], false, func(e ast.Expr, _ func(ast.Expr) bool) bool {
			lit, ok := e.(*ast.CompositeLit)
			if !ok || len(lit.Elts) < 2 {
				return false
			}
			return slices.ContainsFunc(lit.Elts, func(e ast.Expr) bool {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					e = kv.Value
				}
				return claudePart(e)
			})
		})
	}
	if guardMember(id, info, "path/filepath") == "Join" || guardMember(id, info, "path") == "Join" {
		return slices.ContainsFunc(call.Args, claudePart)
	}
	if calleeFunc(call, info) == nil {
		return false
	}
	// A method's receiver can be the base path. For a free helper, look
	// for a separate string operand rather than guessing from its name.
	sel, _ := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	selection := info.Selections[sel]
	for i, arg := range call.Args {
		if !claudePart(arg) {
			continue
		}
		if selection != nil && selection.Kind() == types.MethodVal {
			return true
		}
		for j, base := range call.Args {
			if i == j {
				continue
			}
			if typ, ok := info.TypeOf(base).Underlying().(*types.Basic); ok && typ.Info()&types.IsString != 0 {
				return true
			}
		}
	}
	return false
}

func scanClaudeHomeBuild(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	values := collectGuardValues(files, pkg, info)
	return scanGuardNodes(fset, files, "util/paths", func(n ast.Node, stack []ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && claudeJoin(call, values) {
			file := fset.PositionFor(call.Pos(), false).Filename
			return !projectFrontmatterJoin(file, call, stack, info) && !projectSavedHostJoin(file, call, stack, info)
		}

		e, ok := n.(ast.Expr)
		if !ok {
			return false
		}
		// Inspect each concatenation once, at the root of its + chain.
		for i := len(stack) - 1; i >= 0; i-- {
			parent, ok := stack[i].(ast.Expr)
			if !ok {
				break
			}
			if _, paren := parent.(*ast.ParenExpr); paren {
				continue
			}
			if _, plus := stringPlus(parent, info); plus {
				return false
			}
			break
		}
		if _, paren := e.(*ast.ParenExpr); paren {
			return false
		}
		if _, plus := stringPlus(e, info); plus {
			return splitClaudePath(e, info)
		}
		return containsClaudeDir(guardString(e, info))
	})
}

func TestClaudeHomeSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanClaudeHomeBuild)
	assertGuardFixture(t, "other/home.go", `package sample
import "path/filepath"
func path(root string) string { return filepath.Join(root, ".claude", "settings.json") } // bad
var _ = "stores its state in ~/.claude"
`, scanClaudeHomeBuild, 3)
}

var ownedSettingsFiles = []string{
	"settings.json", "settings.local.json", "settings.profile.json", "settings.policy.json", "settings.base.json",
}

func isOwnedSettingsPath(s string) bool {
	if !isPathText(s) {
		return false
	}
	for _, name := range ownedSettingsFiles {
		if strings.Contains("/"+s+"/", "/"+name+"/") {
			return true
		}
	}
	return false
}

func scanSettingsFileNames(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "settingscompose", func(n ast.Node, _ []ast.Node) bool {
		e, ok := n.(ast.Expr)
		if !ok {
			return false
		}
		s := guardString(e, info)
		// Imported constants belong to settingscompose, not the using package.
		if id := guardIdent(e); id != nil {
			if obj := info.Uses[id]; obj != nil && obj.Pkg() != nil && strings.HasSuffix(obj.Pkg().Path(), "/settingscompose") {
				return false
			}
		}
		// Antigravity's upstream CLI file does not belong to settingscompose.
		return isOwnedSettingsPath(s) && !(s == "settings.json" && fset.PositionFor(e.Pos(), false).Filename == "agyadapter/auth.go")
	})
}

func TestSettingsFileNamesSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanSettingsFileNames)
	assertGuardFixture(t, "pkg/settings.go", `package pkg
var p = "settings.local.json"
func concat(dir string) string { return dir + "/settings.json" }
var base = "/cache/settings.base.json"
var profile = "/settings.profile.json"
var policy = "/settings.policy.json"
var description = "settings.json and its env must be objects"
`, scanSettingsFileNames, 2, 3, 4, 5, 6)
	assertGuardFixture(t, "agyadapter/auth.go", "package agyadapter\nvar external = \"settings.json\"\nvar owned = \"settings.local.json\"", scanSettingsFileNames, 3)
	assertGuardFixture(t, "settingscompose/rules.go", `package settingscompose; var p = "settings.json"`, scanSettingsFileNames)
}

const windowMarkerOwner = guardModulePrefix + "util/modelid"

// markerAppended reports whether the reference appends WindowMarker with + or +=
// outside a const declaration.
func markerAppended(e ast.Expr, stack []ast.Node) bool {
	switch parent := stack[len(stack)-1].(type) {
	case *ast.BinaryExpr:
		if parent.Op != token.ADD || parent.Y != e {
			return false
		}
	case *ast.AssignStmt:
		if parent.Tok != token.ADD_ASSIGN || len(parent.Rhs) != 1 || parent.Rhs[0] != e {
			return false
		}
	default:
		return false
	}
	return !slices.ContainsFunc(stack, func(n ast.Node) bool {
		decl, ok := n.(*ast.GenDecl)
		return ok && decl.Tok == token.CONST
	})
}

func scanWindowMarker(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "util/modelid", func(n ast.Node, stack []ast.Node) bool {
		e, ok := n.(ast.Expr)
		if !ok {
			return false
		}
		switch e := e.(type) {
		case *ast.Ident:
			// The selector expression already checks its selected identifier.
			if sel, ok := stack[len(stack)-1].(*ast.SelectorExpr); ok && sel.Sel == e {
				return false
			}
		case *ast.ParenExpr:
			// Check the inner expression, which has the same constant value.
			return false
		}
		if guardMember(guardIdent(e), info, windowMarkerOwner) == "WindowMarker" {
			return !markerAppended(e, stack)
		}
		s := guardString(e, info)
		// This existing validation message reports the marker without interpreting it.
		if s == "model_map must be a JSON object of unique model IDs to model IDs, and no key may carry the [1m] suffix" &&
			fset.PositionFor(e.Pos(), false).Filename == "profile/profile.go" {
			return false
		}
		// A regex matching the marker escapes the brackets and may fold case;
		// strip the escapes so \[1m\], \[1M\] and (?i) forms read as the marker.
		return strings.Contains(strings.ReplaceAll(strings.ToLower(s), `\`, ""), "[1m]")
	})
}

func TestWindowMarkerSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, func(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		findings := scanWindowMarker(fset, files, pkg, info)
		for i := range findings {
			findings[i] += ": append modelid.WindowMarker with runtime concatenation, or use a util/modelid helper to interpret it"
		}
		return findings
	})
	assertGuardFixture(t, "pkg/model.go", `package pkg
var _ = "claude-opus[1m]"
`, scanWindowMarker, 2)
}
func scanNonTestInit(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(_ string, f *ast.File, fset *token.FileSet) {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && fn.Name.Name == "init" {
				findings = append(findings, fset.PositionFor(fn.Pos(), false))
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("non-test init guard scanned zero Go files")
	}
	return findings, nil
}

func TestNoNonTestInit(t *testing.T) {
	t.Parallel()
	findings, err := scanNonTestInit(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: package-level func init() in non-test Go file; wire runtime hooks explicitly instead", pos)
	}

	synthetic := fstest.MapFS{
		"pkg/bad.go": {Data: []byte(`package pkg
func init() {}
`)},
		"pkg/ok_method.go": {Data: []byte(`package pkg
type S struct{}
func (S) init() {}
`)},
		"pkg/ok_test.go": {Data: []byte(`package pkg
func init() {}
`)},
	}
	got, err := scanNonTestInit(synthetic)
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	if len(got) != 1 || got[0].Filename != "pkg/bad.go" {
		t.Fatalf("self-test findings = %v, want [pkg/bad.go]", got)
	}
}

// cliStringLiteral deliberately checks literal spellings in dispatch positions,
// not arbitrary strings (e.g. the _ccmorph completion filename).
func cliStringLiteral(expr ast.Expr) (string, bool) {
	lit, ok := ast.Unparen(expr).(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

var cliInternalVerbShape = regexp.MustCompile(`^_[a-z][a-z0-9_]*$`)

func shippedCliInternalVerb(file, fn, verb string) bool {
	switch verb {
	case "_backend_env", "_models", "_menu", "_ui", "_secure", "_route_env", "_route_stop", "_env":
		return true
	case "_slash_prompt":
		// The plugin's UserPromptSubmit hook.
		return file == "verbs.go" && fn == "verb"
	case "_plugin_dirs":
		// Remote Control launchers request the session's plugin path.
		return file == "verbs.go" && fn == "auxiliaryVerb"
	default:
		return false
	}
}

func cliStubIsInert(fn *ast.FuncDecl) bool {
	if fn.Body == nil || len(fn.Body.List) != 1 {
		return false
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 2 {
		return false
	}
	code, _ := ast.Unparen(ret.Results[0]).(*ast.BasicLit)
	handled, _ := ast.Unparen(ret.Results[1]).(*ast.Ident)
	return code != nil && code.Kind == token.INT && code.Value == "0" && handled != nil && handled.Name == "false"
}

// The production command metadata in main.go owns the public and retired
// vocabulary. Read it rather than keeping a second list of public commands.
func cliPublicVerbs(file *ast.File) map[string]bool {
	verbs := map[string]bool{"": true, "-h": true, "--help": true, "-v": true, "-V": true, "--version": true}
	for _, decl := range file.Decls {
		d, ok := decl.(*ast.GenDecl)
		if !ok || d.Tok != token.VAR {
			continue
		}
		for _, spec := range d.Specs {
			v := spec.(*ast.ValueSpec)
			if len(v.Names) != 1 || len(v.Values) != 1 {
				continue
			}
			switch v.Names[0].Name {
			case "verbArity", "unboundedVerbs", "retiredVerbs":
			default:
				continue
			}
			lit, ok := v.Values[0].(*ast.CompositeLit)
			if !ok {
				continue
			}
			for _, e := range lit.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					e = kv.Key
				}
				if s, ok := cliStringLiteral(e); ok {
					verbs[s] = true
				}
			}
		}
	}
	return verbs
}

// scanCliTestOnly checks shipped CLI source, never the harness-tagged build.
func scanCliTestOnly(tree fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(tree, "cli")
	if err != nil {
		return nil, err
	}
	platforms := append(slices.Clone(typedBuildPlatforms), runtime.GOOS+"/"+runtime.GOARCH)
	ctx := build.Default
	ctx.BuildTags = nil
	ctx.OpenFile = func(name string) (io.ReadCloser, error) { return tree.Open(filepath.ToSlash(name)) }
	var findings []string
	var scanned int
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		var shipped bool
		for _, platform := range platforms {
			ctx.GOOS, ctx.GOARCH, _ = strings.Cut(platform, "/")
			match, err := ctx.MatchFile("cli", name)
			if err != nil {
				return nil, err
			}
			if match {
				shipped = true
				break
			}
		}
		file := "cli/" + name
		stub := map[string]string{"stages_prod.go": "dispatchLaunchStage", "main_envkeys_prod.go": "dispatchEnvKeys"}[name]
		if !shipped {
			if stub != "" {
				findings = append(findings, file+": missing from default build")
			}
			continue
		}
		scanned++
		src, err := fs.ReadFile(tree, file)
		if err != nil {
			return nil, err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, file, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		public := cliPublicVerbs(f)
		var foundStub bool
		report := func(pos token.Pos, problem string) {
			findings = append(findings, fset.PositionFor(pos, false).String()+": "+problem)
		}
		for _, d := range f.Decls {
			var fn string
			if decl, ok := d.(*ast.FuncDecl); ok {
				fn = decl.Name.Name
				foundStub = foundStub || fn == stub
				if (fn == "dispatchLaunchStage" || fn == "dispatchEnvKeys") && !cliStubIsInert(decl) {
					report(decl.Pos(), fn+" must only return 0, false")
				}
			}
			checkVerb := func(e ast.Expr, inMainSwitch bool) {
				verb, literal := cliStringLiteral(e)
				if literal && cliInternalVerbShape.MatchString(verb) {
					if !shippedCliInternalVerb(name, fn, verb) {
						report(e.Pos(), "unlisted internal verb "+strconv.Quote(verb))
					}
					return
				}
				if !inMainSwitch || literal && fn == "dispatch" && public[verb] {
					return
				}
				if id, ok := ast.Unparen(e).(*ast.Ident); ok && id.Name == "retiredVerb" && fn == "dispatch" {
					return
				}
				report(e.Pos(), "unlisted dispatch case")
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.Ident:
					if n.Name == "stages" {
						report(n.Pos(), "stages belongs to the harness")
					}
				case *ast.CaseClause:
					for _, e := range n.List {
						checkVerb(e, name == "main.go" && (fn == "dispatch" || fn == "dispatchInternal"))
					}
				case *ast.BinaryExpr:
					if n.Op == token.EQL || n.Op == token.NEQ {
						checkVerb(n.X, false)
						checkVerb(n.Y, false)
					}
				case *ast.CompositeLit:
					if mt, ok := n.Type.(*ast.MapType); ok {
						if key, ok := ast.Unparen(mt.Key).(*ast.Ident); ok && key.Name == "string" {
							for _, e := range n.Elts {
								if pair, ok := e.(*ast.KeyValueExpr); ok {
									checkVerb(pair.Key, false)
								}
							}
						}
					}
				}
				return true
			})
		}
		if stub != "" && !foundStub {
			report(f.Package, "missing production stub "+stub)
		}
	}
	if scanned == 0 {
		return nil, fmt.Errorf("cli test-only guard scanned zero default-build Go files")
	}
	return findings, nil
}

// The direct CLI entrypoint bypasses main.go's arity and dispatch tables.
func directCliVerbAllowed(fn *ast.FuncDecl, verb string) bool {
	switch fn.Name.Name {
	case "Verb":
		return verb == "main"
	case "verb":
		return directCliMethodVerbAllowed(fn.Recv, verb)
	case "auxiliaryVerb":
		return slices.Contains([]string{"get", "set", "_menu", "config", "add", "login", "models", "_models", "quota", "_plugin_dirs", "router"}, verb)
	}
	return false
}

func directCliMethodVerbAllowed(recv *ast.FieldList, verb string) bool {
	if recv == nil || len(recv.List) != 1 {
		return false
	}
	typ := ast.Unparen(recv.List[0].Type)
	if ptr, ok := typ.(*ast.StarExpr); ok {
		typ = ptr.X
	}
	switch {
	case dispatchIdent(typ, "launchController"):
		return slices.Contains([]string{"hop", "reload", "_slash_prompt"}, verb)
	case dispatchIdent(typ, "verbCLI"):
		return slices.Contains([]string{"list", "use", "inspect", "rm", "mv", "_ui", "profile", "sessions", "serve"}, verb)
	}
	return false
}

func dispatchArg(expr ast.Expr, name, slot string) bool {
	index, ok := ast.Unparen(expr).(*ast.IndexExpr)
	if !ok {
		return false
	}
	lit, _ := ast.Unparen(index.Index).(*ast.BasicLit)
	return dispatchIdent(index.X, name) && lit != nil && lit.Kind == token.INT && lit.Value == slot
}

func dispatchIdent(expr ast.Expr, name string) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && id.Name == name
}

// Inspect both operands without depending on the spelling of the value being compared.
func scanDispatchComparisons(n *ast.BinaryExpr, check func(ast.Expr, string)) {
	if n.Op != token.EQL && n.Op != token.NEQ {
		return
	}
	for _, e := range [...]ast.Expr{n.X, n.Y} {
		if word, ok := cliStringLiteral(e); ok {
			check(e, word)
		}
	}
}

func scanDirectCliVerbs(file *ast.File, report func(token.Pos, string)) {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !slices.Contains([]string{"Verb", "verb", "auxiliaryVerb"}, fn.Name.Name) {
			continue
		}
		scanDirectCliVerbBody(fn, report)
	}
}

func scanDirectCliVerbBody(fn *ast.FuncDecl, report func(token.Pos, string)) {
	unlisted := func(e ast.Expr, word string) {
		report(e.Pos(), "unlisted direct CLI verb "+strconv.Quote(word))
	}
	for node := range ast.Preorder(fn.Body) {
		switch n := node.(type) {
		case *ast.CaseClause:
			for _, e := range n.List {
				if word, ok := cliStringLiteral(e); !ok || !directCliVerbAllowed(fn, word) {
					unlisted(e, word)
				}
			}
		case *ast.BinaryExpr:
			scanDispatchComparisons(n, func(e ast.Expr, word string) {
				if word != "" && !directCliComparisonAllowed(fn, word) {
					unlisted(e, word)
				}
			})
		}
	}
}

func directCliComparisonAllowed(fn *ast.FuncDecl, word string) bool {
	// Verb validates the operands to its nested main add command.
	return directCliVerbAllowed(fn, word) || fn.Name.Name == "Verb" && (word == "add" || word == "--")
}

var productionCoreCommands = []string{
	"translator", "adapter", "daemon", "rc", "rc-hosts", "edge-proxy", "tether", "settings-compose",
	"launch", "ccmorph", "cli", "install", "util", "usage-row", "usage-compact", "shim", "quota", "usage-export",
}

func scanCoreCommandKeys(value ast.Expr, report func(token.Pos, string)) {
	literal, ok := ast.Unparen(value).(*ast.CompositeLit)
	if !ok {
		report(value.Pos(), "commands must declare its production keys in a map literal")
		return
	}
	for _, entry := range literal.Elts {
		pair, ok := entry.(*ast.KeyValueExpr)
		if !ok {
			report(entry.Pos(), "missing production core command key")
			continue
		}
		if command, ok := cliStringLiteral(pair.Key); !ok || !slices.Contains(productionCoreCommands, command) {
			report(pair.Key.Pos(), "unlisted core command "+strconv.Quote(command))
		}
	}
}

func scanCoreCommands(file *ast.File, report func(token.Pos, string)) {
	scanCoreCommandMap(file, report)
	var main, dispatch *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil {
			continue
		}
		switch fn.Name.Name {
		case "main":
			main = fn
		case "dispatchMain":
			dispatch = fn
		}
	}
	if dispatch == nil {
		report(file.Package, "missing production dispatchMain")
	} else {
		scanCoreDispatchMain(dispatch.Body, report)
	}
	if main == nil {
		report(file.Package, "missing production main")
	} else if !coreMainDelegates(main.Body) {
		report(main.Pos(), "main must only exit with the result of dispatchMain")
	}
}

func dispatchMember(expr ast.Expr, pkg, name string) bool {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	return ok && dispatchIdent(sel.X, pkg) && sel.Sel.Name == name
}

func coreMainDelegates(body *ast.BlockStmt) bool {
	if len(body.List) != 1 {
		return false
	}
	stmt, ok := body.List[0].(*ast.ExprStmt)
	if !ok {
		return false
	}
	exit, ok := ast.Unparen(stmt.X).(*ast.CallExpr)
	if !ok || !dispatchMember(exit.Fun, "os", "Exit") || len(exit.Args) != 1 || exit.Ellipsis.IsValid() {
		return false
	}
	dispatch, ok := ast.Unparen(exit.Args[0]).(*ast.CallExpr)
	return ok && dispatchIdent(dispatch.Fun, "dispatchMain") && coreMainDispatchArgs(dispatch)
}

func coreMainDispatchArgs(call *ast.CallExpr) bool {
	args := call.Args
	if call.Ellipsis.IsValid() || len(args) == 0 || !dispatchMember(args[0], "os", "Args") {
		return false
	}
	// Production also passes its dispatch dependencies explicitly.
	return len(args) == 1 || len(args) == 5 &&
		dispatchMember(args[1], "os", "Stdout") && dispatchMember(args[2], "os", "Stderr") &&
		dispatchIdent(args[3], "commands") && dispatchMember(args[4], "cli", "Entry")
}

func coreProgramBase(expr ast.Expr) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	return ok && dispatchMember(call.Fun, "filepath", "Base") && len(call.Args) == 1 &&
		!call.Ellipsis.IsValid() && dispatchArg(call.Args[0], "argv", "0")
}

func scanCoreDispatchMain(body *ast.BlockStmt, report func(token.Pos, string)) {
	programs := []string{"ccmorph", "ccmorph-rc", "ccmorph-rc-hosts"}
	commands := append([]string{"--version", "-v", "-V", "version"}, productionCoreCommands...)
	for node := range ast.Preorder(body) {
		switch n := node.(type) {
		case *ast.SwitchStmt:
			if coreProgramBase(n.Tag) || dispatchArg(n.Tag, "argv", "0") {
				scanCoreDispatchCases(n, programs, report)
			} else {
				scanCoreDispatchCases(n, commands, report)
			}
		case *ast.BinaryExpr:
			scanDispatchComparisons(n, func(e ast.Expr, word string) {
				if !slices.Contains(programs, word) && !slices.Contains(commands, word) {
					report(e.Pos(), "unlisted dispatchMain command "+strconv.Quote(word))
				}
			})
		}
	}
}

func scanCoreDispatchCases(stmt *ast.SwitchStmt, allowed []string, report func(token.Pos, string)) {
	for _, clause := range stmt.Body.List {
		for _, expr := range clause.(*ast.CaseClause).List {
			checkCoreDispatchLiteral(expr, allowed, report)
		}
	}
}

func checkCoreDispatchLiteral(expr ast.Expr, allowed []string, report func(token.Pos, string)) {
	if command, ok := cliStringLiteral(expr); !ok || !slices.Contains(allowed, command) {
		report(expr.Pos(), "unlisted dispatchMain command "+strconv.Quote(command))
	}
}

func scanCoreCommandMap(file *ast.File, report func(token.Pos, string)) {
	for _, decl := range file.Decls {
		d, ok := decl.(*ast.GenDecl)
		if !ok || d.Tok != token.VAR {
			continue
		}
		for _, spec := range d.Specs {
			v := spec.(*ast.ValueSpec)
			for i, name := range v.Names {
				if name.Name == "commands" {
					if len(v.Values) != len(v.Names) {
						report(name.Pos(), "commands must declare its production map literal")
						return
					}
					scanCoreCommandKeys(v.Values[i], report)
					return
				}
			}
		}
	}
	report(file.Package, "missing production commands map")
}

func scanProductionDispatch(tree fs.FS, path string, scan func(*ast.File, func(token.Pos, string))) ([]string, error) {
	ctx := build.Default
	ctx.BuildTags = nil
	ctx.OpenFile = func(name string) (io.ReadCloser, error) { return tree.Open(filepath.ToSlash(name)) }
	platforms := append(slices.Clone(typedBuildPlatforms), runtime.GOOS+"/"+runtime.GOARCH)
	for _, platform := range platforms {
		ctx.GOOS, ctx.GOARCH, _ = strings.Cut(platform, "/")
		ships, err := ctx.MatchFile(filepath.Dir(path), filepath.Base(path))
		if err != nil {
			return nil, err
		}
		if ships {
			return scanDispatchFile(tree, path, scan)
		}
	}
	return nil, fmt.Errorf("%s: missing production dispatch file from default build", path)
}

func scanDispatchFile(tree fs.FS, path string, scan func(*ast.File, func(token.Pos, string))) ([]string, error) {
	src, err := fs.ReadFile(tree, path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var findings []string
	scan(file, func(pos token.Pos, problem string) {
		findings = append(findings, fset.PositionFor(pos, false).String()+": "+problem)
	})
	return findings, nil
}

func TestNoTestOnly(t *testing.T) {
	t.Parallel()
	findings, err := scanCliTestOnly(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		t.Errorf("%s: keep test dispatch behind the ccmorph_test_harness tag", finding)
	}

	root := os.DirFS(repoRoot(t))
	for file, scan := range map[string]func(*ast.File, func(token.Pos, string)){
		"cli/verbs.go": scanDirectCliVerbs, "cmd/ccmorph-core/main.go": scanCoreCommands,
	} {
		findings, err := scanProductionDispatch(root, file, scan)
		if err != nil {
			t.Fatal(err)
		}
		for _, finding := range findings {
			t.Error(finding)
		}
	}
}

func TestProductionDispatchCanaries(t *testing.T) {
	for _, c := range []struct {
		file, src string
		scan      func(*ast.File, func(token.Pos, string))
		want      int
	}{
		{"cli/verbs.go", `func auxiliaryVerb(v string) { switch v { case "get", "dump-env-for-tests": } }`, scanDirectCliVerbs, 1},
		{"cmd/ccmorph-core/main.go", `var commands = map[string]int{"cli": 0, "test-only": 0}
func dispatchMain(argv []string) int { switch argv[0] { case "test-only": }; return 0 }
func main() { if len(os.Args)>0 { return }; os.Exit(dispatchMain(os.Args)) }`, scanCoreCommands, 3},
	} {
		t.Run(c.file, func(t *testing.T) {
			tree := fstest.MapFS{c.file: {Data: []byte("package sample\n" + c.src)}}
			if got, err := scanProductionDispatch(tree, c.file, c.scan); err != nil || len(got) != c.want {
				t.Fatalf("findings = %v, err = %v; want %d findings", got, err, c.want)
			}
		})
	}
}

func hookValuePresent(e ast.Expr, info *types.Info) bool {
	if e == nil {
		return false
	}
	e = ast.Unparen(e)
	if info.Types[e].IsNil() {
		return false
	}
	if call, ok := e.(*ast.CallExpr); ok && info.Types[call.Fun].IsType() {
		return hookValuePresent(call.Args[0], info)
	}
	lit, ok := e.(*ast.FuncLit)
	if !ok {
		return true // A parameter, function result, or other dynamic value may supply the hook.
	}
	for _, stmt := range lit.Body.List {
		switch stmt := stmt.(type) {
		case *ast.EmptyStmt:
		case *ast.ReturnStmt:
			for _, result := range stmt.Results {
				if !zeroHookResult(result, info) {
					return true
				}
			}
		default:
			return true
		}
	}
	return false
}

func zeroHookResult(e ast.Expr, info *types.Info) bool {
	e = ast.Unparen(e)
	tv := info.Types[e]
	if tv.IsNil() {
		return true
	}
	if call, ok := e.(*ast.CallExpr); ok && info.Types[call.Fun].IsType() && tv.Value == nil {
		return zeroHookResult(call.Args[0], info)
	}
	if tv.Value == nil {
		return false
	}
	switch tv.Value.Kind() {
	case constant.Bool:
		return !constant.BoolVal(tv.Value)
	case constant.String:
		return constant.StringVal(tv.Value) == ""
	case constant.Int, constant.Float, constant.Complex:
		return constant.Compare(tv.Value, token.EQL, constant.MakeInt64(0))
	}
	return false
}

type productionHooks struct {
	populated map[*types.Var]bool
	read      map[*types.Var]bool
	copies    map[*types.Var][]*types.Var
	declared  map[*types.Var]bool
}

func functionVar(obj types.Object) *types.Var {
	if v, ok := obj.(*types.Var); ok && v != nil {
		if _, ok := v.Type().Underlying().(*types.Signature); ok {
			return v.Origin()
		}
	}
	return nil
}

func hookMap(v *types.Var) bool {
	if v == nil {
		return false
	}
	m, ok := v.Type().Underlying().(*types.Map)
	if !ok {
		return false
	}
	_, ok = m.Elem().Underlying().(*types.Signature)
	return ok
}

func hookStorage(e ast.Expr, info *types.Info) *types.Var {
	if idx, ok := ast.Unparen(e).(*ast.IndexExpr); ok {
		v := guardVar(idx.X, info)
		if hookMap(v) {
			return v
		}
		return nil
	}
	v := guardVar(e, info)
	if functionVar(v) != nil || hookMap(v) {
		return v
	}
	return nil
}

func (h productionHooks) record(v *types.Var, value ast.Expr, info *types.Info) {
	if v == nil || value == nil {
		return
	}
	value = ast.Unparen(value)
	if call, ok := value.(*ast.CallExpr); ok {
		if info.Types[call.Fun].IsType() {
			h.record(v, call.Args[0], info)
			return
		}
		if info.Uses[guardIdent(call.Fun)] == types.Universe.Lookup("make") {
			return // allocating an empty map does not install a hook
		}
	}
	if src := hookStorage(value, info); src != nil {
		h.copies[src] = append(h.copies[src], v)
		return
	}
	if lit, ok := value.(*ast.CompositeLit); ok {
		if _, ok := info.TypeOf(lit).Underlying().(*types.Map); ok {
			for _, entry := range lit.Elts {
				h.record(v, entry.(*ast.KeyValueExpr).Value, info)
			}
			return
		}
	}
	if hookValuePresent(value, info) {
		h.populated[v] = true
	}
}

func (h productionHooks) inspect(f *ast.File, info *types.Info) {
	writeOnly := map[ast.Expr]bool{}
	record := func(lhs ast.Expr, values []ast.Expr, i int) {
		v := hookStorage(lhs, info)
		if v == nil {
			return
		}
		if id, ok := lhs.(*ast.Ident); ok && info.Defs[id] != nil {
			h.declared[v] = true
		}
		if len(values) > 0 {
			// Multi-result assignments have an opaque source.
			h.record(v, values[min(i, len(values)-1)], info)
		}
	}
	for n := range ast.Preorder(f) {
		switch n := n.(type) {
		case *ast.ValueSpec:
			for i, id := range n.Names {
				record(id, n.Values, i)
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				writeOnly[ast.Unparen(lhs)] = true
				record(lhs, n.Rhs, i)
			}
		case *ast.RangeStmt:
			for _, lhs := range []ast.Expr{n.Key, n.Value} {
				if v := hookStorage(lhs, info); v != nil {
					writeOnly[ast.Unparen(lhs)] = true
					h.populated[v] = true
				}
			}
		case *ast.CompositeLit:
			visitStructLiteral(n, info, func(field *types.Var, value ast.Expr) {
				h.record(functionVar(field), value, info)
			})
		case *ast.SelectorExpr:
			if sel := info.Selections[n]; sel != nil && sel.Kind() == types.FieldVal && !writeOnly[n] {
				if v := functionVar(sel.Obj()); v != nil {
					h.read[v] = true
				}
			}
		}
	}
}

func (h productionHooks) resolveCopies() {
	// Parameters (and externally wired package state) may provide a hook.
	// Copies of storage declared in this build need a real source; cycles
	// alone have no source and never enter the queue.
	for src := range h.copies {
		if !src.IsField() && !h.declared[src] {
			h.populated[src] = true
		}
	}
	queue := make([]*types.Var, 0, len(h.populated))
	for src := range h.populated {
		queue = append(queue, src)
	}
	for i := 0; i < len(queue); i++ {
		for _, dst := range h.copies[queue[i]] {
			if !h.populated[dst] {
				h.populated[dst] = true
				queue = append(queue, dst)
			}
		}
	}
}

func scanProductionHooks(pkgs []typedBuildPkg) []string {
	hooks := productionHooks{
		populated: map[*types.Var]bool{}, read: map[*types.Var]bool{},
		copies: map[*types.Var][]*types.Var{}, declared: map[*types.Var]bool{},
	}
	for _, p := range pkgs {
		for _, f := range p.files {
			hooks.inspect(f, p.info)
		}
	}
	hooks.resolveCopies()
	var findings []string
	for _, p := range pkgs {
		for id, obj := range p.info.Defs {
			if v, ok := obj.(*types.Var); ok && v.Parent() == p.pkg.Scope() && hookMap(v) {
				if v.Exported() || !hooks.populated[v] {
					findings = append(findings, p.fset.PositionFor(id.Pos(), false).String())
				}
				continue
			}
			v := functionVar(obj)
			if v == nil || v != obj || hooks.populated[v] {
				continue
			}
			if v.Parent() == p.pkg.Scope() || (v.IsField() && hooks.read[v]) {
				findings = append(findings, p.fset.PositionFor(id.Pos(), false).String())
			}
		}
	}
	slices.Sort(findings)
	return findings
}

func scanEmptyProductionHookVars(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	return scanProductionHooks([]typedBuildPkg{{fset: fset, files: files, pkg: pkg, info: info}})
}

func TestNoEmptyProductionHookVars(t *testing.T) {
	t.Parallel()
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range builds {
		for _, finding := range scanProductionHooks(b.pkgs) {
			t.Errorf("%s: %s: function hook has no non-empty production implementation", b.label(), finding)
		}
	}
}

func TestNoEmptyProductionHookVarsFixture(t *testing.T) {
	assertGuardFixture(t, "other/hooks.go", `package sample
var vacant func() // bad
var real = func(x int) int {return x+1}
`, scanEmptyProductionHookVars, 2)
}

type archLintSpec struct {
	components map[string][]string
	deps       map[string][]string
}

func parseArchLintSpec(src string) (archLintSpec, error) {
	spec := archLintSpec{
		components: map[string][]string{},
		deps:       map[string][]string{},
	}
	section, cur := "", ""
	for _, raw := range strings.Split(src, "\n") {
		line := strings.TrimRight(raw, " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			switch {
			case strings.HasPrefix(line, "components:"):
				section, cur = "components", ""
			case strings.HasPrefix(line, "deps:"):
				section, cur = "deps", ""
			default:
				section, cur = "", ""
			}
			continue
		}
		if section == "components" {
			switch {
			case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") && strings.HasSuffix(trimmed, ":"):
				cur = strings.TrimSuffix(trimmed, ":")
				if _, ok := spec.components[cur]; !ok {
					spec.components[cur] = nil
				}
			case strings.HasPrefix(line, "    ") && strings.HasPrefix(trimmed, "in:"):
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "in:"))
				if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
					for _, part := range strings.Split(val[1:len(val)-1], ",") {
						if p := strings.TrimSpace(part); p != "" {
							spec.components[cur] = append(spec.components[cur], p)
						}
					}
				} else if val != "" {
					spec.components[cur] = append(spec.components[cur], val)
				}
			case strings.HasPrefix(line, "      - "):
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
				if val != "" {
					spec.components[cur] = append(spec.components[cur], val)
				}
			}
			continue
		}
		if section == "deps" {
			switch {
			case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") && strings.HasSuffix(trimmed, ":"):
				cur = strings.TrimSuffix(trimmed, ":")
			case strings.HasPrefix(line, "    ") && strings.HasPrefix(trimmed, "mayDependOn:"):
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "mayDependOn:"))
				if !strings.HasPrefix(val, "[") || !strings.HasSuffix(val, "]") {
					return spec, fmt.Errorf("deps.%s.mayDependOn is not a flow list: %q", cur, val)
				}
				inner := strings.TrimSpace(val[1 : len(val)-1])
				if inner == "" {
					spec.deps[cur] = []string{}
					continue
				}
				for _, part := range strings.Split(inner, ",") {
					if p := strings.TrimSpace(part); p != "" {
						spec.deps[cur] = append(spec.deps[cur], p)
					}
				}
			}
		}
	}
	return spec, nil
}

// checkArchLintPolicy accepts the repository's block mappings and simple lists.
// Reject unrecognized syntax rather than skipping lines that the linter might read.
func checkArchLintPolicy(src string) []string {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	if strings.ContainsAny(src, "\r\u0085\u2028\u2029") {
		return []string{"unexpected YAML line break"}
	}
	exact := map[string]string{
		"version": "3", "workdir": ".",
		"allow": "", "allow.depOnAnyVendor": "false",
		"exclude": "", "excludeFiles": "",
		"vendors": "", "vendors.httpproxy": "",
		"vendors.httpproxy.in": "golang.org/x/net/http/httpproxy",
		"components":           "", "deps": "", "deps.netroute": "",
		// The pinned go-arch-lint v3 schema spells its vendor grant canUse.
		"deps.netroute.canUse": "[httpproxy]",
	}
	keyPattern := regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]*$`)
	componentPath := regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_./*-]*$`)
	componentPaths := regexp.MustCompile(`^\[[a-zA-Z0-9_][a-zA-Z0-9_./*-]*(, *[a-zA-Z0-9_][a-zA-Z0-9_./*-]*)*\]$`)
	dependencyList := regexp.MustCompile(`^\[([a-zA-Z][a-zA-Z0-9-]*(, *[a-zA-Z][a-zA-Z0-9-]*)*)?\]$`)
	seen := map[string]string{}
	lists := map[string][]string{}
	var parents []string
	var issues []string
	for i, raw := range strings.Split(src, "\n") {
		line := strings.TrimRight(raw, " \t\r")
		text := strings.TrimLeft(line, " ")
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		indent := len(line) - len(text)
		depth := indent / 2
		if indent%2 != 0 || depth > len(parents) {
			return []string{fmt.Sprintf("line %d: unexpected indentation", i+1)}
		}
		parents = parents[:depth]
		parent := strings.Join(parents, ".")
		if depth > 0 && seen[parent] != "" {
			return []string{fmt.Sprintf("line %d: unexpected content under %s", i+1, parent)}
		}
		if item, ok := strings.CutPrefix(text, "- "); ok {
			if parent != "exclude" && parent != "excludeFiles" &&
				!(depth == 3 && parents[0] == "components" && parents[2] == "in" && componentPath.MatchString(item)) {
				return []string{fmt.Sprintf("line %d: unexpected list entry under %s", i+1, parent)}
			}
			lists[parent] = append(lists[parent], item)
			continue
		}
		key, tail, ok := strings.Cut(text, ":")
		if !ok || !keyPattern.MatchString(key) || (tail != "" && !strings.HasPrefix(tail, " ")) {
			return []string{fmt.Sprintf("line %d: expected a plain mapping key", i+1)}
		}
		value := strings.TrimSpace(tail)
		parents = append(parents, key)
		field := strings.Join(parents, ".")
		if _, duplicate := seen[field]; duplicate {
			return []string{"duplicate key " + field}
		}
		seen[field] = value
		switch want, locked := exact[field]; {
		case locked:
			if value != want {
				issues = append(issues, fmt.Sprintf("%s = %q, want %q", field, value, want))
			}
		case depth == 1 && (parent == "components" || parent == "deps") && value == "":
		case depth == 2 && parents[0] == "components" && key == "in" &&
			(value == "" || componentPath.MatchString(value) || componentPaths.MatchString(value)):
		case depth == 2 && parents[0] == "deps" && key == "mayDependOn" && dependencyList.MatchString(value):
		default:
			issues = append(issues, "unexpected key or value at "+field)
		}
	}
	for field := range exact {
		if _, ok := seen[field]; !ok {
			issues = append(issues, "missing key "+field)
		}
	}
	for field, want := range map[string][]string{"exclude": {".claude"}, "excludeFiles": {`'^.*_test\.go$'`}} {
		if !slices.Equal(lists[field], want) {
			issues = append(issues, fmt.Sprintf("%s = %q, want %q", field, lists[field], want))
		}
	}
	slices.Sort(issues)
	return issues
}

func TestArchLintPolicyIsLocked(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".go-arch-lint.yml"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if issues := checkArchLintPolicy(src); len(issues) != 0 {
		t.Errorf(".go-arch-lint.yml policy violations: %v", issues)
	}
	mutated := strings.Replace(src, "depOnAnyVendor: false", "depOnAnyVendor: true", 1)
	if issues := checkArchLintPolicy(mutated); len(issues) == 0 {
		t.Error("accepted widened vendor access")
	}
}
func matchArchComponent(pkgDir string, components map[string][]string) (string, bool) {
	for comp, patterns := range components {
		for _, pat := range patterns {
			if prefix, ok := strings.CutSuffix(pat, "/**"); ok {
				if pkgDir == prefix || strings.HasPrefix(pkgDir, prefix+"/") {
					return comp, true
				}
			} else if pkgDir == pat {
				return comp, true
			}
		}
	}
	return "", false
}

// scanUnusedArchLintGrants checks that every mayDependOn grant in
// .go-arch-lint.yml is backed by at least one real non-test Go import in tree.
func scanUnusedArchLintGrants(tree fs.FS, modulePrefix, archLintSrc string) ([]string, error) {
	spec, err := parseArchLintSpec(archLintSrc)
	if err != nil {
		return nil, err
	}
	used := map[string]map[string]bool{}
	fset := token.NewFileSet()
	files := 0
	err = fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p != "." && strings.HasPrefix(d.Name(), ".") {
			return fs.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(tree, p)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, p, src, parser.ImportsOnly)
		if err != nil {
			return err
		}
		files++
		srcDir := path.Dir(p)
		srcComp, ok := matchArchComponent(srcDir, spec.components)
		if !ok {
			return fmt.Errorf("%s: package %q is not covered by any .go-arch-lint.yml component", p, srcDir)
		}
		for _, imp := range f.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil || !strings.HasPrefix(impPath, modulePrefix) {
				continue
			}
			dstDir := strings.TrimPrefix(impPath, modulePrefix)
			dstComp, ok := matchArchComponent(dstDir, spec.components)
			if !ok {
				return fmt.Errorf("%s: imported package %q is not covered by any .go-arch-lint.yml component", p, dstDir)
			}
			if used[srcComp] == nil {
				used[srcComp] = map[string]bool{}
			}
			used[srcComp][dstComp] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("arch-lint minimality guard scanned zero Go files")
	}

	var unused []string
	compNames := make([]string, 0, len(spec.deps))
	for comp := range spec.deps {
		compNames = append(compNames, comp)
	}
	slices.Sort(compNames)
	for _, comp := range compNames {
		for _, dep := range spec.deps[comp] {
			if !used[comp][dep] {
				unused = append(unused, fmt.Sprintf("%s -> %s", comp, dep))
			}
		}
	}
	return unused, nil
}

func TestArchLintGrantsAreMinimal(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, ".go-arch-lint.yml"))
	if err != nil {
		t.Fatal(err)
	}
	unused, err := scanUnusedArchLintGrants(os.DirFS(root), "github.com/akleizor/ccmorph/", string(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range unused {
		t.Errorf("unused .go-arch-lint.yml grant %s; remove it to keep dependency rules minimal", edge)
	}
}

type typedGuardScan func(*token.FileSet, []*ast.File, *types.Package, *types.Info) []string

type typedBuildPkg struct {
	fset  *token.FileSet
	files []*ast.File
	pkg   *types.Package
	info  *types.Info
}

const testHarnessBuildTag = "ccmorph_test_harness"

type typedBuild struct {
	targetOS, arch string
	tags           []string
	pkgs           []typedBuildPkg
}

func (b typedBuild) label() string {
	label := b.targetOS + "/" + b.arch
	if len(b.tags) > 0 {
		label += " -tags=" + strings.Join(b.tags, ",")
	}
	return label
}

var (
	typedBuildPlatforms = []string{"darwin/arm64", "darwin/amd64", "linux/arm64", "linux/amd64", "freebsd/arm64"}
	typedBuildsOnce     sync.Once
	typedBuildsData     []typedBuild
	typedBuildsErr      error
)

func parseMakefilePlatforms(src string) ([]string, error) {
	for line := range strings.Lines(src) {
		line, _, _ = strings.Cut(line, "#")
		name, value, ok := strings.Cut(line, ":=")
		if ok && strings.TrimSpace(name) == "PLATFORMS" {
			platforms := strings.Fields(value)
			if len(platforms) == 0 {
				return nil, fmt.Errorf("Makefile: PLATFORMS is empty")
			}
			return platforms, nil
		}
	}
	return nil, fmt.Errorf("Makefile: missing PLATFORMS := assignment")
}

func TestTypedBuildMatrixCoversReleasePlatforms(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	platforms, err := parseMakefilePlatforms(string(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, platform := range platforms {
		if !slices.Contains(typedBuildPlatforms, platform) {
			t.Errorf("Makefile release platform %q is missing from typedBuildPlatforms", platform)
		}
	}
}

func TestTypedBuildMatrixRejectsMissingPlatforms(t *testing.T) {
	for _, tc := range []struct{ name, src string }{
		{"missing assignment", "# PLATFORMS := darwin/arm64\n"},
		{"empty assignment", "PLATFORMS := # no platforms\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := parseMakefilePlatforms(tc.src); err == nil {
				t.Fatalf("parseMakefilePlatforms(%q) = %v, want an error", tc.src, got)
			}
		})
	}
}

func loadTypedBuilds(root string) ([]typedBuild, error) {
	typedBuildsOnce.Do(func() {
		platforms := typedBuildPlatforms
		host := runtime.GOOS + "/" + runtime.GOARCH
		if !slices.Contains(platforms, host) {
			platforms = append(slices.Clone(platforms), host)
		}
		var builds []typedBuild
		for _, platform := range platforms {
			targetOS, arch, _ := strings.Cut(platform, "/")
			builds = append(builds, typedBuild{targetOS: targetOS, arch: arch})
		}
		builds = append(builds, typedBuild{targetOS: runtime.GOOS, arch: runtime.GOARCH, tags: []string{testHarnessBuildTag}})
		for i := range builds {
			if err := loadTypedBuild(root, &builds[i]); err != nil {
				typedBuildsErr = fmt.Errorf("typed guard build %s: %w", builds[i].label(), err)
				return
			}
		}
		typedBuildsData = builds
	})
	return typedBuildsData, typedBuildsErr
}

func TestTypedBuildMatrixWalksHarnessFiles(t *testing.T) {
	t.Parallel()
	want := map[string]bool{"cli/stages.go": false, "cli/main_envkeys_test_harness.go": false}
	walkTypedPackages(t, func(fset *token.FileSet, files []*ast.File, _ *types.Package, _ *types.Info) []string {
		for _, f := range files {
			name := fset.PositionFor(f.Package, false).Filename
			if _, ok := want[name]; ok {
				want[name] = true
			}
		}
		return nil
	})
	for file, visited := range want {
		if !visited {
			t.Errorf("typed build matrix did not visit %s", file)
		}
	}
}

func walkTypedPackages(t *testing.T, visit typedGuardScan) {
	t.Helper()
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range builds {
		for _, p := range b.pkgs {
			for _, finding := range visit(p.fset, p.files, p.pkg, p.info) {
				t.Errorf("%s: %s", b.label(), finding)
			}
		}
	}
}

type guardBuildImporter struct {
	external types.Importer
	checked  map[string]*types.Package
}

func (i guardBuildImporter) Import(path string) (*types.Package, error) {
	if pkg := i.checked[path]; pkg != nil {
		return pkg, nil
	}
	return i.external.Import(path)
}

func loadTypedBuild(root string, b *typedBuild) error {
	cmd := exec.Command("go", "list", "-deps", "-export", "-json=ImportPath,Dir,GoFiles,Export,DepOnly",
		"-tags="+strings.Join(b.tags, ","), "./...")
	cmd.Dir = root
	cmd.Env = append(cmd.Environ(), "GOOS="+b.targetOS, "GOARCH="+b.arch, "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go list: %w\n%s", err, stderr.String())
	}
	type listedPackage struct {
		ImportPath, Dir, Export string
		GoFiles                 []string
		DepOnly                 bool
	}
	var packages []listedPackage
	exports := map[string]string{}
	dec := json.NewDecoder(bytes.NewReader(output))
	for dec.More() {
		var pkg listedPackage
		if err := dec.Decode(&pkg); err != nil {
			return err
		}
		exports[pkg.ImportPath] = pkg.Export
		if !pkg.DepOnly {
			packages = append(packages, pkg)
		}
	}
	if len(packages) == 0 {
		return fmt.Errorf("typed guards scanned zero Go packages")
	}
	fset := token.NewFileSet()
	imp := guardBuildImporter{
		external: importer.ForCompiler(fset, "gc", func(name string) (io.ReadCloser, error) {
			return os.Open(exports[name])
		}),
		checked: make(map[string]*types.Package),
	}
	out := make([]typedBuildPkg, 0, len(packages))
	for _, listed := range packages {
		dir, err := filepath.Rel(root, listed.Dir)
		if err != nil {
			return err
		}
		var files []*ast.File
		for _, name := range listed.GoFiles {
			name := filepath.Join(dir, name)
			src, err := os.ReadFile(filepath.Join(root, name))
			if err != nil {
				return err
			}
			f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution|parser.ParseComments)
			if err != nil {
				return err
			}
			files = append(files, f)
		}
		info := &types.Info{
			Types:      map[ast.Expr]types.TypeAndValue{},
			Defs:       map[*ast.Ident]types.Object{},
			Uses:       map[*ast.Ident]types.Object{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
		}
		cfg := types.Config{Importer: imp, Sizes: types.SizesFor("gc", b.arch)}
		pkg, err := cfg.Check(listed.ImportPath, fset, files, info)
		if err != nil {
			return err
		}
		imp.checked[listed.ImportPath] = pkg
		out = append(out, typedBuildPkg{fset: fset, files: files, pkg: pkg, info: info})
	}
	b.pkgs = out
	return nil
}

func guardTypeCheck(t *testing.T, fset *token.FileSet, cfg types.Config, importPath string, files []*ast.File) (*types.Package, *types.Info) {
	t.Helper()
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	pkg, err := cfg.Check(importPath, fset, files, info)
	if err != nil {
		t.Fatal(err)
	}
	return pkg, info
}

func globalRoot(expr ast.Expr, info *types.Info) *types.Var {
	switch target := ast.Unparen(expr).(type) {
	case *ast.Ident:
		v, ok := info.Uses[target].(*types.Var)
		if ok && v.Pkg() != nil && v.Parent() == v.Pkg().Scope() {
			return v
		}
	case *ast.SelectorExpr:
		if info.Selections[target] == nil {
			return globalRoot(target.Sel, info)
		}
		return globalRoot(target.X, info)
	case *ast.IndexExpr:
		return globalRoot(target.X, info)
	case *ast.StarExpr:
		return globalRoot(target.X, info)
	}
	return nil
}

func writesFunctionField(target ast.Expr, values []ast.Expr, index int, info *types.Info) bool {
	sel, ok := ast.Unparen(target).(*ast.SelectorExpr)
	if !ok || info.Selections[sel] == nil || info.Selections[sel].Kind() != types.FieldVal {
		return false
	}
	if _, ok := info.TypeOf(sel).Underlying().(*types.Signature); ok {
		return true
	}
	if len(values) == 1 {
		if tuple, ok := info.TypeOf(values[0]).(*types.Tuple); ok {
			_, ok := tuple.At(index).Type().Underlying().(*types.Signature)
			return ok
		}
	}
	if index < len(values) {
		_, ok := info.TypeOf(values[index]).Underlying().(*types.Signature)
		return ok
	}
	return false
}

func scanExportedMutableHooks(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	var findings []string
	errType := types.Universe.Lookup("error").Type()
	for _, name := range pkg.Scope().Names() {
		v, ok := pkg.Scope().Lookup(name).(*types.Var)
		if !ok || !v.Exported() || types.Identical(v.Type(), errType) {
			continue
		}
		findings = append(findings, fmt.Sprintf("%s: exported mutable hook var %s (%s)", fset.PositionFor(v.Pos(), false), v.Name(), v.Type()))
	}
	type effects struct {
		writes bool
		calls  []*types.Func
	}
	byFunc := map[*types.Func]effects{}
	var exported []*ast.FuncDecl
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			obj := info.Defs[fn.Name].(*types.Func)
			if obj.Exported() {
				exported = append(exported, fn)
			}
			var e effects
			for node := range ast.Preorder(fn.Body) {
				e.writes = e.writes || mutatesGlobalOrHook(node, obj, info)
				if call, ok := node.(*ast.CallExpr); ok {
					if callee := calleeFunc(call, info); callee != nil && callee.Pkg() == pkg {
						e.calls = append(e.calls, callee.Origin())
					}
				}
			}
			byFunc[obj] = e
		}
	}
	var writes func(*types.Func, map[*types.Func]bool) bool
	writes = func(fn *types.Func, seen map[*types.Func]bool) bool {
		if seen[fn] {
			return false
		}
		seen[fn] = true
		e := byFunc[fn]
		if e.writes {
			return true
		}
		for _, callee := range e.calls {
			if writes(callee, seen) {
				return true
			}
		}
		return false
	}
	for _, fn := range exported {
		if writes(info.Defs[fn.Name].(*types.Func), map[*types.Func]bool{}) {
			pos := fset.PositionFor(fn.Pos(), false)
			findings = append(findings, fmt.Sprintf("%s: exported mutable hook setter %s", pos, fn.Name.Name))
		}
	}
	return findings
}

func isExportedSetter(name string) bool {
	suffix, ok := strings.CutPrefix(name, "Set")
	first, _ := utf8.DecodeRuneInString(suffix)
	return ok && unicode.IsUpper(first)
}

// The guard follows statically resolved same-package calls (including methods,
// generic functions and closures in their bodies). From any exported entry
// point it rejects assignment, increment/decrement, range assignment, the
// named mutator calls, built-in delete/clear, explicit address-taking on
// package variables, and same-package pointer-receiver method calls or method
// values on package variables (including implicit &v), except the specific
// internal writes below. Taking the address of a pure sync primitive and using
// its synchronization methods is not a hook. This is a syntactic guard, not
// alias analysis or dynamic dispatch analysis. Exported variables other than
// error sentinels and SetX methods assigning function-valued fields are also
// rejected.
func mutatesGlobalOrHook(node ast.Node, fn *types.Func, info *types.Info) bool {
	writesGlobal := func(expr ast.Expr) bool {
		v := globalRoot(expr, info)
		return v != nil && !internalStateWrite(fn, v)
	}
	switch stmt := node.(type) {
	case *ast.AssignStmt:
		methodSetter := fn.Signature().Recv() != nil && isExportedSetter(fn.Name())
		for i, target := range stmt.Lhs {
			if writesGlobal(target) || (methodSetter && writesFunctionField(target, stmt.Rhs, i, info)) {
				return true
			}
		}
	case *ast.IncDecStmt:
		return writesGlobal(stmt.X)
	case *ast.RangeStmt:
		return stmt.Tok == token.ASSIGN && (writesGlobal(stmt.Key) || writesGlobal(stmt.Value))
	case *ast.UnaryExpr:
		return stmt.Op == token.AND && globalRoot(stmt.X, info) != nil && !pureSyncPrimitive(info.TypeOf(stmt.X))
	case *ast.SelectorExpr:
		return takesGlobalPointerMethod(stmt, fn, info)
	case *ast.CallExpr:
		return writesGlobal(mutatorTarget(stmt, info)) || callsGlobalPointerMethodExpr(stmt, fn, info)
	}
	return false
}

func isSamePkgPtrMethod(sel *types.Selection, fn *types.Func) bool {
	m, ok := sel.Obj().(*types.Func)
	if !ok || m.Pkg() != fn.Pkg() {
		return false
	}
	recv := m.Signature().Recv()
	if recv == nil {
		return false
	}
	_, isPtr := recv.Type().(*types.Pointer)
	return isPtr
}

func takesGlobalPointerMethod(expr *ast.SelectorExpr, fn *types.Func, info *types.Info) bool {
	sel := info.Selections[expr]
	if sel == nil || sel.Kind() != types.MethodVal || !isSamePkgPtrMethod(sel, fn) {
		return false
	}
	return globalRoot(expr.X, info) != nil && !pureSyncPrimitive(info.TypeOf(expr.X))
}

func callsGlobalPointerMethodExpr(call *ast.CallExpr, fn *types.Func, info *types.Info) bool {
	selExpr, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	sel := info.Selections[selExpr]
	if sel == nil || sel.Kind() != types.MethodExpr || !isSamePkgPtrMethod(sel, fn) {
		return false
	}
	return globalRoot(call.Args[0], info) != nil && !pureSyncPrimitive(info.TypeOf(call.Args[0]))
}

// Reviewed live write exceptions never permit address-taking (explicit or
// implicit via pointer-receiver methods). They are keyed by both writer and
// storage, not by mutator name or type. They cannot suppress a new hook in the
// same function or a write to the same storage from a new function.
func internalStateWrite(fn *types.Func, v *types.Var) bool {
	if fn.Pkg() != v.Pkg() || v.Exported() {
		return false
	}
	pkg, ok := strings.CutPrefix(v.Pkg().Path(), "github.com/akleizor/ccmorph/")
	if !ok {
		return false
	}
	writer := fn.Name()
	if recv := fn.Signature().Recv(); recv != nil {
		writer = types.TypeString(recv.Type(), func(*types.Package) string { return "" }) + "." + writer
	}
	switch pkg + "." + v.Name() {
	// Memos derived from file contents or the current executable.
	case "profile.loginKeychainPaths":
		return writer == "cachedLoginKeychainPath"
	case "util/paths.archiveMemos":
		return writer == "archiveMemoPut"
	case "ctxwindow.catalogueMemo":
		return writer == "readCatalogueModels"
	case "quota.tallyMemo":
		return writer == "spendReader.monthTallies" || writer == "rememberMonth"
	case "shim.priceMemo":
		return writer == "*priceBook.readCacheDoc"
	case "shim.dirNames":
		return writer == "refreshNames"
	case "util/bridge.currentCoreFP":
		return writer == "currentCoreFingerprint"
	case "util/bridge.antigravityRewriteREs":
		return writer == "compiledAntigravityRewrites"
	// Process-owned child FD, lock ownership, unique IDs and a signal checkpoint.
	case "adapter.tetherIn":
		return writer == "watchChild"
	case "cli/store.liveFDs":
		return writer == "holdLive" || writer == "ReleaseLive"
	case "cli/store.liveEx":
		return writer == "liveExclusiveLock" || writer == "setupUpgradeLive" || writer == "ReleaseLive"
	case "agentproxy.agentLocks":
		return writer == "lockAgent"
	case "cli/install.installStagingSeq":
		return writer == "installStagingPath"
	case "shim.idCounter":
		return writer == "uniqueID"
	case "shim.progress":
		return writer == "flushTranscriptResponses"
	}
	return false
}

func pureSyncPrimitive(typ types.Type) bool {
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "sync" {
		return false
	}
	switch named.Obj().Name() {
	case "Mutex", "RWMutex", "Once", "WaitGroup", "Cond":
		return true
	}
	return false
}

func mutatorTarget(call *ast.CallExpr, info *types.Info) ast.Expr {
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		if b, ok := info.Uses[fun].(*types.Builtin); ok && (b.Name() == "delete" || b.Name() == "clear") {
			return call.Args[0]
		}
	case *ast.SelectorExpr:
		sel := info.Selections[fun]
		if sel == nil || sel.Kind() == types.FieldVal {
			return nil
		}
		var recv ast.Expr = fun.X
		if sel.Kind() == types.MethodExpr {
			recv = call.Args[0]
		}
		switch sel.Obj().Name() {
		case "Store", "Swap", "CompareAndSwap", "Delete", "Clear", "Add", "Set", "Reset", "Put", "LoadOrStore", "LoadAndDelete", "CompareAndDelete":
			if !pureSyncPrimitive(info.TypeOf(recv)) {
				return recv
			}
		}
	}
	return nil
}

func typedGuardFixture(t *testing.T, tree fs.FS, imp types.Importer, scan typedGuardScan) []string {
	t.Helper()
	var files []*ast.File
	var fset *token.FileSet
	_, err := walkNonTestGo(tree, func(_ string, f *ast.File, set *token.FileSet) {
		files = append(files, f)
		fset = set
	})
	if err != nil {
		t.Fatal(err)
	}
	pkg, info := guardTypeCheck(t, fset, types.Config{Importer: imp}, "example.com/fixture", files)
	return scan(fset, files, pkg, info)
}

func TestNoExportedMutableHooks(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanExportedMutableHooks)

	assertGuardFixture(t, "pkg/hooks.go", `package pkg
var Hook func()
var private func()
`, scanExportedMutableHooks, 2)
}
func httpServeCallName(expr ast.Expr, info *types.Info) (string, bool) {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return "", false
	}
	fn := calleeFunc(call, info)
	if fn == nil || !servesHTTP(fn.Name()) {
		return "", false
	}
	if recv := fn.Signature().Recv(); recv != nil {
		if !isHTTPServer(recv.Type()) {
			return "", false
		}
		return fn.Name(), true
	}
	if fn.Pkg() != nil && fn.Pkg().Path() == "net/http" {
		return "http." + fn.Name(), true
	}
	return "", false
}

func isBlankIdent(expr ast.Expr) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && id.Name == "_"
}

// scanDiscardedServeErrors flags any discarded net/http Serve, ServeTLS,
// ListenAndServe, or ListenAndServeTLS error: bare expression statement,
// go statement, defer statement, or assignment to _.
func scanDiscardedServeErrors(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "", func(n ast.Node, _ []ast.Node) bool {
		discarded := func(e ast.Expr) bool { _, ok := httpServeCallName(e, info); return ok }
		switch n := n.(type) {
		case *ast.ExprStmt:
			return discarded(n.X)
		case *ast.GoStmt:
			return discarded(n.Call)
		case *ast.DeferStmt:
			return discarded(n.Call)
		case *ast.AssignStmt:
			for i, e := range n.Rhs {
				if i < len(n.Lhs) && isBlankIdent(n.Lhs[i]) && discarded(e) {
					return true
				}
			}
		case *ast.ValueSpec:
			for i, e := range n.Values {
				if i < len(n.Names) && n.Names[i].Name == "_" && discarded(e) {
					return true
				}
			}
		}
		return false
	})
}

func calleeFunc(call *ast.CallExpr, info *types.Info) *types.Func {
	return guardFunc(call.Fun, info)
}

func guardFunc(expr ast.Expr, info *types.Info) *types.Func {
	funExpr := ast.Unparen(expr)
	switch e := funExpr.(type) {
	case *ast.IndexExpr:
		funExpr = ast.Unparen(e.X)
	case *ast.IndexListExpr:
		funExpr = ast.Unparen(e.X)
	}
	switch fun := funExpr.(type) {
	case *ast.Ident:
		fn, _ := info.Uses[fun].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		if sel := info.Selections[fun]; sel != nil {
			fn, _ := sel.Obj().(*types.Func)
			return fn
		}
		fn, _ := info.Uses[fun.Sel].(*types.Func)
		return fn
	}
	return nil
}

var protocolMarkers = []string{
	"2023-06-01",
	"oauth-2025-04-20",
	"https://api.anthropic.com",
}

func containsProtocolMarker(s string) bool {
	for _, marker := range protocolMarkers {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// Keep the owner's bytes out of the raw spelling without joining fragments
// that were separated by a wire constant in the actual expression.
func protocolRawSpelling(e ast.Expr, info *types.Info, aliases map[*types.Const]ast.Expr) string {
	switch x := ast.Unparen(e).(type) {
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			return protocolRawSpelling(x.X, info, aliases) + protocolRawSpelling(x.Y, info, aliases)
		}
	case *ast.CallExpr:
		if len(x.Args) == 1 && info.Types[x.Fun].IsType() && info.Types[x.Args[0]].Value != nil &&
			info.Types[x.Args[0]].Value.Kind() == constant.String {
			return protocolRawSpelling(x.Args[0], info, aliases)
		}
	case *ast.Ident, *ast.SelectorExpr:
		if c, ok := info.Uses[guardIdent(e)].(*types.Const); ok {
			if c.Pkg() != nil && (c.Pkg().Path() == guardModulePrefix+"util/wire" ||
				(c.Pkg().Path() == guardModulePrefix+"netroute" && c.Name() == "AnthropicHost")) {
				return "\x00"
			}
			if init := aliases[c]; init != nil {
				return protocolRawSpelling(init, info, aliases)
			}
		}
	}
	return guardString(e, info)
}

func isAnthropicHostLiteral(s string) bool {
	const host = "api.anthropic.com"
	if s == host {
		return true
	}
	port, ok := strings.CutPrefix(s, host+":")
	if !ok || port == "" {
		return false
	}
	for i := range len(port) {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	return true
}

func scanProtocolLiterals(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	wireOwner := pkg.Path() == guardModulePrefix+"util/wire"
	hostOwner := pkg.Path() == guardModulePrefix+"netroute"
	aliases := map[*types.Const]ast.Expr{}
	for _, file := range files {
		for n := range ast.Preorder(file) {
			if spec, ok := n.(*ast.ValueSpec); ok {
				for i, id := range spec.Names {
					if c, ok := info.Defs[id].(*types.Const); ok && i < len(spec.Values) {
						aliases[c] = spec.Values[i]
					}
				}
			}
		}
	}
	var findings []string
	for _, file := range files {
		filename := fset.Position(file.Pos()).Filename
		if strings.HasSuffix(filename, "_test.go") {
			continue
		}
		ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
			switch e := n.(type) {
			case *ast.BasicLit, *ast.BinaryExpr, *ast.CallExpr:
				expr := e.(ast.Expr)
				val := guardString(expr, info)
				if !hostOwner && isAnthropicHostLiteral(val) && !insideConstantConcat(stack, info) &&
					protocolRawSpelling(expr, info, aliases) == val {
					pos := fset.Position(e.Pos())
					findings = append(findings, fmt.Sprintf("%s: use netroute.AnthropicHost", pos))
					return false
				}
				if !wireOwner && containsProtocolMarker(val) && containsProtocolMarker(protocolRawSpelling(expr, info, aliases)) {
					pos := fset.Position(e.Pos())
					findings = append(findings, fmt.Sprintf("%s: use the protocol constant from util/wire", pos))
					return false
				}
			}
			return true
		})
	}
	return findings
}

// Inspect the whole folded string, not hostname fragments inside prose.
func insideConstantConcat(stack []ast.Node, info *types.Info) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		switch n := stack[i].(type) {
		case *ast.ParenExpr:
			continue
		case *ast.CallExpr:
			if !info.Types[n.Fun].IsType() || guardString(n, info) == "" {
				return false
			}
		case *ast.BinaryExpr:
			return n.Op == token.ADD && guardString(n, info) != ""
		default:
			return false
		}
	}
	return false
}

func TestProtocolLiteralsSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanProtocolLiterals)
	assertGuardFixture(t, "other/protocol.go", `package sample
const _ = "https://" + "api.anthropic.com" // bad
const _ = "https://api.example.com"
`, scanProtocolLiterals, 2)
}
func isNamedGoType(typ types.Type, pkg, name string) bool {
	if typ == nil {
		return false
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkg && named.Obj().Name() == name
}

func isHTTPServer(typ types.Type) bool {
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	return isNamedGoType(typ, "net/http", "Server")
}

func servesHTTP(name string) bool {
	switch name {
	case "Serve", "ServeTLS", "ListenAndServe", "ListenAndServeTLS":
		return true
	}
	return false
}

// rawHTTPValue recognizes literals (including elided pointer elements), new(T),
// and zero-value declarations. Type identity also handles import and type aliases.
func rawHTTPValue(n ast.Node, info *types.Info) types.Type {
	switch n := n.(type) {
	case *ast.CompositeLit:
		typ := info.TypeOf(n)
		if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
			return ptr.Elem()
		}
		return typ
	case *ast.ValueSpec:
		if n.Type != nil && len(n.Values) == 0 {
			return info.TypeOf(n.Type)
		}
	case *ast.CallExpr:
		if b, ok := info.Uses[guardIdent(n.Fun)].(*types.Builtin); ok && b.Name() == "new" && len(n.Args) == 1 {
			return info.TypeOf(n.Args[0])
		}
	}
	return nil
}

// LocalTransport is reserved for callsites that only dial loopback. Raw
// Unix-socket transports have a separate ownership exception below.
func isLocalHTTPTransportSite(file string, stack []ast.Node) bool {
	for _, n := range stack {
		switch n := n.(type) {
		case *ast.FuncDecl:
			switch file {
			case "translator/bridge.go":
				return n.Recv == nil && n.Name.Name == "newBridge"
			case "util/bridge/bridge.go":
				return n.Recv == nil && (n.Name.Name == "probeHealthPath" || n.Name.Name == "modelListingClient")
			case "shim/server.go":
				return n.Recv != nil && n.Name.Name == "setClients"
			}
		case *ast.ValueSpec:
			return file == "adapter/probe.go" && len(n.Names) == 1 && n.Names[0].Name == "loopback"
		}
	}
	return false
}

func storesHTTPDefault(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	switch t := t.(type) {
	case *types.Named:
		return isNamedGoType(t, "net/http", "Client") || isNamedGoType(t, "net/http", "Transport") ||
			isNamedGoType(t, "net/http/httputil", "ReverseProxy") || storesHTTPDefault(t.Underlying(), seen)
	case *types.Array:
		return storesHTTPDefault(t.Elem(), seen)
	case *types.Slice:
		return storesHTTPDefault(t.Elem(), seen)
	case *types.Chan:
		return storesHTTPDefault(t.Elem(), seen)
	case *types.Map:
		return storesHTTPDefault(t.Key(), seen) || storesHTTPDefault(t.Elem(), seen)
	case *types.Struct:
		for field := range t.Fields() {
			if pkg := field.Pkg(); pkg != nil && (pkg.Path() == "net/http" || pkg.Path() == "net/http/httputil") {
				for _, name := range []string{"Client", "Transport", "ReverseProxy"} {
					if obj := pkg.Scope().Lookup(name); obj != nil && types.Identical(t, obj.Type().Underlying()) {
						return true
					}
				}
			}
			if storesHTTPDefault(field.Type(), seen) {
				return true
			}
		}
	}
	return false
}

func scanHTTPTransportConstruction(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "netroute", func(n ast.Node, stack []ast.Node) bool {
		file := fset.PositionFor(n.Pos(), false).Filename
		if id, ok := n.(*ast.Ident); ok {
			if guardMember(id, info, guardModulePrefix+"netroute") == "LocalTransport" && !isLocalHTTPTransportSite(file, stack) {
				return true
			}
			return slices.Contains([]string{"Get", "Post", "PostForm", "Head", "DefaultClient", "DefaultTransport"}, guardMember(id, info, "net/http")) ||
				guardMember(id, info, "net/http/httputil") == "NewSingleHostReverseProxy"
		}
		if assign, ok := n.(*ast.AssignStmt); ok {
			for i, lhs := range assign.Lhs {
				if i >= len(assign.Rhs) {
					break
				}
				if field := guardVar(lhs, info); field != nil && field.IsField() && field.Pkg() != nil {
					pkg := field.Pkg().Path()
					if field.Name() == "Transport" && (pkg == "net/http" || pkg == "net/http/httputil") && info.Types[assign.Rhs[i]].IsNil() {
						return true
					}
					if field.Name() == "TLSClientConfig" && pkg == "net/http" && file != "agentproxy/proxy.go" {
						return true
					}
				}
			}
		}
		typ := rawHTTPValue(n, info)
		if isNamedGoType(typ, "net/http", "Transport") {
			return fset.PositionFor(n.Pos(), false).Filename != "util/daemonclient/daemonclient.go"
		}
		if !isNamedGoType(typ, "net/http", "Client") && !isNamedGoType(typ, "net/http/httputil", "ReverseProxy") {
			return storesHTTPDefault(typ, map[types.Type]bool{})
		}
		// An omitted or literal-nil Transport falls back to DefaultTransport.
		if lit, ok := n.(*ast.CompositeLit); ok {
			for _, elt := range lit.Elts {
				if field, ok := elt.(*ast.KeyValueExpr); ok && dispatchIdent(field.Key, "Transport") {
					return info.Types[field.Value].IsNil()
				}
			}
		}
		return true
	})
}

func TestHTTPTransportsUseExtraCAs(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanHTTPTransportConstruction)
	assertGuardFixture(t, "other/http.go", `package sample
import h "net/http"
type transport = h.Transport
var _ = &transport{}
var _ *h.Transport
`, scanHTTPTransportConstruction, 4)
}

func scanRawHTTPServers(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "", func(n ast.Node, _ []ast.Node) bool {
		file := fset.PositionFor(n.Pos(), false).Filename
		if id, ok := n.(*ast.Ident); ok {
			if servesHTTP(guardMember(id, info, "net/http")) {
				return true
			}
			fn, ok := info.Uses[id].(*types.Func)
			return ok && httpServerMethod(fn, "Shutdown") && !rawShutdownOwner(file)
		}
		return !strings.HasPrefix(file, "netroute/") && file != "acpbridge/serve.go" && isNamedGoType(rawHTTPValue(n, info), "net/http", "Server")
	})
}

func rawShutdownOwner(file string) bool {
	return file == "netroute/netroute.go" || file == "acpbridge/serve.go" || file == "agentproxy/proxy.go"
}

func httpServerMethod(fn *types.Func, name string) bool {
	return fn != nil && fn.Name() == name && fn.Signature().Recv() != nil && isHTTPServer(fn.Signature().Recv().Type())
}

// Package-level coverage catches a serving package with no shutdown path.
// For the three raw owners, the actual context must come from a deadline and
// a failed Shutdown must close the same server.
func scanHTTPShutdownCoverage(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	var serving *ast.CallExpr
	var findings []string
	drainer, factory := false, false
	bounded := map[*types.Var]bool{}
	var proxyCalls []*ast.CallExpr
	for _, file := range files {
		for n := range ast.Preorder(file) {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if n.Tok == token.DEFINE && len(n.Lhs) == 2 && len(n.Rhs) == 1 {
					if call, ok := ast.Unparen(n.Rhs[0]).(*ast.CallExpr); ok && slices.Contains([]string{"WithTimeout", "WithDeadline"}, guardMember(guardIdent(call.Fun), info, "context")) {
						if v, ok := info.Defs[guardIdent(n.Lhs[0])].(*types.Var); ok {
							bounded[v] = true
						}
					}
				}
			case *ast.CallExpr:
				if _, ok := httpServeCallName(n, info); ok {
					serving = n
				}
				drainer = drainer || guardMember(guardIdent(n.Fun), info, guardModulePrefix+"netroute") == "Shutdown"
				if guardMember(guardIdent(n.Fun), info, guardModulePrefix+"agentproxy") == "shutdownProxyHTTP" {
					proxyCalls = append(proxyCalls, n)
				}
			}
		}
	}
	for _, f := range files {
		file := fset.PositionFor(f.Pos(), false).Filename
		if !rawShutdownOwner(file) {
			continue
		}
		ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !httpServerMethod(calleeFunc(call, info), "Shutdown") {
				return true
			}
			drainer = true
			factory = factory || file == "netroute/netroute.go"
			ctx := guardVar(call.Args[0], info)
			proxyDeadline := file == "agentproxy/proxy.go" && len(proxyCalls) != 0 && !slices.ContainsFunc(proxyCalls, func(c *ast.CallExpr) bool { return !bounded[guardVar(c.Args[0], info)] })
			if !(bounded[ctx] || proxyDeadline) || !hasHTTPShutdownFallback(call, stack, info) {
				findings = append(findings, fset.PositionFor(call.Pos(), false).String()+": raw http.Server.Shutdown needs a deadline and a Close fallback")
			}
			return true
		})
		if file == "netroute/netroute.go" && !factory {
			findings = append(findings, file+": netroute.Shutdown must call http.Server.Shutdown")
		}
	}
	if serving != nil && !drainer {
		findings = append(findings, fset.PositionFor(serving.Pos(), false).String()+": serving package has no bounded HTTP shutdown")
	}
	return findings
}

func hasHTTPShutdownFallback(call *ast.CallExpr, stack []ast.Node, info *types.Info) bool {
	shutdown, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || len(stack) < 2 {
		return false
	}
	srv := guardVar(shutdown.X, info)
	assign, ok := stack[len(stack)-1].(*ast.AssignStmt)
	branch, inIf := stack[len(stack)-2].(*ast.IfStmt)
	if !ok || !inIf || assign != branch.Init || srv == nil {
		return false
	}
	for n := range ast.Preorder(branch.Body) {
		if close, ok := n.(*ast.CallExpr); ok && httpServerMethod(calleeFunc(close, info), "Close") {
			if sel, ok := ast.Unparen(close.Fun).(*ast.SelectorExpr); ok && guardVar(sel.X, info) == srv {
				return true
			}
		}
	}
	return false
}

func TestHTTPServersUseBoundedShutdown(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanRawHTTPServers)
	walkTypedPackages(t, scanHTTPShutdownCoverage)
	assertGuardFixture(t, "other/http.go", `package sample
import h "net/http"
var _ = h.Server{}
var _ = (*h.Server).Shutdown
`, scanRawHTTPServers, 3, 4)
}

func TestHTTPServersHandleServeErrors(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanDiscardedServeErrors)
	assertGuardFixture(t, "other/serve.go", `package sample
import "net/http"
func run(s *http.Server) error {
	go s.ListenAndServe() // bad
	_ = s.ListenAndServeTLS("", "") // bad
	return s.ListenAndServe()
}
`, scanDiscardedServeErrors, 4, 5)
}

var rootEnvVarNames = map[string]bool{
	"CCMORPH_HOME": true, "CCMORPH_STATE_DIR": true, "CCMORPH_LIB_DIR": true,
	"XDG_CONFIG_HOME": true, "XDG_STATE_HOME": true,
}

func mentionsRootEnvVar(s string) bool {
	hit := false
	os.Expand(s, func(name string) string {
		if rootEnvVarNames[name] {
			hit = true
		}
		return ""
	})
	return hit
}

func rootEnvPrefix(s string) bool {
	for name := range rootEnvVarNames {
		if strings.HasPrefix(s, name+"=") {
			return true
		}
	}
	return false
}

func allowedRootEnvExpr(file string, expr ast.Expr, stack []ast.Node, info *types.Info) bool {
	if len(stack) == 0 {
		return false
	}
	parent := stack[len(stack)-1]
	if call, ok := parent.(*ast.CallExpr); ok {
		if len(call.Args) > 0 && call.Args[0] == expr {
			m := guardMember(guardIdent(call.Fun), info, "os")
			return m == "Setenv" || m == "Unsetenv"
		}
		if file == "cli/install/install.go" && len(call.Args) == 2 && call.Args[1] == expr {
			return guardMember(guardIdent(call.Fun), info, "strings") == "HasPrefix" && rootEnvPrefix(guardString(expr, info))
		}
		return false
	}
	if bin, ok := parent.(*ast.BinaryExpr); ok {
		if bin.Op == token.ADD && bin.X == expr && info.Types[bin].Value == nil {
			if len(stack) >= 2 {
				if call, ok := stack[len(stack)-2].(*ast.CallExpr); ok && guardMember(guardIdent(call.Fun), info, "strings") != "" {
					return false
				}
			}
			return rootEnvPrefix(guardString(expr, info))
		}
		if bin.Op == token.EQL && (file == "util/localsh.go" || file == "cli/sessions.go") {
			return rootEnvVarNames[guardString(expr, info)]
		}
	}
	return false
}

func scanRawRootEnvReads(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	if pkg.Path() == "github.com/akleizor/ccmorph/util/paths" {
		return nil
	}
	return scanGuardNodes(fset, files, "", func(n ast.Node, stack []ast.Node) bool {
		expr, ok := n.(ast.Expr)
		if !ok {
			return false
		}
		if _, isIdent := expr.(*ast.Ident); isIdent {
			return false
		}
		val := guardString(expr, info)
		if val == "" {
			return false
		}
		if len(stack) > 0 {
			if parentExpr, ok := stack[len(stack)-1].(ast.Expr); ok && guardString(parentExpr, info) != "" {
				return false
			}
		}
		if !rootEnvVarNames[val] && !rootEnvPrefix(val) && !mentionsRootEnvVar(val) {
			return false
		}
		return !allowedRootEnvExpr(fset.PositionFor(expr.Pos(), false).Filename, expr, stack, info)
	})
}

func TestRootEnvVarsOwnedByPaths(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanRawRootEnvReads)
	assertGuardFixture(t, "other/env.go", `package sample
import (
	"os"
	"strings"
)
const (
	homeKey = "CCMORPH_HOME"
	zzPre   = "CCMORPH_"
)
func bad(lookup func(string) (string, error), env map[string]string, dyn string) {
	k := "CCMORPH_STATE_DIR"
	_ = os.Getenv(k)
	_ = os.Getenv("XDG_" + "CONFIG_HOME")
	_ = os.Getenv(zzPre + "HOME")
	for _, n := range []string{"XDG_CONFIG_HOME"} { _ = os.Getenv(n) }
	_, _ = lookup("XDG_STATE_HOME")
	_ = env["CCMORPH_LIB_DIR"]
	for _, kv := range os.Environ() {
		_ = strings.TrimPrefix(kv, "CCMORPH_HOME=")
		_, _ = strings.CutPrefix(kv, "CCMORPH_STATE_DIR="+"")
		_, _ = strings.CutPrefix(kv, "CCMORPH_HOME="+dyn)
	}
	_ = os.ExpandEnv("$CCMORPH_HOME/config")
	_ = os.Setenv("CCMORPH_HOME", "/ok")
	_ = os.Unsetenv("CCMORPH_STATE_DIR")
	_ = []string{"CCMORPH_STATE_DIR=" + dyn}
	_ = "Set CCMORPH_LIB_DIR to install lib/"
	_ = os.ExpandEnv("$CCMORPH_HOMEPAGE")
	_ = os.ExpandEnv("$$CCMORPH_HOME")
	_ = os.Getenv("OTHER_VAR")
}
`, scanRawRootEnvReads, 7, 11, 13, 14, 15, 16, 17, 19, 20, 21, 23)
}

func markStructFields(used map[types.Object]bool, t types.Type, unwrapContainer bool) {
	if t == nil {
		return
	}
	if unwrapContainer {
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		if sl, ok := t.(*types.Slice); ok {
			t = sl.Elem()
		}
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i := 0; i < st.NumFields(); i++ {
		used[st.Field(i).Origin()] = true
	}
}

func markMarshaledType(dst map[*types.Struct]bool, t types.Type, seen map[types.Type]bool) {
	if t == nil || seen[t] {
		return
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		markMarshaledType(dst, u.Elem(), seen)
	case *types.Slice:
		markMarshaledType(dst, u.Elem(), seen)
	case *types.Array:
		markMarshaledType(dst, u.Elem(), seen)
	case *types.Map:
		markMarshaledType(dst, u.Key(), seen)
		markMarshaledType(dst, u.Elem(), seen)
	case *types.Struct:
		dst[u] = true
		for i := 0; i < u.NumFields(); i++ {
			if u.Field(i).Exported() {
				markMarshaledType(dst, u.Field(i).Type(), seen)
			}
		}
	}
}

func isMarshalCall(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	switch fn.Pkg().Path() {
	case "encoding/json":
		return fn.Name() == "Marshal" || fn.Name() == "MarshalIndent" || fn.Name() == "Encode"
	case "github.com/akleizor/ccmorph/ordjson":
		return fn.Name() == "Marshal" || fn.Name() == "CompactString"
	}
	return false
}

func markMarshaledExpr(dst map[*types.Struct]bool, info *types.Info, expr ast.Expr) {
	markMarshaledType(dst, info.TypeOf(expr), map[types.Type]bool{})
	if lit, ok := ast.Unparen(expr).(*ast.CompositeLit); ok {
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				markMarshaledExpr(dst, info, kv.Value)
			} else {
				markMarshaledExpr(dst, info, elt)
			}
		}
	}
}

func resolveCalledFunc(info *types.Info, fun ast.Expr) *types.Func {
	if ix, ok := fun.(*ast.IndexExpr); ok {
		fun = ix.X
	} else if ix, ok := fun.(*ast.IndexListExpr); ok {
		fun = ix.X
	}
	switch x := ast.Unparen(fun).(type) {
	case *ast.Ident:
		fn, _ := info.Uses[x].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		if s := info.Selections[x]; s != nil {
			fn, _ := s.Obj().(*types.Func)
			return fn
		}
		fn, _ := info.Uses[x.Sel].(*types.Func)
		return fn
	}
	return nil
}

func collectMarshalWrappers(pkgs []typedBuildPkg) map[*types.Func]map[int]bool {
	wrappers := map[*types.Func]map[int]bool{}
	type callEdge struct {
		caller   *types.Func
		callee   *types.Func
		argIndex int
		paramIdx int
	}
	var edges []callEdge
	for _, p := range pkgs {
		for _, f := range p.files {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				caller, _ := p.info.Defs[fd.Name].(*types.Func)
				if caller == nil {
					continue
				}
				paramIndex := map[types.Object]int{}
				idx := 0
				if fd.Type.Params != nil {
					for _, field := range fd.Type.Params.List {
						if len(field.Names) == 0 {
							idx++
							continue
						}
						for _, id := range field.Names {
							if obj := p.info.Defs[id]; obj != nil {
								paramIndex[obj] = idx
							}
							idx++
						}
					}
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					callee := resolveCalledFunc(p.info, call.Fun)
					if callee == nil {
						return true
					}
					for i, arg := range call.Args {
						id, ok := ast.Unparen(arg).(*ast.Ident)
						if !ok {
							continue
						}
						pIdx, ok := paramIndex[p.info.Uses[id]]
						if !ok {
							continue
						}
						if isMarshalCall(callee) && i == 0 {
							if wrappers[caller] == nil {
								wrappers[caller] = map[int]bool{}
							}
							wrappers[caller][pIdx] = true
						} else {
							edges = append(edges, callEdge{caller: caller, callee: callee.Origin(), argIndex: i, paramIdx: pIdx})
						}
					}
					return true
				})
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, e := range edges {
			if wrappers[e.callee][e.argIndex] && !wrappers[e.caller][e.paramIdx] {
				if wrappers[e.caller] == nil {
					wrappers[e.caller] = map[int]bool{}
				}
				wrappers[e.caller][e.paramIdx] = true
				changed = true
			}
		}
	}
	return wrappers
}

func selectedFieldObj(info *types.Info, sel *ast.SelectorExpr) types.Object {
	if s := info.Selections[sel]; s != nil {
		if v, ok := s.Obj().(*types.Var); ok && v.IsField() {
			return v.Origin()
		}
	}
	return nil
}

func markSelfUpdateRHS(info *types.Info, rhs ast.Expr, lhsField types.Object, writeOnly map[*ast.Ident]bool) {
	switch e := ast.Unparen(rhs).(type) {
	case *ast.SelectorExpr:
		if selectedFieldObj(info, e) == lhsField {
			writeOnly[e.Sel] = true
		}
	case *ast.CallExpr:
		if id, ok := ast.Unparen(e.Fun).(*ast.Ident); ok && id.Name == "append" && len(e.Args) >= 1 {
			if _, ok := info.Uses[id].(*types.Builtin); ok {
				markSelfUpdateRHS(info, e.Args[0], lhsField, writeOnly)
			}
		}
	case *ast.BinaryExpr:
		markSelfUpdateRHS(info, e.X, lhsField, writeOnly)
		markSelfUpdateRHS(info, e.Y, lhsField, writeOnly)
	}
}

func collectProductionUses(pkgs []typedBuildPkg) (map[types.Object]bool, map[*types.Struct]bool) {
	used := map[types.Object]bool{}
	marshaled := map[*types.Struct]bool{}
	marshalWrappers := collectMarshalWrappers(pkgs)
	mark := func(obj types.Object) {
		if obj == nil {
			return
		}
		if fn, ok := obj.(*types.Func); ok {
			used[fn.Origin()] = true
			return
		}
		if v, ok := obj.(*types.Var); ok {
			used[v.Origin()] = true
			return
		}
		used[obj] = true
	}
	for _, p := range pkgs {
		writeOnly := map[*ast.Ident]bool{}
		for _, f := range p.files {
			ast.Inspect(f, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.KeyValueExpr:
					if id, ok := node.Key.(*ast.Ident); ok {
						if v, ok := p.info.Uses[id].(*types.Var); ok && v.IsField() {
							writeOnly[id] = true
						}
					}
				case *ast.AssignStmt:
					if node.Tok != token.DEFINE {
						for i, lhs := range node.Lhs {
							sel, ok := lhs.(*ast.SelectorExpr)
							if !ok {
								continue
							}
							writeOnly[sel.Sel] = true
							if i < len(node.Rhs) {
								if lhsField := selectedFieldObj(p.info, sel); lhsField != nil {
									markSelfUpdateRHS(p.info, node.Rhs[i], lhsField, writeOnly)
								}
							}
						}
					}
				case *ast.IncDecStmt:
					if sel, ok := node.X.(*ast.SelectorExpr); ok {
						writeOnly[sel.Sel] = true
					}
				case *ast.BinaryExpr:
					if node.Op == token.EQL || node.Op == token.NEQ {
						markStructFields(used, p.info.TypeOf(node.X), false)
						markStructFields(used, p.info.TypeOf(node.Y), false)
					}
				case *ast.CallExpr:
					// Whole-struct reads via unsafe.Pointer(&s) (C syscall layouts),
					// slices.Equal, or reflect.DeepEqual read every field of the struct.
					if t := p.info.TypeOf(node); t != nil && t.String() == "unsafe.Pointer" && len(node.Args) == 1 {
						markStructFields(used, p.info.TypeOf(node.Args[0]), true)
					}
					fn := resolveCalledFunc(p.info, node.Fun)
					if isMarshalCall(fn) && len(node.Args) > 0 {
						markMarshaledExpr(marshaled, p.info, node.Args[0])
					}
					if fn != nil {
						for idx := range marshalWrappers[fn.Origin()] {
							if idx < len(node.Args) {
								markMarshaledExpr(marshaled, p.info, node.Args[idx])
							}
						}
					}
					if fn != nil && fn.Pkg() != nil {
						path, name := fn.Pkg().Path(), fn.Name()
						if (path == "slices" && name == "Equal") || (path == "reflect" && name == "DeepEqual") {
							for _, arg := range node.Args {
								markStructFields(used, p.info.TypeOf(arg), true)
							}
						}
					}
				}
				return true
			})
		}
		// Struct types used as map keys have every field read by hashing/equality.
		for _, tv := range p.info.Types {
			if m, ok := tv.Type.Underlying().(*types.Map); ok {
				markStructFields(used, m.Key(), false)
			}
		}
		for id, obj := range p.info.Uses {
			if writeOnly[id] {
				continue
			}
			mark(obj)
		}
		for expr, sel := range p.info.Selections {
			if writeOnly[expr.Sel] {
				continue
			}
			mark(sel.Obj())
		}
	}
	return used, marshaled
}

func fieldHasSerializationTag(tag *ast.BasicLit) bool {
	return tag != nil && (strings.Contains(tag.Value, "json:") || strings.Contains(tag.Value, "yaml:"))
}

func scanUnusedProductionSymbols(pkgs []typedBuildPkg) []string {
	used, marshaled := collectProductionUses(pkgs)
	ifaces := forwardingInterfaces(pkgs)
	satisfiesIface := func(fn *types.Func) bool {
		switch fn.Name() {
		case "Error", "Unwrap", "Is", "As", "String", "GoString", "IsZero", "MarshalJSON", "UnmarshalJSON":
			return true
		}
		recv := fn.Type().(*types.Signature).Recv().Type()
		for _, iface := range ifaces[fn.Name()] {
			if types.Implements(recv, iface) || types.Implements(types.NewPointer(recv), iface) {
				return true
			}
		}
		return false
	}
	var positions []token.Position
	for _, p := range pkgs {
		if strings.Contains(p.pkg.Path(), "/cmd/testdata/") {
			continue
		}
		for _, f := range p.files {
			for _, decl := range f.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if d.Recv == nil || !ast.IsExported(d.Name.Name) {
						continue
					}
					if fn, ok := p.info.Defs[d.Name].(*types.Func); ok && !used[fn.Origin()] && !satisfiesIface(fn) {
						positions = append(positions, p.fset.PositionFor(d.Name.Pos(), false))
					}
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.ValueSpec:
							for _, id := range s.Names {
								if id.Name == "_" {
									continue
								}
								if obj := p.info.Defs[id]; obj != nil && !used[obj] {
									positions = append(positions, p.fset.PositionFor(id.Pos(), false))
								}
							}
						case *ast.TypeSpec:
							if obj := p.info.Defs[s.Name]; obj != nil && !used[obj] {
								positions = append(positions, p.fset.PositionFor(s.Name.Pos(), false))
								continue
							}
						}
					}
				}
			}
			// Walk every struct type (top-level, nested anonymous, and function-local)
			// so write-only fields inside nested structs like Result.Usage cannot hide.
			ast.Inspect(f, func(n ast.Node) bool {
				if ts, ok := n.(*ast.TypeSpec); ok {
					if obj := p.info.Defs[ts.Name]; obj != nil && !used[obj] {
						return false // already reported the unused type itself
					}
				}
				stAST, ok := n.(*ast.StructType)
				if !ok {
					return true
				}
				st, _ := p.info.TypeOf(stAST).(*types.Struct)
				isMarshaled := st != nil && marshaled[st]
				for _, field := range stAST.Fields.List {
					for _, id := range field.Names {
						if id.Name == "_" {
							continue
						}
						if isMarshaled && ast.IsExported(id.Name) && fieldHasSerializationTag(field.Tag) {
							continue
						}
						if v, ok := p.info.Defs[id].(*types.Var); ok && !used[v.Origin()] {
							positions = append(positions, p.fset.PositionFor(id.Pos(), false))
						}
					}
				}
				return true
			})
		}
	}
	slices.SortFunc(positions, func(a, b token.Position) int {
		return cmp.Or(cmp.Compare(a.Filename, b.Filename), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Column, b.Column))
	})
	findings := make([]string, len(positions))
	for i, pos := range positions {
		findings[i] = pos.String()
	}
	return findings
}

func TestNoTestOnlyProductionSymbols(t *testing.T) {
	t.Parallel()
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range builds {
		for _, finding := range scanUnusedProductionSymbols(b.pkgs) {
			t.Errorf("%s: production symbol has no production reader: %s", b.label(), finding)
		}
	}
	assertGuardFixture(t, "other/symbols.go", `package sample
import "encoding/json"
const UsedConst = 1
const DeadConst = 2
type DeadType int
type S struct {
	UsedField      int
	WriteOnlyField int
	CounterField   int
	SelfOnly       []int
	Nested         struct {
		DeadNested int
	}
}
type Wire struct {
	Serialized int `+"`json:\"serialized\"`"+`
	HiddenDead int
}
type UnmarshaledOnly struct {
	Unread int `+"`json:\"unread\"`"+`
}
func (S) Used() {}
func (S) Error() string { return "" }
func (S) DeadMethod() {}
func entry(p *S, raw []byte) {
	if p != nil {
		p.WriteOnlyField = 2
		p.CounterField++
		p.CounterField += 3
		p.SelfOnly = append(p.SelfOnly, 1)
		p.Nested.DeadNested = 4
	}
	s := S{UsedField: UsedConst, WriteOnlyField: 1}
	_ = s.UsedField
	_ = s.Nested
	s.Used()
	_, _ = json.Marshal(Wire{HiddenDead: 1})
	var u UnmarshaledOnly
	_ = json.Unmarshal(raw, &u)
}
`, func(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		return scanUnusedProductionSymbols([]typedBuildPkg{{fset: fset, files: files, pkg: pkg, info: info}})
	}, 4, 5, 8, 9, 10, 12, 17, 20, 24)
}

const bridgeOwnerPkg = "github.com/akleizor/ccmorph/agentproxy"

func isBridgeSegment(pkgPath, seg string) bool {
	if seg == ".rc-bridge" || seg == "hosted.json" || seg == "account-tiers.json" || seg == "edge-ca" ||
		seg == "edges" || seg == "inference" ||
		strings.HasPrefix(seg, "held.") || strings.HasPrefix(seg, "served.") || strings.HasPrefix(seg, "taken.") ||
		strings.HasPrefix(seg, "route-key.") || strings.HasPrefix(seg, "proxy-ready.") ||
		seg == "switch-" || (strings.HasPrefix(seg, "switch-") && strings.HasSuffix(seg, ".json")) {
		return true
	}
	if pkgPath == "github.com/akleizor/ccmorph/rc" && (seg == "held" || seg == "served" || seg == "taken" ||
		seg == "route-key" || seg == "proxy-ready" || seg == "sessions") {
		return true
	}
	return false
}

func isBridgeLayoutValue(pkgPath, v string) bool {
	if v == "" {
		return false
	}
	if strings.Contains(v, ".rc-bridge") {
		return true
	}
	for seg := range strings.SplitSeq(v, "/") {
		if isBridgeSegment(pkgPath, seg) {
			return true
		}
	}
	return false
}

func exprNamesBridge(e ast.Expr) bool {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return strings.Contains(strings.ToLower(x.Name), "bridge")
	case *ast.SelectorExpr:
		return strings.Contains(strings.ToLower(x.Sel.Name), "bridge")
	case *ast.CallExpr:
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			return strings.Contains(strings.ToLower(sel.Sel.Name), "bridge")
		}
	}
	return false
}

func isBridgeSubdirArg(pkgPath, v string, args []ast.Expr) bool {
	if v == "edges" || v == "inference" {
		return true
	}
	if v != "sessions" {
		return false
	}
	if pkgPath == "github.com/akleizor/ccmorph/rc" {
		return true
	}
	return slices.ContainsFunc(args, exprNamesBridge)
}

func scanBridgeLayoutTokens(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	if pkg.Path() == bridgeOwnerPkg || strings.Contains(pkg.Path(), "/cmd/testdata/") {
		return nil
	}
	var findings []string
	seen := map[token.Pos]bool{}
	record := func(pos token.Pos, v string) {
		if !seen[pos] {
			seen[pos] = true
			findings = append(findings, fmt.Sprintf("%s: bridge layout token %q belongs in %s", fset.PositionFor(pos, false), v, bridgeOwnerPkg))
		}
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if bin, ok := n.(*ast.BinaryExpr); ok && bin.Op == token.ADD && exprNamesBridge(bin.X) {
				if tv, ok := info.Types[bin.Y]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
					if s := constant.StringVal(tv.Value); strings.Trim(s, "/") == "sessions" {
						record(bin.Y.Pos(), s)
					}
				}
			}
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					if fn, ok := info.Uses[sel.Sel].(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == "path/filepath" && fn.Name() == "Join" {
						for _, arg := range call.Args {
							if tv, ok := info.Types[arg]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
								if s := constant.StringVal(tv.Value); isBridgeSubdirArg(pkg.Path(), s, call.Args) {
									record(arg.Pos(), s)
								}
							}
						}
					}
				}
			}
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil && isBridgeLayoutValue(pkg.Path(), s) {
					record(lit.Pos(), s)
				}
				return true
			}
			expr, ok := n.(ast.Expr)
			if !ok {
				return true
			}
			if tv, ok := info.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
				if s := constant.StringVal(tv.Value); isBridgeLayoutValue(pkg.Path(), s) {
					record(expr.Pos(), s)
				}
			}
			return true
		})
	}
	return findings
}

func TestBridgeLayoutSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanBridgeLayoutTokens)
	assertGuardFixture(t, "other/bridge.go", `package sample
import "path/filepath"
const hidden = ".rc-" + "bridge"
func leak(bridgeDir string) []string {
	return []string{
		".rc-bridge",
		bridgeDir + "/hosted.json",
		"account-tiers.json",
		filepath.Join(bridgeDir, "edge-ca/ca.pem"),
		"held.123.json",
		"served.123.json",
		"taken.123.tag.work.json",
		"route-key.*",
		"proxy-ready.*",
		"switch-work.json",
		bridgeDir + "/edges/work.json",
		bridgeDir + "/sessions",
		filepath.Join(bridgeDir, "sessions"),
		filepath.Join(bridgeDir, "inference"),
		hidden,
		"unrelated.json",
	}
}
`, scanBridgeLayoutTokens, 3, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20)
}

var runtimeLayoutTokens = []string{
	".reswitch.",
	"ccmorph-private.",
	"ccmorph-session-env.",
	"ccmorph-session-end.",
	"agent-proxy.",
	"ccmorph-refresh-",
	".move.lock",
}

func isRuntimeLayoutValue(s string) bool {
	for _, tok := range runtimeLayoutTokens {
		if strings.Contains(s, tok) {
			return true
		}
	}
	return false
}

func exprUsesOwnerConst(expr ast.Expr, info *types.Info, ownerPkg string) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if c, ok := info.Uses[id].(*types.Const); ok && c.Pkg() != nil && c.Pkg().Path() == ownerPkg {
				found = true
			}
		}
		return !found
	})
	return found
}

func scanRuntimeLayoutTokens(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	const pathsPkg = guardModulePrefix + "util/paths"
	if pkg.Path() == pathsPkg || strings.Contains(pkg.Path(), "/cmd/testdata/") {
		return nil
	}
	var findings []string
	seen := map[token.Pos]bool{}
	record := func(pos token.Pos, v string) {
		if !seen[pos] {
			seen[pos] = true
			findings = append(findings, fmt.Sprintf("%s: runtime layout token %q belongs in %s", fset.PositionFor(pos, false), v, pathsPkg))
		}
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					if fn, ok := info.Uses[sel.Sel].(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == "path/filepath" && fn.Name() == "Join" {
						for _, arg := range call.Args {
							if tv, ok := info.Types[arg]; ok && tv.Value != nil && tv.Value.Kind() == constant.String && constant.StringVal(tv.Value) == "run" {
								record(arg.Pos(), "run")
							}
						}
					}
				}
			}
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil && isRuntimeLayoutValue(s) {
					record(lit.Pos(), s)
				}
				return true
			}
			if expr, ok := n.(ast.Expr); ok && !exprUsesOwnerConst(expr, info, pathsPkg) {
				if tv, ok := info.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
					if s := constant.StringVal(tv.Value); isRuntimeLayoutValue(s) {
						record(expr.Pos(), s)
					}
				}
			}
			return true
		})
	}
	return findings
}

func TestRuntimeLayoutSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanRuntimeLayoutTokens)
	assertGuardFixture(t, "other/layout.go", `package sample
import (
	"path/filepath"
	"github.com/akleizor/ccmorph/util/paths"
)
const hidden = ".re" + "switch."
func leak(state string) []string {
	return []string{
		filepath.Join(state, "run"),
		".reswitch.123",
		"ccmorph-private.",
		"ccmorph-session-env.",
		"ccmorph-session-end.",
		"agent-proxy.99",
		"ccmorph-refresh-",
		".move.lock",
		hidden,
		paths.ReswitchPrefix + "*",
		"unrelated",
	}
}
`, scanRuntimeLayoutTokens, 6, 9, 10, 11, 12, 13, 14, 15, 16, 17)
}
