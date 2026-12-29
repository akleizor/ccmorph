package main

import (
	"bytes"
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
		got[i] = s[:strings.LastIndexByte(s, ':')]
	}
	if !slices.Equal(got, want) {
		t.Fatalf("fixture findings = %v, want %v", got, want)
	}
}

func TestLivenessProbeSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanLivenessProbes)
}

func TestLivenessProbeSingleOwnerFixture(t *testing.T) {
	t.Parallel()
	assertGuardFixture(t, "pkg/signals.go", `package pkg
import ("os"; sys "syscall")
const zero = 0
var k = sys.Kill
func f(pid int,p *os.Process) {
 _ = sys.Kill(pid, 0)
 _ = sys.Kill(pid, zero)
 _ = (sys.Kill)(pid, 0x0)
 _ = sys.Kill(pid, sys.Signal(0))
 _ = sys.Kill(pid, 0+0)
 _ = p.Signal(sys.Signal(zero))
 _ = sys.Kill(pid, sys.SIGTERM)
}
func raw(pid uintptr) {
 _, _, _ = sys.Syscall(sys.SYS_KILL, pid, 0, 0)
 const trap = sys.SYS_KILL
 zero := 0
 _, _, _ = sys.Syscall6(trap, pid, uintptr(zero), 0, 0, 0, 0)
 localTrap := uintptr(trap)
 _, _, _ = sys.RawSyscall(localTrap, pid, 0, 0)
 _, _, _ = sys.RawSyscall6(trap, pid, 0, 0, 0, 0, 0)
 _, _, _ = sys.RawSyscall(trap, pid, uintptr(sys.SIGTERM), 0)
}
func local(pid int, signals chan os.Signal) {
 sig := sys.Signal(0)
 _ = sys.Kill(pid, sig)
 type signal = sys.Signal
 var implicit signal
 _ = sys.Kill(pid, implicit)
 var changed signal
 changed = sys.SIGTERM
 _ = sys.Kill(pid, changed)
 forwarded := (<-signals).(sys.Signal)
 _ = sys.Kill(pid, forwarded)
 var later sys.Signal
 later = (<-signals).(sys.Signal)
 _ = sys.Kill(pid, later)
}
`, scanLivenessProbes, 4, 6, 7, 8, 9, 10, 11, 15, 18, 20, 21, 26, 29)
	assertGuardFixtureFiles(t, fstest.MapFS{
		"pkg/defs.go": {Data: []byte(`package pkg
import "syscall"
var implicit syscall.Signal
var explicit = syscall.Signal(0)
var real syscall.Signal
func install() { real = syscall.SIGTERM }
type holder struct { implicit, explicit, real syscall.Signal }
`)},
		"pkg/use.go": {Data: []byte(`package pkg
import ("os"; "os/exec"; "syscall")
func sample(p *os.Process, cmd *exec.Cmd, sig os.Signal, ch chan os.Signal) {
 _ = syscall.Kill(p.Pid, implicit)
 _ = p.Signal(explicit)
 x := holder{explicit: syscall.Signal(0), real: syscall.SIGTERM}
 _ = syscall.Kill(p.Pid, x.implicit)
 _ = p.Signal(x.explicit)
 f := p.Signal
 _ = f(syscall.Signal(0))
 alias := f
 _ = alias(explicit)
 method := (*os.Process).Signal
 _ = method(p, implicit)
 _ = (*os.Process).Signal(p, explicit)
 _ = p.Signal(real)
 _ = f(x.real)
 _ = method(p, <-ch)
 _ = cmd.Process.Signal(sig)
}
`)},
	}, "pkg/use.go", scanLivenessProbes, 4, 5, 7, 8, 10, 12, 14, 15)
	assertGuardFixture(t, "pkg/forward.go", `package pkg
import ("os"; s "syscall")
func probe(pid int, sig s.Signal) { _ = s.Kill(pid, sig) }
func method(p *os.Process, sig os.Signal) { _ = p.Signal(sig) }
func forward(p *os.Process, sig os.Signal) { method(p, sig) }
func real(p *os.Process, sig os.Signal) { _ = p.Signal(sig) }
var tbl = [2]s.Signal{s.SIGTERM, 0}
func use(p *os.Process, ch chan os.Signal) {
 probe(p.Pid, 0)
 probe(p.Pid, s.SIGTERM)
 forward(p, s.Signal(0))
 real(p, s.SIGTERM)
 real(p, <-ch)
 sigs := []s.Signal{0, s.SIGTERM}
 _ = s.Kill(p.Pid, sigs[0])
 _ = s.Kill(p.Pid, sigs[1])
 _ = s.Kill(p.Pid, tbl[1])
 _ = s.Kill(p.Pid, tbl[0])
 lookup := map[string]s.Signal{"probe": 0, "term": s.SIGTERM}
 _ = p.Signal(lookup["probe"])
 _ = p.Signal(lookup["term"])
 _ = p.Signal((<-ch).(s.Signal))
}
`, scanLivenessProbes, 3, 4, 15, 17, 20)

	assertGuardFixture(t, "pkg/dot.go", `package pkg; import . "syscall"; var k = Kill`, scanLivenessProbes, 1)
	assertGuardFixture(t, "util/proc/ok.go", `package proc; import "syscall"; var k = syscall.Kill`, scanLivenessProbes)
}

func TestFlockSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanDirectFlock)
}

func TestFlockSingleOwnerFixture(t *testing.T) {
	t.Parallel()
	assertGuardFixture(t, "pkg/flock.go", `package pkg
import s "syscall"
var negFlock = s.Flock
func f(fd int) { _ = s.Flock(fd, 0) }
var raw = s.SYS_FLOCK
func g() { _, _, _ = s.Syscall(s.SYS_FLOCK, 0, 0, 0) }
var fcntl = s.FcntlFlock
func lock(fd uintptr, lock *s.Flock_t) { _ = s.FcntlFlock(fd, s.F_SETLK, lock) }
`, scanDirectFlock, 3, 4, 5, 6, 7, 8)
	assertGuardFixture(t, "pkg/dot.go", `package pkg
import . "syscall"
var dotFlock = Flock
func f() { _, _, _ = RawSyscall(SYS_FLOCK, 0, 0, 0) }
func ok(SYS_FLOCK int) int { return SYS_FLOCK }
`, scanDirectFlock, 3, 4)
	const rawFcntl = `package pkg
import s "syscall"
const trap = s.SYS_FCNTL
func use(fd, lock uintptr) {
 _, _, _ = s.Syscall(s.SYS_FCNTL, fd, s.F_SETLK, lock)
 _, _, _ = s.RawSyscall(trap, fd, s.F_SETLK, lock)
 local := uintptr(trap)
 _, _, _ = s.Syscall6(local, fd, s.F_SETLK, lock, 0, 0, 0)
 _, _, _ = s.RawSyscall6(local, fd, s.F_SETLK, lock, 0, 0, 0)
 _, _, _ = s.Syscall(s.SYS_GETPID, 0, 0, 0)
}
`
	assertGuardFixture(t, "pkg/raw.go", rawFcntl, scanDirectFlock, 5, 6, 8, 9)
	assertGuardFixture(t, "util/paths/ok.go", rawFcntl, scanDirectFlock)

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
	t.Parallel()
	const leafPath = guardModulePrefix + "fixture/leaf"
	fset := token.NewFileSet()
	leaf, err := parser.ParseFile(fset, "leaf.go", `package leaf
func Run(dir string, args ...string) string { return dir }
func Use(dir string) {}
func Pair(dir string) (string, bool) { return dir, true }
`, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	leafPkg, _ := guardTypeCheck(t, fset, types.Config{}, leafPath, []*ast.File{leaf})
	imp := guardBuildImporter{external: sharedFixtureImporter, checked: map[string]*types.Package{leafPath: leafPkg}}
	src := `package fixture
import ("` + leafPath + `"; "strings")
func plain(dir string, args ...string) string { return leaf.Run(dir, args...) }
type wizard struct{ dir string }
func (w *wizard) auth(dir string, args ...string) string { return leaf.Run(dir, args...) }
func (_ wizard) bare(dir string) { leaf.Use(dir) }
func bound(args ...string) string { return leaf.Run("default", args...) }
func (w wizard) withReceiver(args ...string) string { return leaf.Run(w.dir, args...) }
func standard(s string) string { return strings.TrimSpace(s) }
func reorder(a, b string) string { return leaf.Run(b, a) }
func (wizard) Run(dir string, args ...string) string { return leaf.Run(dir, args...) }
var _ interface{ Run(string, ...string) string } = wizard{}
var alias = leaf.Run
var literal = func(dir string) { leaf.Use(dir) }
func temp(dir string, args ...string) string { v := leaf.Run(dir, args...); return v }
func tuple(dir string) (string, bool) { a, b := leaf.Pair(dir); return a, b }
func modified(dir string, args ...string) string { v := leaf.Run(dir, args...); return strings.TrimSpace(v) }
var withDefault = func() { leaf.Use("default") }
var stdAlias = strings.TrimSpace
`
	got := typedGuardFixture(t, fstest.MapFS{
		"pkg/wrapper.go":      {Data: []byte(src)},
		"pkg/wrapper_test.go": {Data: []byte(`package fixture; import "` + leafPath + `"; func testOnly(s string) { leaf.Use(s) }`)},
	}, imp, func(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		return scanPureForwardingWrappers([]typedBuildPkg{{fset: fset, files: files, pkg: pkg, info: info}})
	})
	want := []string{
		"pkg/wrapper.go:3:1: example.com/fixture.plain only forwards to " + leafPath + ".Run",
		"pkg/wrapper.go:5:1: (*example.com/fixture.wizard).auth only forwards to " + leafPath + ".Run",
		"pkg/wrapper.go:6:1: (example.com/fixture.wizard).bare only forwards to " + leafPath + ".Use",
		"pkg/wrapper.go:13:5: example.com/fixture.alias only forwards to " + leafPath + ".Run",
		"pkg/wrapper.go:14:5: example.com/fixture.literal only forwards to " + leafPath + ".Use",
		"pkg/wrapper.go:15:1: example.com/fixture.temp only forwards to " + leafPath + ".Run",
		"pkg/wrapper.go:16:1: example.com/fixture.tuple only forwards to " + leafPath + ".Pair",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("fixture findings = %q, want %q", got, want)
	}

	// A verified seam is allowed only for its exact package, name and target.
	const utilPath = guardModulePrefix + "util"
	parse := func(name, src string) *ast.File {
		t.Helper()
		f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	util, _ := guardTypeCheck(t, fset, types.Config{}, utilPath, []*ast.File{parse("util.go", `package util
func IsTerminal(int) bool { return false }
`)})
	cli := []*ast.File{parse("cli.go", `package cli
import "`+utilPath+`"
var isTTY = util.IsTerminal
var other = util.IsTerminal
`)}
	pkg, info := guardTypeCheck(t, fset, types.Config{Importer: guardBuildImporter{checked: map[string]*types.Package{utilPath: util}}}, guardModulePrefix+"cli", cli)
	got = scanPureForwardingWrappers([]typedBuildPkg{{fset: fset, files: cli, pkg: pkg, info: info}})
	want = []string{"cli.go:4:5: " + guardModulePrefix + "cli.other only forwards to " + utilPath + ".IsTerminal"}
	if !slices.Equal(got, want) {
		t.Fatalf("test seam fixture findings = %q, want %q", got, want)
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
	for _, tc := range []struct {
		name, imports, lines, field string
	}{
		{"strings-splitseq-indexbyte", `"strings"`, `for line := range strings.SplitSeq(string(data), "\n")`, `_ = strings.IndexByte(line, '=')`},
		{"bytes-split-cut", `b "bytes"`, `for _, line := range b.Split(data, []byte("\n"))`, `_, _, _ = b.Cut(line, []byte("="))`},
		{"bytes-splitseq-cut", `"bytes"`, `for line := range bytes.SplitSeq(data, []byte("\n"))`, `_, _, _ = bytes.Cut(line, []byte("="))`},
		{"strings-lines-indexany", `"strings"`, `for line := range strings.Lines(string(data))`, `_ = strings.IndexAny(line, "=")`},
		{"bytes-lines-index", `"bytes"`, `for line := range bytes.Lines(data)`, `_ = bytes.Index(line, []byte("="))`},
		{"scanner-splitafter", `"bufio"; "bytes"; "strings"`, `for s := bufio.NewScanner(bytes.NewReader(data)); s.Scan();`, `_ = strings.SplitAfter(s.Text(), "=")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertGuardFixture(t, "cli/conf.go", fmt.Sprintf(`package cli
import (%s)
func parseConf(data []byte) {
	%s {
		%s
	}
}
`, tc.imports, tc.lines, tc.field), scanConfLineSplits, 5)
		})
	}
	assertGuardFixture(t, "cli/conf.go", `package cli
import ("os"; "strings"; "bufio")
func readSettings() {
	f, _ := os.Open("settings.conf")
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		_ = strings.SplitAfterN(s.Text(), "=", 2)
	}
}
`, scanConfLineSplits, 7)

	assertGuardFixture(t, "cli/conf.go", `package cli
import ("os"; "path/filepath"; "strings")
func readConf(dir, name string) {
	b, _ := os.ReadFile(filepath.Join(dir, name+".conf"))
	auditFields(string(b))
}
func auditFields(raw string) {
	for _, line := range strings.Split(raw, "\n") {
		_, _, _ = strings.Cut(line, "=")
	}
}
`, scanConfLineSplits, 9)

	assertGuardFixture(t, "cli/conf.go", `package cli
import ("os"; "strings")
var suffix = ".conf"
func filename(name string) string { return name + suffix }
func load(name string) {
	path := filename(name)
	b, _ := os.ReadFile(path)
	func() { decoder{}.decode(string(b)) }()
}
type decoder struct{}
func (d decoder) decode(raw string) { fields(raw) }
func fields(raw string) {
	for _, line := range strings.Split(raw, "\n") {
		_, _, _ = strings.Cut(line, "=")
	}
}
`, scanConfLineSplits, 14)

	// The actual pre-ParseConf pattern from agentproxy/budget.go (#1372).
	assertGuardFixture(t, "agentproxy/budget.go", `package agentproxy
import ("os"; "path/filepath"; "strings")
func readConfBudget(confDir, name string) (float64, bool) {
	b, err := os.ReadFile(filepath.Join(confDir, name+".conf"))
	if err != nil {
		return 0, false
	}
	var raw string
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && k == "monthly_budget_usd" {
			raw = v
		}
	}
	caps := strings.SplitN(raw, "=", 2)
	_ = caps
	return 0, raw != ""
}
`, scanConfLineSplits, 10, 14)
	assertGuardFixture(t, "cli/store/config_store_read.go", `package store
import "strings"
func parseStoreConf(data []byte) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			fields[k] = v
		}
	}
	return fields
}
`, scanConfLineSplits, 6)
	assertGuardFixture(t, "agentproxy/list.go", `package agentproxy
import ("os"; "path/filepath"; "strings")
func readList(path string) []string {
	b, err := os.ReadFile(filepath.Join(path, "list.conf"))
	if err != nil {
		return nil
	}
	return strings.Split(string(b), "\n")
}
func applyEnv(set []string) {
	for _, kv := range set {
		k, v, _ := strings.Cut(kv, "=")
		_, _ = k, v
	}
}
`, scanConfLineSplits)
	t.Run("audit-37-F3", testConfContentReturners)
	t.Run("audit-39-G1-open-regular", func(t *testing.T) {
		assertGuardFixture(t, "cli/conf.go", `package cli
import ("io"; "path/filepath"; "strings"; "github.com/akleizor/ccmorph/util/paths")
func settings(dir, name string) {
	f, _, _ := paths.OpenRegular(filepath.Join(dir, name+".conf"))
	defer f.Close()
	b, _ := io.ReadAll(f)
	_, _, _ = strings.Cut(string(b), "=")
}
`, scanConfLineSplits, 7)
	})
	assertGuardFixture(t, "cli/sidecar.go", `package cli
import ("os"; "path/filepath"; "strings")
func sidecar(path string) string {
	return filepath.Join(strings.TrimSuffix(path, ".conf"), "models.json")
}
func load(path string) []byte { data, _ := os.ReadFile(sidecar(path)); return data }
func applyEnv(path string, env string) { _ = load(path); _, _, _ = strings.Cut(env, "=") }
`, scanConfLineSplits)
	assertGuardFixture(t, "profile/read.go", `package profile
import "strings"
func parse(line string) (string, string, bool) { return strings.Cut(line, "=") }
`, scanConfLineSplits)
}

func testConfContentReturners(t *testing.T) {
	const header = `package cli
import ("os"; "path/filepath"; "strings"; "bufio")
var _ *bufio.Scanner
`
	const read = `b, _ := os.ReadFile(filepath.Join(dir, name+".conf")); `
	const raw = `func zzRaw(dir, name string) string { ` + read + `return string(b) }
`
	for _, tc := range []struct {
		name, source string
		lines        []int
	}{
		{"direct", raw + `func zzSettings(dir, name string) { for _, line := range strings.Split(zzRaw(dir, name), "\n") { _, _, _ = strings.Cut(line, "=") } }`, []int{5}},
		{"two-hop", raw + `func zzLoad(dir, name string) string { return zzRaw(dir, name) }
func zzSettings(dir, name string) { for _, line := range strings.Split(zzLoad(dir, name), "\n") { _, _, _ = strings.Cut(line, "=") } }`, []int{6}},
		{"caller-to-helper", raw + `func zzSettings(dir, name string) { zzFields(zzRaw(dir, name)) }
func zzFields(raw string) { for _, line := range strings.Split(raw, "\n") { _, _, _ = strings.Cut(line, "=") } }`, []int{6}},
		{"audit-38-D2-string-slice", `func zzRaw(dir, name string) []string { ` + read + `return strings.Split(string(b), "\n") }
func zzSettings(dir, name string) { for _, line := range zzRaw(dir, name) { _, _, _ = strings.Cut(line, "=") } }`, []int{5}},
		{"audit-38-D2-scanner", `func zzRaw(dir, name string) *bufio.Scanner { f, _ := os.Open(filepath.Join(dir, name+".conf")); return bufio.NewScanner(f) }
func zzSettings(dir, name string) { for s := zzRaw(dir, name); s.Scan(); { _, _, _ = strings.Cut(s.Text(), "=") } }`, []int{5}},
		{"audit-38-D2-recursive-struct", `type rawConf struct { next *rawConf; text string }
func zzRaw(dir, name string) rawConf { ` + read + `return rawConf{text: string(b)} }
func zzSettings(dir, name string) { _, _, _ = strings.Cut(zzRaw(dir, name).text, "=") }`, []int{6}},
		{"audit-38-D2-function-value", raw + `func zzSettings(dir, name string) { read := zzRaw; raw := read(dir, name); _, _, _ = strings.Cut(raw, "=") }`, []int{5}},
		{"audit-39-G1-generic-method-value", `type loader[T any] struct{}
func (loader[T]) read(dir, name string) string { ` + read + `return string(b) }
func zzSettings(dir, name string) { load := loader[int]{}.read; _, _, _ = strings.Cut(load(dir, name), "=") }`, []int{6}},
		{"audit-39-G1-generic-function", `func zzRaw[T any](dir, name string) string { ` + read + `return string(b) }
func zzSettings(dir, name string) { _, _, _ = strings.Cut(zzRaw[int](dir, name), "=") }`, []int{5}},
		{"audit-39-G1-generic-filename-method", `type loader[T any] struct{}
func (loader[T]) path(dir, name string) string { return filepath.Join(dir, name+".conf") }
func zzRaw(dir, name string) string { b, _ := os.ReadFile(loader[int]{}.path(dir, name)); return string(b) }
func zzSettings(dir, name string) { _, _, _ = strings.Cut(zzRaw(dir, name), "=") }`, []int{7}},
		{"audit-39-G1-open-file", `func zzRaw(dir, name string) *bufio.Scanner { f, _ := os.OpenFile(filepath.Join(dir, name+".conf"), os.O_RDONLY, 0); return bufio.NewScanner(f) }
func zzSettings(dir, name string) { for s := zzRaw(dir, name); s.Scan(); { _, _, _ = strings.Cut(s.Text(), "=") } }`, []int{5}},
		{"audit-38-D2-error-only", `func zzRaw(dir, name string) error { f, err := os.Open(filepath.Join(dir, name+".conf")); if err != nil { return err }; return f.Close() }
func zzSettings(dir, name, env string) { _ = zzRaw(dir, name); _, _, _ = strings.Cut(env, "=") }`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertGuardFixture(t, "cli/conf.go", header+tc.source, scanConfLineSplits, tc.lines...)
		})
	}
}

// Path operands are not user-facing diagnostic sentences.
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

// The saved host record lives under the named project's logical folder, not
// the user's Claude home. Match the actual call, not every join in pointer.go.
func projectSavedHostJoin(file string, call *ast.CallExpr, stack []ast.Node, info *types.Info) bool {
	if file != "rc/pointer.go" || len(call.Args) != 2 || guardString(call.Args[0], info) != ".claude" || guardString(call.Args[1], info) != "rc-host.json" {
		return false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || info.Selections[sel] == nil || sel.Sel.Name != "join" {
		return false
	}
	base, ok := ast.Unparen(sel.X).(*ast.CallExpr)
	if !ok || len(base.Args) != 1 {
		return false
	}
	ctor := calleeFunc(base, info)
	if ctor == nil || ctor.Pkg() == nil || ctor.Pkg() != info.Selections[sel].Obj().Pkg() || ctor.Name() != "newLogicalPath" {
		return false
	}
	for _, node := range stack {
		if fn, ok := node.(*ast.FuncDecl); ok && fn.Name.Name == "SavedHostPath" && fn.Recv == nil {
			params := info.Defs[fn.Name].(*types.Func).Signature().Params()
			id, ok := ast.Unparen(base.Args[0]).(*ast.Ident)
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
}

func TestClaudeHomeSingleOwnerFixture(t *testing.T) {
	t.Parallel()
	assertGuardFixture(t, "pkg/home.go", `package pkg
import ("os"; "path"; "path/filepath")
func bad(home string) string { return filepath.Join(home, ".claude", "plugins") }
func later(h string) string { return filepath.Join(h, "sub", ".claude") }
func cwdHome() string { cwd, _ := os.UserHomeDir(); return filepath.Join(cwd, ".claude") }
func concat(home string) string { return home + "/" + "" + ".claude" }
func separator(home string) string { return home + string(os.PathSeparator) + ".claude" }
func settings(home string) string { return home + ("/" + "settings.json") }
func between(home, prefix string) string { return home + "/" + ".claude" + "/" + prefix }
func slashJoin(h string) string { return path.Join(h, "sub", ".claude") }
var suffix = ".claude/plugins"
var direct = "/.claude"
var description = "stores state inside ~/.claude"
// A comment may mention ~/.claude/settings.json.
`, scanClaudeHomeBuild, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12)
	assertGuardFixture(t, "router/hook.go", `package router
import ("os"; "path/filepath")
func frontmatter(cwd, name string) string { return filepath.Join(cwd, ".claude") }
func other() string { cwd := os.Getenv("HOME"); return filepath.Join(cwd, ".claude") }
`, scanClaudeHomeBuild, 4)
	assertGuardFixtureFiles(t, fstest.MapFS{
		"pkg/defs.go": {Data: []byte(`package pkg
const dir = ".claude"
var pkgDir string
func setDir() { pkgDir = dir }
`)},
		"pkg/use.go": {Data: []byte(`package pkg
import ("os"; "path/filepath"; "strings")
func combine(a, b string) string { return filepath.Join(a, b) }
type builder string
func (b builder) join(elem string) string { return filepath.Join(string(b), elem) }
func sample(home string) {
 local := ".claude"
 _ = filepath.Join(home, local)
 _ = filepath.Join(home, dir)
 _ = filepath.Join(home, pkgDir)
 _ = strings.Join([]string{home, ".claude"}, "/")
 parts := []string{home, local}
 _ = strings.Join(parts, string(os.PathSeparator))
 _ = combine(home, local)
 _ = builder(home).join(pkgDir)
 _ = builder(home).join("rc-host.json")
 _ = strings.Join([]string{home, ".claudette"}, "/")
 _ = strings.Join([]string{home, ".claude"}, ", ")
}
`)},
	}, "pkg/use.go", scanClaudeHomeBuild, 8, 9, 10, 11, 13, 14, 15)
	assertGuardFixture(t, "rc/pointer.go", `package rc
import "path/filepath"
type logicalPath string
func newLogicalPath(s string) logicalPath { return logicalPath(s) }
func (p logicalPath) join(args ...string) logicalPath { return logicalPath(filepath.Join(append([]string{string(p)}, args...)...)) }
func (p logicalPath) String() string { return string(p) }
func SavedHostPath(folder string) string { return newLogicalPath(folder).join(".claude", "rc-host.json").String() }
func unrelated(home string) string { return newLogicalPath(home).join(".claude", "rc-host.json").String() }
`, scanClaudeHomeBuild, 8)
	assertGuardFixture(t, "util/paths/home.go", `package paths; var home = "/.claude"`, scanClaudeHomeBuild)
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
import ("regexp"; "strings")
func strip(s string) string { return strings.TrimSuffix(s, "[1m]") }
var model = "claude-opus[1m]"
var upper = "claude-opus[1M]"
var split = "claude-opus[" + "1m]"
var rx = regexp.MustCompile(`+"`\\[1m\\]$`"+`)
var ci = regexp.MustCompile(`+"`(?i)\\[1m\\]$`"+`)
`, scanWindowMarker, 3, 4, 5, 6, 7, 8)
	assertGuardFixture(t, "util/modelid/model.go", `package modelid; const WindowMarker = "[1m]"`, scanWindowMarker)

	modelid := types.NewPackage(windowMarkerOwner, "modelid")
	modelid.Scope().Insert(types.NewConst(token.NoPos, modelid, "WindowMarker", types.Typ[types.UntypedString], constant.MakeString("[1m]")))
	modelid.MarkComplete()
	imports := guardBuildImporter{external: sharedFixtureImporter, checked: map[string]*types.Package{windowMarkerOwner: modelid}}
	fixture := fstest.MapFS{"pkg/model.go": {Data: []byte(`package pkg
import ("strings"; "` + windowMarkerOwner + `")
var v = "model"
var _ = strings.TrimSuffix(v, modelid.WindowMarker)
const m = modelid.WindowMarker; var _ = strings.TrimSuffix(v, m)
var _ = strings.EqualFold(v[len(v)-4:], modelid.WindowMarker)
var _ = strings.Contains(v, modelid.WindowMarker)
var _ = v + modelid.WindowMarker
const folded = "" + modelid.WindowMarker
const base = "model"
var _ = base + modelid.WindowMarker
var _ = modelid.WindowMarker + v
func appendAssign(s string) string { s += modelid.WindowMarker; return s }
`)}, "pkg/dot.go": {Data: []byte(`package pkg
import . "` + windowMarkerOwner + `"
var _ = WindowMarker
var _ = v + WindowMarker
`)}}
	got := typedGuardFixture(t, fixture, imports, scanWindowMarker)
	want := []string{
		"pkg/dot.go:3:9",
		"pkg/model.go:4:31",
		"pkg/model.go:5:11", "pkg/model.go:5:63",
		"pkg/model.go:6:41",
		"pkg/model.go:7:29",
		"pkg/model.go:9:16", "pkg/model.go:9:21",
		"pkg/model.go:11:9",
		"pkg/model.go:12:9",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("imported marker fixture findings = %v, want %v", got, want)
	}
}

// scanNonTestInit flags any package-level `func init()` in non-test Go files.
// Cross-layer hooks and verbs must be wired explicitly at process entrypoints
// (e.g. in cmd/ccmorph-core/main.go), never via hidden init side effects.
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
	t.Run("dispatch-tables", testProductionDispatchTables)
	findings, err := scanCliTestOnly(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		t.Errorf("%s: keep test dispatch behind the ccmorph_test_harness tag", finding)
	}

	for _, tc := range []struct {
		name, file, source string
		want               int
	}{
		{"env-keys", "leak.go", `func leak(a string) bool { return a == "_env_keys" }`, 1},
		{"stages", "leak.go", `var stages = map[string]int{}`, 1},
		{"unknown-switch", "leak.go", `func dump(a string) { switch a { case "_dump_env_for_tests": } }`, 1},
		{"unknown-comparison", "leak.go", `func dump(a string) bool { return "_dump_env_for_tests" != a }`, 1},
		{"unknown-map-key", "leak.go", `var dispatchers = map[string]int{"_dump_env_for_tests": 0}`, 1},
		{"unknown-stage", "main.go", `func dispatch(a string) { switch a { case "--dump-env-for-tests": } }`, 1},
		{"unknown-public-verb", "main.go", `func dispatch(a string) { switch a { case "dump-env-for-tests": } }`, 1},
		{"known-public-verb", "main.go", `
var verbArity = map[string]int{"help": 1}
func dispatch(a string) { switch a { case "help", "--help": } }`, 0},
		{"known-internal-verbs", "main.go", `func dispatchInternal(a string) {
	switch a { case "_backend_env", "_models", "_menu", "_ui", "_secure", "_route_env", "_route_stop", "_env": }
}`, 0},
		{"known-verb-only-in-verb-dispatch", "verbs.go", `func verb(a string) {
	switch a { case "_slash_prompt": }
}
func auxiliaryVerb(a string) { switch a { case "_plugin_dirs": } }`, 0},
		{"misplaced-internal-verb", "main.go", `func dispatchInternal(a string) {
	switch a { case "_slash_prompt": }
}`, 1},
		{"filename-not-a-verb", "completion.go", `var completion = "_ccmorph"`, 0},
		{"stage-stub-handles-request", "stages_prod.go", `func dispatchLaunchStage() (int, bool) { return 0, true }`, 1},
		{"env-stub-calls-handler", "main_envkeys_prod.go", `func dispatchEnvKeys() (int, bool) { dump(); return 0, false }`, 1},
		{"stage-stub-must-stay-inert-anywhere", "other.go", `func dispatchLaunchStage() (int, bool) { return dump(), false }`, 1},
		{"pure-stage-stub", "stages_prod.go", `func dispatchLaunchStage() (int, bool) { return 0, false }`, 0},
		{"pure-env-stub", "main_envkeys_prod.go", `func dispatchEnvKeys() (int, bool) { return 0, false }`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "cli/" + tc.file
			fixture := fstest.MapFS{
				name: {Data: []byte("package cli\n" + tc.source)},
				"cli/harness.go": {Data: []byte(`//go:build ccmorph_test_harness

package cli

var stages = map[string]int{"_dump_env_for_tests": 0}

func dispatchEnvKeys(a string) (int, bool) { return 0, a == "_env_keys" }
`)},
			}
			got, err := scanCliTestOnly(fixture)
			if err != nil || len(got) != tc.want || tc.want > 0 && !strings.HasPrefix(got[0], name+":") {
				t.Fatalf("findings = %v, err = %v; want %d at %s", got, err, tc.want, name)
			}
		})
	}
}

func testProductionDispatchTables(t *testing.T) {
	type mutant struct{ name, source, want string }
	const coreMap = "var commands = map[string]int{\"cli\": 0}\n"
	const coreMain = "\nfunc main() { os.Exit(dispatchMain(os.Args)) }"
	const testCommand = `"dump-env-for-tests"`
	for _, surface := range []struct {
		path, source string
		mutants      []mutant
		scan         func(*ast.File, func(token.Pos, string))
	}{
		{"cli/verbs.go", `package cli
func (flow *verbCLI) auxiliaryVerb(verb string) int {
	%s
	return 0
}
`, []mutant{
			{"audit-37-F4-switch", `switch verb { case "quota": case "dump-env-for-tests": }`, testCommand},
			{"audit-37-F4-comparison", `if verb == "dump-env-for-tests" { return 0 }`, testCommand},
			{"audit-39-G2-aliased-verb", `word := verb; if word == "dump-env-for-tests" { return 0 }`, testCommand},
			{"audit-39-G2-nonliteral-case", `switch verb { case hiddenVerb: }`, `unlisted direct CLI verb ""`},
		}, scanDirectCliVerbs},
		{"cmd/ccmorph-core/main.go", `package main
import "os"
%s
`, []mutant{
			{"audit-37-F4-map", `var commands = map[string]int{"cli": 0, "dump-env-for-tests": 0}
func dispatchMain(argv []string) int { return 0 }` + coreMain, testCommand},
			{"audit-37-F4-switch", coreMap + `func dispatchMain(argv []string) int { switch argv[1] { case "--version": case "dump-env-for-tests": }; return 0 }` + coreMain, testCommand},
			{"audit-37-F4-comparison", coreMap + `func dispatchMain(argv []string) int { if argv[1] == "dump-env-for-tests" { return 1 }; return 0 }` + coreMain, testCommand},
			{"audit-39-G2-aliased-command", coreMap + `func dispatchMain(argv []string) int { if word := argv[1]; word == "dump-env-for-tests" { return 1 }; return 0 }` + coreMain, testCommand},
			{"audit-39-G2-argv-zero-switch", coreMap + `func dispatchMain(argv []string) int { switch argv[0] { case "ccmorph-rc": case "--version": }; return 0 }` + coreMain, `"--version"`},
			{"audit-38-D3-program-switch", `import "path/filepath"
` + coreMap + `func dispatchMain(argv []string) int { switch filepath.Base(argv[0]) { case "ccmorph": case "dump-env-for-tests": }; return 0 }` + coreMain, testCommand},
			{"audit-38-D3-program-comparison", `import "path/filepath"
` + coreMap + `func dispatchMain(argv []string) int { if "dump-env-for-tests" != filepath.Base(argv[0]) { return 1 }; return 0 }` + coreMain, testCommand},
			{"audit-38-D3-argv-zero-comparison", coreMap + `func dispatchMain(argv []string) int { if argv[0] == "dump-env-for-tests" { return 1 }; return 0 }` + coreMain, testCommand},
			{"audit-38-D3-unknown-switch", coreMap + `func dispatchMain(argv []string) int { switch argv[2] { case "dump-env-for-tests": }; return 0 }` + coreMain, testCommand},
			{"audit-38-D3-main-branch", coreMap + `func dispatchMain(argv []string) int { return 0 }
func main() { if os.Args[1] == "dump-env-for-tests" { return }; os.Exit(dispatchMain(os.Args)) }`, "main must only exit with the result of dispatchMain"},
		}, scanCoreCommands},
	} {
		t.Run(surface.path, func(t *testing.T) {
			findings, err := scanProductionDispatch(os.DirFS(repoRoot(t)), surface.path, surface.scan)
			if err != nil {
				t.Fatal(err)
			}
			for _, finding := range findings {
				t.Errorf("%s: keep test dispatch behind the ccmorph_test_harness tag", finding)
			}
			for _, mutant := range surface.mutants {
				t.Run(mutant.name, func(t *testing.T) {
					fixture := fstest.MapFS{surface.path: {Data: []byte(fmt.Sprintf(surface.source, mutant.source))}}
					findings, err := scanProductionDispatch(fixture, surface.path, surface.scan)
					if err != nil || len(findings) != 1 || !strings.HasSuffix(findings[0], mutant.want) {
						t.Fatalf("mutation findings = %v, err = %v; want one finding ending in %q", findings, err, mutant.want)
					}
				})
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
	t.Parallel()
	fixture := fstest.MapFS{
		"pkg/hooks.go": {Data: []byte(`package sample
var empty = func() {}
var uninitialized func()
type callback func()
var explicit callback = nil
var wired callback = nil
var defaultHook = func(s string) int { return len(s) }
var bare = func() { return }
var nilResult = func() error { return nil }
var zeroResults = func() (int, bool, string) { return 0, false, "" }
var nilAssignment func()
func init2() { nilAssignment = callback(nil) }
type cfg struct { hook, optional, assigned, positional, noop func(); reset func() }
func run(c cfg) { c.hook(); c.optional(); c.assigned(); c.positional(); c.noop(); c.reset() }
func setupProd(c *cfg, fn func()) {
 c.assigned = fn
 c.reset = nil
 _ = cfg{optional: fn, noop: func() { return }}
 _ = cfg{nil, nil, nil, fn, nil, fn}
}
func localOnly() { var empty = func() {}; empty() }
type copied struct{ self, first, second, wired, copyOfWired func() }
func copyHooks(c *copied, fn func()) {
 c.self = c.self
 c.first = c.second
 local := c.first
 c.second = local
 c.wired = fn
 c.copyOfWired = c.wired
 c.copyOfWired()
}
type hookTable map[string]callback
var emptyMap = hookTable{}
var nilMap = hookTable{"nil": callback(nil)}
var PublicMap = hookTable{"real": realHook}
var staticMap = hookTable{"real": realHook}
var wiredMap = make(hookTable)
func realHook() { println(1) }
func wireMap() { wiredMap["real"] = realHook }
`)},
		"pkg/wire.go":       {Data: []byte(`package sample; func wire(fn callback) { wired = fn }`)},
		"pkg/hooks_test.go": {Data: []byte(`package sample; func setup() { empty = func() {}; uninitialized = empty; explicit = empty; _ = cfg{hook: func() { println(1) }} }`)},
	}
	got := typedGuardFixture(t, fixture, nil, scanEmptyProductionHookVars)
	want := []string{"pkg/hooks.go:10:5", "pkg/hooks.go:11:5", "pkg/hooks.go:13:19", "pkg/hooks.go:13:57",
		"pkg/hooks.go:22:21", "pkg/hooks.go:22:27", "pkg/hooks.go:22:34", "pkg/hooks.go:2:5",
		"pkg/hooks.go:33:5", "pkg/hooks.go:34:5", "pkg/hooks.go:35:5", "pkg/hooks.go:3:5", "pkg/hooks.go:5:5", "pkg/hooks.go:8:5", "pkg/hooks.go:9:5"}
	if !slices.Equal(got, want) {
		t.Fatalf("fixture findings = %v, want %v", got, want)
	}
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
	const shim = "  shim:\n    mayDependOn:"
	for _, tc := range []struct{ name, before, after, field string }{
		{"shim-canUseVendors", shim, "  shim:\n    canUseVendors: [httpproxy]\n    mayDependOn:", "deps.shim.canUseVendors"},
		{"shim-canUse", shim, "  shim:\n    canUse: [httpproxy]\n    mayDependOn:", "deps.shim.canUse"},
		{"exclude-ui", "  - .claude\n", "  - .claude\n  - cli/ui\n", "exclude ="},
		{"exclude-shim", "  - .claude\n", "  - .claude\n  - shim\n", "exclude ="},
		{"missing-exclude", "  - .claude\n", "", "exclude ="},
		{"extra-file-pattern", "excludeFiles:\n  - '^.*_test\\.go$'\n", "excludeFiles:\n  - '^.*_test\\.go$'\n  - '^runtime\\.go$'\n", "excludeFiles ="},
		{"extra-vendor", "deps:\n", "  extra:\n    in: example.com/extra\ndeps:\n", "vendors.extra"},
		{"widened-vendor-pattern", "    in: golang.org/x/net/http/httpproxy\n", "    in: [golang.org/x/net/http/httpproxy, example.com/extra]\n", "vendors.httpproxy.in"},
		{"global-vendor-grant", "depOnAnyVendor: false", "depOnAnyVendor: true", "allow.depOnAnyVendor"},
		{"extra-allow-key", "depOnAnyVendor: false\n", "depOnAnyVendor: false\n  depOnAnyProject: true\n", "allow.depOnAnyProject"},
		{"extra-root-key", "version: 3\n", "version: 3\ndepOnAnyProject: true\n", "depOnAnyProject"},
		{"anyVendorDeps", shim, "  shim:\n    anyVendorDeps: true\n    mayDependOn:", "deps.shim.anyVendorDeps"},
		{"anyProjectDeps", shim, "  shim:\n    anyProjectDeps: true\n    mayDependOn:", "deps.shim.anyProjectDeps"},
		{"component-exclude", shim, "  shim:\n    exclude: [shim]\n    mayDependOn:", "deps.shim.exclude"},
		{"missing-netroute-grant", "    canUse: [httpproxy]\n", "", "deps.netroute.canUse"},
		{"widened-netroute-grant", "    canUse: [httpproxy]\n", "    canUse: [httpproxy, extra]\n", "deps.netroute.canUse"},
	} {
		t.Run("audit-23-defect-3/"+tc.name, func(t *testing.T) {
			mutated := strings.Replace(src, tc.before, tc.after, 1)
			if mutated == src {
				t.Fatalf("mutation anchor not found: %q", tc.before)
			}
			issues := checkArchLintPolicy(mutated)
			if !strings.Contains(strings.Join(issues, "\n"), tc.field) {
				t.Errorf("violations = %v, want a violation for %s", issues, tc.field)
			}
		})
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

	// Self-test: a minimal spec passes, and adding one unused grant is caught.
	synthetic := fstest.MapFS{
		"leaf/a.go": {Data: []byte("package leaf\n")},
		"util/u.go": {Data: []byte("package util\nimport _ \"example.com/m/leaf\"\n")},
		"shim/s.go": {Data: []byte("package shim\nimport _ \"example.com/m/leaf\"\n")},
	}
	minimalSpec := `version: 3
components:
  leaf:
    in: leaf
  util:
    in: util
  shim:
    in: shim
deps:
  leaf:
    mayDependOn: []
  util:
    mayDependOn: [leaf]
  shim:
    mayDependOn: [leaf]
`
	if got, err := scanUnusedArchLintGrants(synthetic, "example.com/m/", minimalSpec); err != nil || len(got) != 0 {
		t.Fatalf("minimal self-test = (%v, %v), want empty", got, err)
	}
	bloatedSpec := strings.Replace(minimalSpec, "  shim:\n    mayDependOn: [leaf]", "  shim:\n    mayDependOn: [leaf, util]", 1)
	got, err := scanUnusedArchLintGrants(synthetic, "example.com/m/", bloatedSpec)
	if err != nil {
		t.Fatalf("bloated self-test err: %v", err)
	}
	if !slices.Equal(got, []string{"shim -> util"}) {
		t.Fatalf("bloated self-test = %v, want [shim -> util]", got)
	}
}

// walkTypedPackages uses the Go tool's build selection and export data rather
// than reimplementing module resolution, build tags, or the standard importer.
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

func TestExternalHTTPTransportsUseExtraCAs(t *testing.T) {
	t.Parallel()
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range builds {
		for _, finding := range scanExternalHTTPTransports(b.pkgs) {
			t.Errorf("%s: %s", b.label(), finding)
		}
	}
}

type httpTrustExpr struct {
	ast.Expr
	*typedBuildPkg
}

type httpTrustSlot struct{ base, field *types.Var }

type httpTrustWrite struct {
	value httpTrustExpr
	node  ast.Node
}

type httpTrustParam struct {
	owner ast.Node
	index int
}

// Follow typed assignments and direct production callers, not the spelling of
// an argument or field. Trace inputs used as TLS configs and transports.
type httpTrustFlow struct {
	parents  map[ast.Node]ast.Node
	writes   map[httpTrustSlot][]httpTrustWrite
	fields   map[*types.Var][]httpTrustWrite
	params   map[*types.Var]httpTrustParam
	calls    map[ast.Node][]httpTrustExpr
	uses     map[*types.Var][]ast.Node
	returns  map[*types.Func][]httpTrustExpr
	findings map[string]bool
}

func scanExternalHTTPTransports(pkgs []typedBuildPkg) []string {
	g := httpTrustFlow{
		parents: map[ast.Node]ast.Node{}, writes: map[httpTrustSlot][]httpTrustWrite{},
		fields: map[*types.Var][]httpTrustWrite{}, params: map[*types.Var]httpTrustParam{},
		calls: map[ast.Node][]httpTrustExpr{}, uses: map[*types.Var][]ast.Node{}, returns: map[*types.Func][]httpTrustExpr{}, findings: map[string]bool{},
	}
	funcs := map[*types.Func]ast.Node{}
	literals := map[*types.Var]*ast.FuncLit{}
	var calls, indirect []httpTrustExpr
	for i := range pkgs {
		p := &pkgs[i]
		for _, f := range p.files {
			ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
				if len(stack) > 0 {
					g.parents[n] = stack[len(stack)-1]
				}
				bind := func(lhs, rhs ast.Expr) {
					slot := httpSlot(lhs, p.info)
					w := httpTrustWrite{httpTrustExpr{rhs, p}, n}
					if slot.base != nil {
						g.writes[slot] = append(g.writes[slot], w)
					}
					if slot.field != nil {
						g.fields[slot.field] = append(g.fields[slot.field], w)
					}
					if lit, ok := rhs.(*ast.FuncLit); ok && slot.base != nil && slot.field == nil {
						literals[slot.base] = lit
					}
				}
				switch n := n.(type) {
				case *ast.FuncDecl:
					fn := p.info.Defs[n.Name].(*types.Func)
					funcs[fn.Origin()] = n
					g.bindParams(n, fn.Type().(*types.Signature))
				case *ast.FuncLit:
					g.bindParams(n, p.info.TypeOf(n).(*types.Signature))
				case *ast.CallExpr:
					calls = append(calls, httpTrustExpr{n, p})
				case *ast.Ident:
					if _, ok := p.info.Uses[n].(*types.Func); ok && !directCallOperand(n, stack) {
						indirect = append(indirect, httpTrustExpr{n, p})
					}
					if v, ok := p.info.Uses[n].(*types.Var); ok && !v.IsField() &&
						(isNamedGoType(v.Type(), "net/http", "Transport") || isHTTPTransportPtr(v.Type()) ||
							isReverseProxy(v.Type()) || isPointerToNamed(v.Type(), "net/http/httputil", "ReverseProxy")) {
						g.uses[v.Origin()] = append(g.uses[v.Origin()], n)
					}
				case *ast.ReturnStmt:
					for j := len(stack) - 1; j >= 0; j-- {
						switch fn := stack[j].(type) {
						case *ast.FuncDecl:
							obj := p.info.Defs[fn.Name].(*types.Func).Origin()
							g.returns[obj] = append(g.returns[obj], httpTrustExpr{httpExprAt(n.Results, 0), p})
						case *ast.FuncLit:
						default:
							continue
						}
						break
					}
				case *ast.AssignStmt:
					for i, lhs := range n.Lhs {
						bind(lhs, httpExprAt(n.Rhs, i))
					}
				case *ast.ValueSpec:
					for i, lhs := range n.Names {
						bind(lhs, httpExprAt(n.Values, i))
					}
				case *ast.CompositeLit:
					if st, ok := p.info.TypeOf(n).Underlying().(*types.Struct); ok {
						for field := range st.Fields() {
							// Receiver fields that carry TLS options are resolved from
							// all their constructors, including omitted fields.
							if !httpHasTLSField(field.Type()) {
								continue
							}
							w := httpTrustWrite{httpTrustExpr{httpLiteralField(n, field.Name(), p.info), p}, n}
							g.fields[field.Origin()] = append(g.fields[field.Origin()], w)
						}
					}
				}
				return true
			})
		}
	}
	for _, e := range calls {
		call := e.Expr.(*ast.CallExpr)
		var owner ast.Node
		if fn := calleeFunc(call, e.info); fn != nil {
			owner = funcs[fn.Origin()]
		} else if lit, ok := ast.Unparen(call.Fun).(*ast.FuncLit); ok {
			owner = lit
		} else if lit := literals[guardVar(call.Fun, e.info)]; lit != nil {
			owner = lit
		}
		if owner != nil {
			g.calls[owner] = append(g.calls[owner], e)
		}
	}
	for _, e := range indirect {
		fn := e.info.Uses[e.Expr.(*ast.Ident)].(*types.Func)
		if owner := funcs[fn.Origin()]; owner != nil {
			g.calls[owner] = append(g.calls[owner], e)
		}
	}
	for i := range pkgs {
		p := &pkgs[i]
		for _, f := range p.files {
			source := httpSource(p, f.Pos())
			ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
				problem := g.check(n, p, source, stack)
				if problem != "" {
					g.report(p, n.Pos(), problem)
				}
				return true
			})
		}
	}
	var findings []string
	for finding := range g.findings {
		findings = append(findings, finding)
	}
	slices.Sort(findings)
	return findings
}

func containsByValueHTTPDefaultType(t types.Type, seen map[types.Type]bool) (string, bool) {
	if t == nil || seen[t] {
		return "", false
	}
	seen[t] = true
	switch t := t.(type) {
	case *types.Named:
		obj := t.Obj()
		if pkg := obj.Pkg(); pkg != nil {
			switch {
			case pkg.Path() == "net/http" && (obj.Name() == "Client" || obj.Name() == "Transport"):
				return "http." + obj.Name(), true
			case pkg.Path() == "net/http/httputil" && obj.Name() == "ReverseProxy":
				return "httputil.ReverseProxy", true
			}
		}
		return containsByValueHTTPDefaultType(t.Underlying(), seen)
	case *types.Alias:
		return containsByValueHTTPDefaultType(types.Unalias(t), seen)
	case *types.Array:
		return containsByValueHTTPDefaultType(t.Elem(), seen)
	case *types.Slice:
		return containsByValueHTTPDefaultType(t.Elem(), seen)
	case *types.Chan:
		return containsByValueHTTPDefaultType(t.Elem(), seen)
	case *types.Map:
		if name, ok := containsByValueHTTPDefaultType(t.Key(), seen); ok {
			return name, true
		}
		return containsByValueHTTPDefaultType(t.Elem(), seen)
	case *types.Struct:
		// A definition such as type client http.Client loses the original
		// named type. Its underlying struct still has the original field owners.
		if t.NumFields() != 0 {
			pkg := t.Field(0).Pkg()
			if pkg != nil {
				var names []string
				switch pkg.Path() {
				case "net/http":
					names = []string{"Client", "Transport"}
				case "net/http/httputil":
					names = []string{"ReverseProxy"}
				}
				for _, name := range names {
					if obj := pkg.Scope().Lookup(name); obj != nil && types.Identical(t, obj.Type().Underlying()) {
						return pkg.Name() + "." + name, true
					}
				}
			}
		}
		for i := range t.NumFields() {
			if name, ok := containsByValueHTTPDefaultType(t.Field(i).Type(), seen); ok {
				return name, true
			}
		}
	case *types.Pointer:
		// Zero-value pointers do not allocate HTTP defaults.
		return "", false
	}
	return "", false
}

func byValueHTTPDefaultProblem(t types.Type) string {
	if name, ok := containsByValueHTTPDefaultType(t, make(map[types.Type]bool)); ok {
		return "embeds default TLS roots via by-value " + name
	}
	return ""
}

func (g *httpTrustFlow) check(n ast.Node, p *typedBuildPkg, source string, stack []ast.Node) string {
	const tlsRequired = "http.Transport must set TLSClientConfig from netroute.ExtraCAs or netroute.ExtraCAsFrom"
	const clientRequired = "http.Client must set Transport from a verified TLS or loopback/Unix source"
	const proxyRequired = "httputil.ReverseProxy must set Transport from a verified TLS or loopback/Unix source before use"
	switch n := n.(type) {
	case *ast.StructType:
		for _, field := range n.Fields.List {
			if problem := byValueHTTPDefaultProblem(p.info.TypeOf(field.Type)); problem != "" {
				g.report(p, field.Pos(), problem)
			}
		}
	case *ast.FuncType:
		if n.Results != nil {
			for _, result := range n.Results.List {
				if problem := byValueHTTPDefaultProblem(p.info.TypeOf(result.Type)); problem != "" {
					g.report(p, result.Pos(), problem)
				}
			}
		}
	case *ast.TypeSpec:
		// Inline struct declarations are reported at their fields.
		if _, inline := ast.Unparen(n.Type).(*ast.StructType); !inline {
			return byValueHTTPDefaultProblem(p.info.TypeOf(n.Type))
		}
	case *ast.AssignStmt:
		for i, lhs := range n.Lhs {
			field := httpSlot(lhs, p.info).field
			if field == nil || field.Name() != "Transport" || field.Pkg() == nil {
				continue
			}
			switch field.Pkg().Path() {
			case "net/http":
				if !localHTTPTransport(source, stack) && !g.trustsTransport(httpTrustExpr{httpExprAt(n.Rhs, i), p}, nil) {
					return clientRequired
				}
			case "net/http/httputil":
				if !g.trustsTransport(httpTrustExpr{httpExprAt(n.Rhs, i), p}, nil) {
					return proxyRequired
				}
			}
		}
	case *ast.Ident:
		if guardMember(n, p.info, "net/http/httputil") == "NewSingleHostReverseProxy" && !directCallOperand(n, stack) {
			return proxyRequired
		}
		switch symbol := guardMember(n, p.info, "net/http"); symbol {
		case "Get", "Post", "PostForm", "Head", "DefaultClient":
			return "http." + symbol + " uses the default TLS roots"
		case "DefaultTransport":
			clone := g.defaultTransportClone(n, p.info)
			if clone == nil || !g.initializesTransport(g.assignedLocal(clone, p.info), g.parentExpr(clone), p, false) {
				return "http.DefaultTransport must be cloned into a local with TLSClientConfig from netroute.ExtraCAs or netroute.ExtraCAsFrom"
			}
		}
	case *ast.CompositeLit:
		typ := p.info.TypeOf(n)
		if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
			typ = ptr.Elem()
		}
		switch {
		case isReverseProxy(typ):
			transport := httpLiteralField(n, "Transport", p.info)
			if !g.trustsTransport(httpTrustExpr{transport, p}, nil) &&
				(transport != nil || !g.initializesReverseProxy(g.assignedLocal(n, p.info), g.parentExpr(g.addressExpr(n)), p)) {
				return proxyRequired
			}
		case isNamedGoType(typ, "net/http", "Client"):
			if !localHTTPTransport(source, stack) && !g.trustsTransport(httpTrustExpr{httpLiteralField(n, "Transport", p.info), p}, nil) {
				return clientRequired
			}
		case isNamedGoType(typ, "net/http", "Transport"):
			if !localHTTPTransport(source, stack) && !g.trusts(httpTrustExpr{httpLiteralField(n, "TLSClientConfig", p.info), p}, nil, nil) {
				return tlsRequired
			}
		default:
			return byValueHTTPDefaultProblem(typ)
		}
	case *ast.CallExpr:
		id := guardIdent(n.Fun)
		var allocation string
		var typ types.Type
		if b, ok := p.info.Uses[id].(*types.Builtin); ok && len(n.Args) > 0 {
			switch b.Name() {
			case "new", "make":
				allocation = b.Name()
				typ = p.info.TypeOf(n.Args[0])
			}
		}
		if guardMember(id, p.info, "net/http/httputil") == "NewSingleHostReverseProxy" || (allocation == "new" && isReverseProxy(typ)) {
			if !g.initializesReverseProxy(g.assignedLocal(n, p.info), g.parentExpr(n), p) {
				return proxyRequired
			}
			break
		}
		if allocation == "new" {
			for _, name := range []string{"Client", "Transport"} {
				if isNamedGoType(typ, "net/http", name) {
					if !localHTTPTransport(source, stack) {
						return "new(http." + name + ") uses the default TLS roots"
					}
					return ""
				}
			}
		}
		if allocation != "" {
			return byValueHTTPDefaultProblem(typ)
		}
	case *ast.ValueSpec:
		if len(n.Values) == 0 && n.Type != nil {
			typ := p.info.TypeOf(n.Type)
			if isReverseProxy(typ) {
				for _, id := range n.Names {
					if !g.initializesReverseProxy(guardVar(id, p.info), n, p) {
						return proxyRequired
					}
				}
			}
			if localHTTPTransport(source, stack) {
				break
			}
			if isNamedGoType(typ, "net/http", "Client") {
				return "zero-value http.Client uses the default TLS roots"
			}
			if isNamedGoType(typ, "net/http", "Transport") {
				for _, id := range n.Names {
					if !g.initializesTransport(guardVar(id, p.info), n, p, true) {
						return tlsRequired
					}
				}
			}
			if !isReverseProxy(typ) && !isNamedGoType(typ, "net/http", "Transport") {
				return byValueHTTPDefaultProblem(typ)
			}
		}
	}
	return ""
}

func (g *httpTrustFlow) report(p *typedBuildPkg, pos token.Pos, problem string) {
	loc := p.fset.Position(pos)
	g.findings[fmt.Sprintf("%s:%d: %s", loc.Filename, loc.Line, problem)] = true
}

func (g *httpTrustFlow) bindParams(owner ast.Node, sig *types.Signature) {
	for i := 0; i < sig.Params().Len(); i++ {
		p := sig.Params().At(i)
		g.params[p.Origin()] = httpTrustParam{owner, i}
	}
}

func httpExprAt(exprs []ast.Expr, i int) ast.Expr {
	if i < len(exprs) {
		return exprs[i]
	}
	return nil
}

func httpSlot(e ast.Expr, info *types.Info) httpTrustSlot {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return httpTrustSlot{base: guardVar(e, info)}
	case *ast.SelectorExpr:
		return httpTrustSlot{base: guardVar(e.X, info), field: guardVar(e, info)}
	}
	return httpTrustSlot{}
}

func isNamedGoType(typ types.Type, pkgPath, name string) bool {
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkgPath && named.Obj().Name() == name
}

func isHTTPTransportPtr(t types.Type) bool {
	return isPointerToNamed(t, "net/http", "Transport")
}

func isTLSConfigPtr(t types.Type) bool {
	return isPointerToNamed(t, "crypto/tls", "Config")
}

func isPointerToNamed(t types.Type, pkg, name string) bool {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	return ok && isNamedGoType(ptr.Elem(), pkg, name)
}

func httpHasTLSField(t types.Type) bool {
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for f := range st.Fields() {
		if isTLSConfigPtr(f.Type()) {
			return true
		}
	}
	return false
}

func httpLiteralField(lit *ast.CompositeLit, name string, info *types.Info) ast.Expr {
	var value ast.Expr
	visitStructLiteral(lit, info, func(field *types.Var, expr ast.Expr) {
		if field.Name() == name {
			value = expr
		}
	})
	return value
}

func (g *httpTrustFlow) defaultTransportClone(id *ast.Ident, info *types.Info) *ast.CallExpr {
	var ref ast.Expr = id
	if sel, ok := g.parents[id].(*ast.SelectorExpr); ok && sel.Sel == id {
		ref = sel
	}
	assert, ok := g.parentExpr(ref).(*ast.TypeAssertExpr)
	if !ok || !isHTTPTransportPtr(info.TypeOf(assert)) {
		return nil
	}
	sel, ok := g.parentExpr(assert).(*ast.SelectorExpr)
	if !ok || ast.Unparen(sel.X) != assert {
		return nil
	}
	call, ok := g.parentExpr(sel).(*ast.CallExpr)
	if !ok || ast.Unparen(call.Fun) != sel || !httpCloneCall(call, info, "net/http", "Transport") {
		return nil
	}
	return call
}

func httpCloneCall(call *ast.CallExpr, info *types.Info, pkg, name string) bool {
	fn := calleeFunc(call, info)
	return fn != nil && fn.Name() == "Clone" && fn.Pkg() != nil && fn.Pkg().Path() == pkg &&
		fn.Type().(*types.Signature).Recv() != nil && len(call.Args) == 0 &&
		isPointerToNamed(fn.Type().(*types.Signature).Recv().Type(), pkg, name)
}

func (g *httpTrustFlow) parentExpr(e ast.Expr) ast.Node {
	for {
		p := g.parents[e]
		paren, ok := p.(*ast.ParenExpr)
		if !ok {
			return p
		}
		e = paren
	}
}

func (g *httpTrustFlow) assignedLocal(expr ast.Expr, info *types.Info) *types.Var {
	expr = g.addressExpr(expr)
	switch p := g.parentExpr(expr).(type) {
	case *ast.AssignStmt:
		for i, rhs := range p.Rhs {
			if ast.Unparen(rhs) == expr && len(p.Lhs) == len(p.Rhs) {
				if id, ok := p.Lhs[i].(*ast.Ident); ok {
					return guardVar(id, info)
				}
			}
		}
	case *ast.ValueSpec:
		for i, rhs := range p.Values {
			if ast.Unparen(rhs) == expr && len(p.Names) == len(p.Values) {
				return guardVar(p.Names[i], info)
			}
		}
	}
	return nil
}

func (g *httpTrustFlow) addressExpr(e ast.Expr) ast.Expr {
	if addr, ok := g.parentExpr(e).(*ast.UnaryExpr); ok && addr.Op == token.AND {
		return addr
	}
	return e
}

func isReverseProxy(t types.Type) bool {
	return isNamedGoType(t, "net/http/httputil", "ReverseProxy")
}

func (g *httpTrustFlow) initializesReverseProxy(v *types.Var, init ast.Node, p *typedBuildPkg) bool {
	if v == nil || g.httpBlock(init) == nil || len(g.writes[httpTrustSlot{base: v}]) != 1 {
		return false
	}
	field, _, _ := types.LookupFieldOrMethod(v.Type(), true, p.pkg, "Transport")
	var ready ast.Node
	for _, w := range g.writes[httpTrustSlot{v, field.(*types.Var).Origin()}] {
		if w.node.Pos() >= init.End() && g.httpBlock(w.node) == g.httpBlock(init) && g.trustsTransport(w.value, nil) {
			ready = w.node
			break
		}
	}
	if ready == nil {
		return false
	}
	for _, use := range g.uses[v] {
		if use.Pos() < init.End() || g.dominates(ready, use) {
			continue
		}
		if sel, ok := g.parentExpr(use.(*ast.Ident)).(*ast.SelectorExpr); ok {
			if a, ok := g.parentExpr(sel).(*ast.AssignStmt); ok && a.Tok == token.ASSIGN && slices.Contains(a.Lhs, ast.Expr(sel)) {
				continue
			}
		}
		return false
	}
	return true
}

func httpSource(p *typedBuildPkg, pos token.Pos) string {
	return strings.TrimPrefix(p.pkg.Path(), guardModulePrefix) + "/" + filepath.Base(p.fset.Position(pos).Filename)
}

// These decorators delegate to the named field, not a default HTTP transport.
func httpTransportDelegate(typ types.Type) string {
	switch {
	case isNamedGoType(typ, guardModulePrefix+"agentproxy", "failClosed"):
		return "Transport"
	case isNamedGoType(typ, guardModulePrefix+"agentproxy", "originRetry"),
		isNamedGoType(typ, guardModulePrefix+"agentproxy", "quotaFallback"):
		return "idleTransport"
	default:
		return ""
	}
}

func (g *httpTrustFlow) trustsTransport(e httpTrustExpr, visiting map[ast.Expr]bool) bool {
	if e.Expr == nil || e.info.Types[e.Expr].IsNil() {
		return false
	}
	expr := ast.Unparen(e.Expr)
	if visiting[expr] {
		return false
	}
	if visiting == nil {
		visiting = map[ast.Expr]bool{}
	}
	visiting[expr] = true
	defer delete(visiting, expr)
	with := func(expr ast.Expr) httpTrustExpr { return httpTrustExpr{expr, e.typedBuildPkg} }
	switch x := expr.(type) {
	case *ast.UnaryExpr:
		return x.Op == token.AND && g.trustsTransport(with(x.X), visiting)
	case *ast.CompositeLit:
		typ := e.info.TypeOf(x)
		if field := httpTransportDelegate(typ); field != "" {
			return g.trustsTransport(with(httpLiteralField(x, field, e.info)), visiting)
		}
		if !isNamedGoType(typ, "net/http", "Transport") && !isHTTPTransportPtr(typ) {
			return false
		}
		var stack []ast.Node
		for n := g.parents[x]; n != nil; n = g.parents[n] {
			stack = append(stack, n)
		}
		slices.Reverse(stack)
		return localHTTPTransport(httpSource(e.typedBuildPkg, x.Pos()), stack) ||
			g.trusts(with(httpLiteralField(x, "TLSClientConfig", e.info)), nil, nil)
	case *ast.CallExpr:
		if len(x.Args) == 1 && e.info.Types[x.Fun].IsType() && types.IsInterface(e.info.TypeOf(x)) {
			return g.trustsTransport(with(x.Args[0]), visiting)
		}
		if httpCloneCall(x, e.info, "net/http", "Transport") {
			base := ast.Unparen(x.Fun).(*ast.SelectorExpr).X
			if a, ok := ast.Unparen(base).(*ast.TypeAssertExpr); ok && guardMember(guardIdent(a.X), e.info, "net/http") == "DefaultTransport" {
				return g.initializesTransport(g.assignedLocal(x, e.info), g.parentExpr(x), e.typedBuildPkg, false)
			}
			return g.trustsTransport(with(base), visiting)
		}
		if fn := calleeFunc(x, e.info); fn != nil && fn.Signature().Results().Len() == 1 {
			return g.allTrustedTransports(g.returns[fn.Origin()], visiting)
		}
	case *ast.Ident, *ast.SelectorExpr:
		v := guardVar(expr, e.info)
		if v == nil {
			return false
		}
		slot := httpSlot(expr, e.info)
		if slot.field != nil && !slot.field.IsField() {
			slot = httpTrustSlot{base: v}
		}
		writes := g.writes[slot]
		if len(writes) != 0 {
			// Quota's override is swapped by tests only; production never enters
			// the non-nil branch. Do not treat an actual write as a test seam.
			if v.Pkg() != nil && v.Pkg().Path() == guardModulePrefix+"quota" &&
				v.Pkg().Scope().Lookup("transport") == v && len(writes) == 1 && writes[0].value.Expr == nil {
				return g.inNonNilBranch(expr, v, e.info)
			}
			return g.trustsTransportWrites(e, v, writes, visiting)
		}
		if param, ok := g.params[v]; ok {
			var args []httpTrustExpr
			for _, caller := range g.calls[param.owner] {
				call, ok := caller.Expr.(*ast.CallExpr)
				if !ok {
					return false
				}
				i := param.index
				if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
					if method := caller.info.Selections[sel]; method != nil && method.Kind() == types.MethodExpr {
						i++
					}
				}
				args = append(args, httpTrustExpr{httpExprAt(call.Args, i), caller.typedBuildPkg})
			}
			return g.allTrustedTransports(args, visiting)
		}
	}
	return false
}

func (g *httpTrustFlow) trustsTransportWrites(e httpTrustExpr, v *types.Var, writes []httpTrustWrite, visiting map[ast.Expr]bool) bool {
	global := v.Pkg() != nil && v.Parent() == v.Pkg().Scope()
	var ready ast.Node
	for _, w := range writes {
		_, declaration := w.node.(*ast.ValueSpec)
		if (global && declaration) || (!global && g.dominates(w.node, e.Expr)) {
			if ready == nil || ready.Pos() < w.node.Pos() {
				ready = w.node
			}
		}
	}
	if ready == nil {
		return false
	}
	for _, w := range writes {
		if !global && (w.node.Pos() < ready.Pos() || w.node.End() > e.Pos()) {
			continue
		}
		_, declaration := w.node.(*ast.ValueSpec)
		if !g.trustsTransport(w.value, visiting) && !(w.value.Expr == nil && declaration &&
			isNamedGoType(v.Type(), "net/http", "Transport") && g.initializesTransport(v, w.node, w.value.typedBuildPkg, true)) {
			return false
		}
	}
	if isHTTPTransportPtr(v.Type()) || isNamedGoType(v.Type(), "net/http", "Transport") {
		field, _, _ := types.LookupFieldOrMethod(v.Type(), true, e.pkg, "TLSClientConfig")
		for _, w := range g.writes[httpTrustSlot{v, field.(*types.Var).Origin()}] {
			if !g.trusts(w.value, nil, nil) {
				return false
			}
		}
	}
	return true
}

func (g *httpTrustFlow) allTrustedTransports(values []httpTrustExpr, visiting map[ast.Expr]bool) bool {
	return len(values) > 0 && !slices.ContainsFunc(values, func(e httpTrustExpr) bool {
		return !g.trustsTransport(e, visiting)
	})
}

func (g *httpTrustFlow) inNonNilBranch(use ast.Expr, v *types.Var, info *types.Info) bool {
	for node := ast.Node(use); node != nil; node = g.parents[node] {
		if stmt, ok := g.parents[node].(*ast.IfStmt); ok && stmt.Body == node {
			if cond, ok := ast.Unparen(stmt.Cond).(*ast.BinaryExpr); ok && cond.Op == token.NEQ &&
				guardVar(cond.X, info) == v && info.Types[cond.Y].IsNil() {
				return true
			}
		}
	}
	return false
}

func (g *httpTrustFlow) initializesTransport(v *types.Var, init ast.Node, p *typedBuildPkg, direct bool) bool {
	if v == nil || v.Parent() == p.pkg.Scope() {
		return false
	}
	typ := types.Unalias(v.Type())
	field, _, _ := types.LookupFieldOrMethod(typ, true, p.pkg, "TLSClientConfig")
	tlsField, ok := field.(*types.Var)
	if !ok {
		return false
	}
	block := g.httpBlock(init)
	if block == nil || len(g.writes[httpTrustSlot{base: v}]) != 1 {
		return false
	}
	var ready ast.Node
	for _, w := range g.writes[httpTrustSlot{v, tlsField.Origin()}] {
		if w.node.Pos() < init.End() {
			continue
		}
		if (direct && !httpExtraCAs(w.value)) || !g.trusts(w.value, nil, nil) {
			return false
		}
		candidate := w.node
		// Quota leaves the cloned defaults in place when ExtraCAs returns nil.
		if !direct {
			candidate = g.httpOptionalCAWrite(w)
		}
		if ready == nil && block == g.httpBlock(candidate) {
			ready = candidate
		}
	}
	if ready == nil {
		return false
	}
	for _, use := range g.uses[v] {
		if use.Pos() < init.End() || g.dominates(ready, use) {
			continue
		}
		// Transport field writes before the TLS assignment don't consume it.
		if sel, ok := g.parents[use].(*ast.SelectorExpr); ok {
			if a, ok := g.parentExpr(sel).(*ast.AssignStmt); ok && a.Tok == token.ASSIGN {
				if slices.Contains(a.Lhs, ast.Expr(sel)) {
					continue
				}
				// Permit a plain copy between fields, not exposing a field to
				// another object or calling a method on the transport.
				if len(a.Lhs) == 1 && len(a.Rhs) == 1 && ast.Unparen(a.Rhs[0]) == sel &&
					httpSlot(a.Lhs[0], p.info).base == v && httpSlot(a.Lhs[0], p.info).field != nil {
					continue
				}
			}
		}
		return false
	}
	return true
}

func (g *httpTrustFlow) httpOptionalCAWrite(w httpTrustWrite) ast.Node {
	block, ok := g.parents[w.node].(*ast.BlockStmt)
	stmt, inIf := g.parents[block].(*ast.IfStmt)
	if !ok || !inIf || stmt.Body != block || stmt.Else != nil || len(block.List) != 1 {
		return w.node
	}
	init, ok := stmt.Init.(*ast.AssignStmt)
	cond, test := ast.Unparen(stmt.Cond).(*ast.BinaryExpr)
	if !ok || len(init.Lhs) != 1 || len(init.Rhs) != 1 || !test || cond.Op != token.NEQ || !w.value.info.Types[cond.Y].IsNil() {
		return w.node
	}
	v := guardVar(init.Lhs[0], w.value.info)
	if v != nil && v == guardVar(cond.X, w.value.info) && v == guardVar(w.value.Expr, w.value.info) && httpExtraCAs(httpTrustExpr{init.Rhs[0], w.value.typedBuildPkg}) {
		return stmt
	}
	return w.node
}

func (g *httpTrustFlow) httpBlock(n ast.Node) ast.Node {
	if _, ok := n.(*ast.ValueSpec); ok {
		n = g.parents[g.parents[n]]
	}
	if block, ok := g.parents[n].(*ast.BlockStmt); ok {
		return block
	}
	return nil
}

// A proof must precede the use in a containing block (or in the if initializer).
func (g *httpTrustFlow) dominates(write, use ast.Node) bool {
	if write.End() > use.Pos() {
		return false
	}
	if stmt, ok := g.parents[write].(*ast.IfStmt); ok && stmt.Init == write {
		for n := use; n != nil; n = g.parents[n] {
			if n == stmt {
				return true
			}
		}
	}
	if block := g.httpBlock(write); block != nil {
		for n := use; n != nil; n = g.parents[n] {
			if n == block {
				return true
			}
		}
	}
	return false
}

func httpExtraCAs(e httpTrustExpr) bool {
	call, ok := ast.Unparen(e.Expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	fn := calleeFunc(call, e.info)
	return fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == guardModulePrefix+"netroute" &&
		(fn.Name() == "ExtraCAs" || fn.Name() == "ExtraCAsFrom")
}

func (g *httpTrustFlow) trusts(e httpTrustExpr, fields []*types.Var, visiting map[*types.Var]bool) bool {
	if e.Expr == nil || e.info.Types[e.Expr].IsNil() {
		return false
	}
	if len(fields) == 0 && httpExtraCAs(e) {
		return true
	}
	with := func(expr ast.Expr) httpTrustExpr { return httpTrustExpr{expr, e.typedBuildPkg} }
	switch expr := ast.Unparen(e.Expr).(type) {
	case *ast.CallExpr:
		if len(fields) == 0 && httpCloneCall(expr, e.info, "crypto/tls", "Config") {
			return g.trusts(with(ast.Unparen(expr.Fun).(*ast.SelectorExpr).X), nil, visiting)
		}
	case *ast.CompositeLit:
		if len(fields) != 0 {
			return g.trusts(with(httpLiteralField(expr, fields[0].Name(), e.info)), fields[1:], visiting)
		}
	case *ast.SelectorExpr:
		if sel := e.info.Selections[expr]; sel != nil && sel.Kind() == types.FieldVal {
			field := sel.Obj().(*types.Var).Origin()
			return g.trusts(with(expr.X), append([]*types.Var{field}, fields...), visiting)
		}
	case *ast.Ident:
		v := guardVar(expr, e.info)
		if v == nil || visiting[v] {
			return false
		}
		if visiting == nil {
			visiting = map[*types.Var]bool{}
		}
		visiting[v] = true
		defer delete(visiting, v)
		// Field writes after the last whole-value write override that field.
		var latest *httpTrustWrite
		remaining := fields
		for _, w := range g.writes[httpTrustSlot{base: v}] {
			if w.node.Pos() < expr.Pos() && (latest == nil || latest.node.Pos() < w.node.Pos()) {
				latest = &w
			}
		}
		if len(fields) != 0 {
			for _, w := range g.writes[httpTrustSlot{base: v, field: fields[0]}] {
				if w.node.Pos() < expr.Pos() && (latest == nil || latest.node.Pos() < w.node.Pos()) {
					latest = &w
					remaining = fields[1:]
				}
			}
		}
		if latest != nil {
			return g.dominates(latest.node, expr) && g.trusts(latest.value, remaining, visiting)
		}
		if param, ok := g.params[v]; ok {
			calls := g.calls[param.owner]
			valid := len(calls) > 0
			for _, e := range calls {
				call, direct := e.Expr.(*ast.CallExpr)
				if !direct {
					g.report(e.typedBuildPkg, e.Pos(), "cannot verify TLS config at indirect reference to HTTP transport constructor")
					valid = false
					continue
				}
				index := param.index
				if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
					if selection := e.info.Selections[sel]; selection != nil && selection.Kind() == types.MethodExpr {
						index++
					}
				}
				if !g.loopbackFactoryCall(e) && !g.trusts(httpTrustExpr{httpExprAt(call.Args, index), e.typedBuildPkg}, fields, visiting) {
					g.report(e.typedBuildPkg, call.Pos(), "HTTP transport caller must supply TLS config from netroute.ExtraCAs or netroute.ExtraCAsFrom")
					valid = false
				}
			}
			return valid
		}
		// A server receiver's options come from its production constructors.
		if len(fields) > 1 && len(g.fields[fields[0]]) > 0 {
			for _, w := range g.fields[fields[0]] {
				if !g.trusts(w.value, fields[1:], visiting) {
					return false
				}
			}
			return true
		}
	}
	return false
}

// This factory also builds shim's explicitly local translator client. Keep
// the exception on that destination, not on its shared transport literal.
func (g *httpTrustFlow) loopbackFactoryCall(e httpTrustExpr) bool {
	call := e.Expr.(*ast.CallExpr)
	a, ok := g.parentExpr(call).(*ast.AssignStmt)
	if e.pkg.Path() != guardModulePrefix+"shim" || filepath.Base(e.fset.Position(call.Pos()).Filename) != "server.go" ||
		!ok || len(a.Lhs) != 1 || len(a.Rhs) != 1 || len(call.Args) != 2 || !e.info.Types[call.Args[0]].IsNil() || !e.info.Types[call.Args[1]].IsNil() {
		return false
	}
	lhs, ok := a.Lhs[0].(*ast.SelectorExpr)
	if !ok || lhs.Sel.Name != "loopback" {
		return false
	}
	for n := g.parents[a]; n != nil; n = g.parents[n] {
		if fn, ok := n.(*ast.FuncDecl); ok {
			return fn.Recv != nil && fn.Name.Name == "setClients"
		}
	}
	return false
}

// Exempt the declarations that only dial loopback TCP or an explicit Unix socket.
func localHTTPTransport(source string, stack []ast.Node) bool {
	for _, node := range stack {
		switch decl := node.(type) {
		case *ast.FuncDecl:
			switch source {
			case "translator/bridge.go":
				return decl.Recv == nil && decl.Name.Name == "newBridge"
			case "util/bridge/bridge.go":
				return decl.Recv == nil && (decl.Name.Name == "probeHealthPath" || decl.Name.Name == "modelListingClient")
			case "util/daemonclient/daemonclient.go":
				return decl.Recv == nil && (decl.Name.Name == "unixClient" || decl.Name.Name == "attemptDaemonLease")
			}
		case *ast.ValueSpec:
			return source == "adapter/probe.go" && len(decl.Names) == 1 && decl.Names[0].Name == "loopback"
		}
	}
	return false
}

func TestExternalHTTPTransportsUseExtraCAsFixture(t *testing.T) {
	t.Parallel()
	const source = `package fixture
import (
 "crypto/tls"
 h "net/http"
 "time"
 route "github.com/akleizor/ccmorph/netroute"
)
type client = h.Client // bad
var _ = &h.Transport{} // bad
var _ = &client{Timeout: time.Second} // bad
var _ = &h.Client{Transport: nil} // bad
var _ = &h.Transport{TLSClientConfig: &tls.Config{}} // bad
var _ = &h.Client{Transport: &h.Transport{TLSClientConfig: route.ExtraCAs()}}
var _ = h.Transport{TLSClientConfig: route.ExtraCAsFrom(nil)}
var _ = h.Get // bad
var _ = h.Post // bad
var _ = h.PostForm // bad
var _ = h.Head // bad
var _ = h.DefaultClient.Do // bad
var _ = h.DefaultTransport // bad
var _ = new(client) // bad
var _ = new(h.Transport) // bad
var c h.Client // bad
var tr h.Transport // bad
func assignedZero() *h.Transport {
 var tr h.Transport
 tr.TLSClientConfig = route.ExtraCAs()
 return &tr
}
func cloneWithoutConfig() *h.Transport {
 tr := h.DefaultTransport.(*h.Transport).Clone() // bad
 return tr
}
func cloneWithNil() *h.Transport {
 tr := h.DefaultTransport.(*h.Transport).Clone() // bad
 tr.TLSClientConfig = nil
 return tr
}
func cloneWithOverwrittenConfig() *h.Transport {
 tr := h.DefaultTransport.(*h.Transport).Clone() // bad
 tr.TLSClientConfig = route.ExtraCAs()
 tr.TLSClientConfig = nil
 return tr
}
func cloneWithConditionalConfig(flag bool) *h.Transport {
 tr := h.DefaultTransport.(*h.Transport).Clone() // bad
 if flag { tr.TLSClientConfig = route.ExtraCAs() }
 return tr
}
func cloneAfterUse() *h.Transport {
 tr := h.DefaultTransport.(*h.Transport).Clone() // bad
 early := *tr
 tr.TLSClientConfig = route.ExtraCAs()
 return &early
}
func cloneWithExtraCAs() *h.Transport {
 tr := h.DefaultTransport.(*h.Transport).Clone()
 tr.TLSClientConfig = route.ExtraCAs()
 return tr
}
func cloneWithOptionalExtraCAs() *h.Transport {
 tr := h.DefaultTransport.(*h.Transport).Clone()
 if cfg := route.ExtraCAs(); cfg != nil { tr.TLSClientConfig = cfg }
 return tr
}
func callerConfig(cfg *tls.Config) *h.Transport { return &h.Transport{TLSClientConfig: cfg} }
var _ = callerConfig(route.ExtraCAs())
func badConfig(cfg *tls.Config) *h.Transport { return &h.Transport{TLSClientConfig: cfg} } // bad
var _ = badConfig(nil) // bad
var _ = badConfig // bad
func clonedConfig(cfg *tls.Config) *h.Transport {
 tr := h.DefaultTransport.(*h.Transport).Clone()
 tr.TLSClientConfig = cfg.Clone()
 return tr
}
var _ = clonedConfig(route.ExtraCAs())
type Transport struct{}
var _ = &Transport{}
`
	fset := token.NewFileSet()
	ca, err := parser.ParseFile(fset, "ca.go", `package netroute
import "crypto/tls"
func ExtraCAs() *tls.Config { return nil }
func ExtraCAsFrom(func(string) string) *tls.Config { return nil }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	caPath := guardModulePrefix + "netroute"
	pkg, _ := guardTypeCheck(t, fset, types.Config{Importer: sharedFixtureImporter}, caPath, []*ast.File{ca})
	imp := guardBuildImporter{external: sharedFixtureImporter, checked: map[string]*types.Package{caPath: pkg}}
	assertHTTPTrustFixture(t, imp, source)
	assertHTTPTrustFixture(t, imp, `package fixture
import (
 h "net/http"
 p "net/http/httputil"
 "net/url"
 route "github.com/akleizor/ccmorph/netroute"
)
type holder struct {
 client h.Client // bad
 h.Transport // bad
 pointer *h.Client
}
// Audit 29 D2: declarations can hide by-value HTTP defaults.
type proxyHolder struct{ proxy p.ReverseProxy } // bad
type arrayHolder struct{ cs [1]h.Client } // bad
type mapHolder struct{ ts map[string]h.Transport } // bad
type channelHolder struct{ cs chan []h.Client } // bad
type nested struct{ inner struct{ proxy p.ReverseProxy } } // bad
func namedResult() (c h.Client) { return } // bad
func (holder) unnamedResult() p.ReverseProxy { panic("fixture") } // bad
type definedClient h.Client // bad
type definedArray [1]h.Client // bad
type cycle []cycle
type pointerHolder struct{ m map[*h.Client]chan *p.ReverseProxy; c cycle }
func wrappedVars() {
 var a [1]h.Client // bad
 var b definedClient // bad
 var c definedArray // bad
 var ptr *definedClient
 _, _, _, _ = a, b, c, ptr
}
// Audit 30 D4: expressions can allocate by-value HTTP defaults too.
func wrappedAllocations() {
 cs := [1]h.Client{} // bad
 slice := make([]h.Client, 1) // bad
 array := new([1]h.Client) // bad
 m := map[string]h.Client{} // bad
 transports := make(map[string]h.Transport) // bad
 clients := make(chan h.Client) // bad
 pointers := make([]*h.Client, 1)
 _, _, _, _, _, _, _ = cs, slice, array, m["x"], transports, clients, pointers
}
var rt h.RoundTripper
var _ = h.Client{Transport: rt} // bad
func transport() *h.Transport { return &h.Transport{TLSClientConfig: route.ExtraCAs()} }
func client(rt h.RoundTripper) *h.Client { return &h.Client{Transport: rt} }
var _ = client(transport())
func local(flag bool) {
 var rt h.RoundTripper
 rt = transport()
 _ = h.Client{Transport: rt}
 if flag { rt = nil }
 _ = h.Client{Transport: rt} // bad
}
func replace(c *h.Client, rt h.RoundTripper) { c.Transport = rt } // bad
func proxy(u *url.URL, flag bool) {
 _ = p.NewSingleHostReverseProxy(u) // bad
 _ = &p.ReverseProxy{} // bad
 _ = new(p.ReverseProxy) // bad
 var zero p.ReverseProxy // bad
 _ = zero
 late := p.NewSingleHostReverseProxy(u) // bad
 _ = late
 late.Transport = transport()
 conditional := p.NewSingleHostReverseProxy(u) // bad
 if flag { conditional.Transport = transport() }
 _ = conditional
 ready := p.NewSingleHostReverseProxy(u)
 ready.Transport = transport()
 _ = ready
 allocated := new(p.ReverseProxy)
 allocated.Transport = transport()
 _ = allocated
 _ = &p.ReverseProxy{Transport: transport()}
 ready.Transport = nil // bad
}
type unchecked struct{}
func (unchecked) RoundTrip(*h.Request) (*h.Response, error) { return nil, nil }
var _ = h.Client{Transport: unchecked{}} // bad
`)
	assertHTTPTrustFixture(t, imp, `package fixture
import (
 "crypto/tls"
 h "net/http"
 route "github.com/akleizor/ccmorph/netroute"
)
type Options struct { TLS *tls.Config }
type Proxy struct { opts Options }
func (p *Proxy) transport() *h.Transport {
 tr := h.DefaultTransport.(*h.Transport).Clone() // bad
 tr.TLSClientConfig = p.opts.TLS.Clone()
 return tr
}
func Start(o Options) *h.Transport { return (&Proxy{opts: o}).transport() }
func forward(o Options) *h.Transport { return Start(o) } // bad
func valid() *h.Transport {
 o := Options{}
 o.TLS = route.ExtraCAsFrom(nil)
 return forward(o)
}
var _ = Start(Options{TLS: route.ExtraCAs()})
var _ = Start(Options{}) // bad
var _ = forward(Options{TLS: nil}) // bad
`)
}

func assertHTTPTrustFixture(t *testing.T, imp types.Importer, source string) {
	t.Helper()
	got := typedGuardFixture(t, fstest.MapFS{"http.go": {Data: []byte(source)}}, imp,
		func(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
			return scanExternalHTTPTransports([]typedBuildPkg{{fset, files, pkg, info}})
		})
	var want []string
	for i, line := range strings.Split(source, "\n") {
		if strings.HasSuffix(line, "// bad") {
			want = append(want, fmt.Sprintf("http.go:%d", i+1))
		}
	}
	for i, finding := range got {
		got[i] = finding[:strings.LastIndex(finding, ": ")]
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("HTTP TLS fixture findings = %v, want %v", got, want)
	}
}

// Source packages share object identities so a downstream package's wiring
// can satisfy a hook declared upstream. External imports still use export data.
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

	synthetic := fstest.MapFS{
		"pkg/bad.go": {Data: []byte(`package pkg
import "time"
var Now = time.Now
type Hook func()
var H Hook
var Hooks = map[string]func(){}
var Label = "x"
var Keys = []string{"a"}
var probeTimeout time.Duration
var globalV int
var pkgHook func()
func SetProbeTimeout(d time.Duration) { probeTimeout = d }
func RegisterHook(fn func()) { pkgHook = fn }
type S struct { fn func(); value any }
func (s *S) SetGlobal(v int) { globalV = v }
func (s *S) SetStartInst(fn func()) { s.fn = fn }
func (s *S) SetGatewayHooks(fn Hook) { s.value = fn }
`)},
		"pkg/mutators.go": {Data: []byte(`package pkg
import ("sync"; "sync/atomic")
var hook atomic.Pointer[func()]
func SetAtomic(f func()) { hook.Store(&f) }
var m sync.Map
func SetMap(k, v any) { m.Store(k, v) }
var tbl = map[string]func(){}
func DropHook(k string) { delete(tbl, k) }
func WipeHooks() { clear(tbl) }
var aliasHook func()
func AliasHook(f func()) { p := &aliasHook; *p = f }
var privateHook func()
func setHook(f func()) { privateHook = f }
func PublicSet(f func()) { setHook(f) }
func (s *S) PublicMethod(f func()) { s.privateMethod(f) }
func (s *S) privateMethod(f func()) { setHook(f) }
type reg struct { fn func() }
func (r *reg) add(f func()) { r.fn = f }
var g reg
var gp = &reg{}
func RegisterImplicitAddr(f func()) { g.add(f) }
func RegisterPtrGlobal(f func()) { gp.add(f) }
func RegisterMethodVal(f func()) { fn := g.add; fn(f) }
func RegisterMethodExpr(f func()) { (*reg).add(gp, f) }
var once sync.Once
var workers sync.WaitGroup
func SyncOnly() { (&once).Do(func() {}); workers.Add(1); workers.Done() }
`)},
		"pkg/ok.go": {Data: []byte(`package pkg
var Err error
const ConstLabel = "x"
func KeysCopy() []string { return []string{"a"} }
func SetNothing() { probeTimeout := 1; _ = probeTimeout }
func (s *S) SetValue(v string) { s.value = v }
`)},
		"pkg/ok_test.go": {Data: []byte(`package pkg
var TestHook func()
`)},
	}
	got := typedGuardFixture(t, synthetic, importer.ForCompiler(token.NewFileSet(), "source", nil), scanExportedMutableHooks)
	want := []string{
		"pkg/bad.go:5:5: exported mutable hook var H (example.com/fixture.Hook)",
		"pkg/bad.go:6:5: exported mutable hook var Hooks (map[string]func())",
		"pkg/bad.go:8:5: exported mutable hook var Keys ([]string)",
		"pkg/bad.go:7:5: exported mutable hook var Label (string)",
		"pkg/bad.go:3:5: exported mutable hook var Now (func() time.Time)",
		"pkg/bad.go:12:1: exported mutable hook setter SetProbeTimeout",
		"pkg/bad.go:13:1: exported mutable hook setter RegisterHook",
		"pkg/bad.go:15:1: exported mutable hook setter SetGlobal",
		"pkg/bad.go:16:1: exported mutable hook setter SetStartInst",
		"pkg/bad.go:17:1: exported mutable hook setter SetGatewayHooks",
		"pkg/mutators.go:4:1: exported mutable hook setter SetAtomic",
		"pkg/mutators.go:6:1: exported mutable hook setter SetMap",
		"pkg/mutators.go:8:1: exported mutable hook setter DropHook",
		"pkg/mutators.go:9:1: exported mutable hook setter WipeHooks",
		"pkg/mutators.go:11:1: exported mutable hook setter AliasHook",
		"pkg/mutators.go:14:1: exported mutable hook setter PublicSet",
		"pkg/mutators.go:15:1: exported mutable hook setter PublicMethod",
		"pkg/mutators.go:21:1: exported mutable hook setter RegisterImplicitAddr",
		"pkg/mutators.go:22:1: exported mutable hook setter RegisterPtrGlobal",
		"pkg/mutators.go:23:1: exported mutable hook setter RegisterMethodVal",
		"pkg/mutators.go:24:1: exported mutable hook setter RegisterMethodExpr",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("self-test findings = %q, want %q", got, want)
	}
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
	var findings []string
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.ExprStmt:
				if name, ok := httpServeCallName(stmt.X, info); ok {
					findings = append(findings, fmt.Sprintf("%s: discarded %s error (bare call)", fset.PositionFor(stmt.Pos(), false), name))
				}
			case *ast.GoStmt:
				if name, ok := httpServeCallName(stmt.Call, info); ok {
					findings = append(findings, fmt.Sprintf("%s: discarded %s error (bare go statement)", fset.PositionFor(stmt.Pos(), false), name))
				}
			case *ast.DeferStmt:
				if name, ok := httpServeCallName(stmt.Call, info); ok {
					findings = append(findings, fmt.Sprintf("%s: discarded %s error (bare defer statement)", fset.PositionFor(stmt.Pos(), false), name))
				}
			case *ast.AssignStmt:
				for i, rhs := range stmt.Rhs {
					name, ok := httpServeCallName(rhs, info)
					if !ok {
						continue
					}
					if i < len(stmt.Lhs) && isBlankIdent(stmt.Lhs[i]) {
						findings = append(findings, fmt.Sprintf("%s: discarded %s error (assigned to _)", fset.PositionFor(stmt.Pos(), false), name))
					}
				}
			}
			return true
		})
	}
	return findings
}

func TestHTTPServersHandleServeErrors(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanDiscardedServeErrors)

	imp := importer.ForCompiler(token.NewFileSet(), "source", nil)
	for _, tc := range []struct {
		name, src string
		want      []string
	}{
		{
			name: "server methods and TLS discarded in expr go defer and blank assign",
			src: `package pkg
import "net/http"
func bad(srv *http.Server) {
	_ = srv.Serve(nil)
	srv.Serve(nil)
	go srv.Serve(nil)
	defer srv.Serve(nil)
	_ = srv.ServeTLS(nil, "", "")
	srv.ServeTLS(nil, "", "")
	go srv.ServeTLS(nil, "", "")
	defer srv.ServeTLS(nil, "", "")
	_ = srv.ListenAndServe()
	srv.ListenAndServe()
	go srv.ListenAndServe()
	defer srv.ListenAndServe()
	_ = srv.ListenAndServeTLS("", "")
	srv.ListenAndServeTLS("", "")
	go srv.ListenAndServeTLS("", "")
	defer srv.ListenAndServeTLS("", "")
	defer func() { _ = srv.ServeTLS(nil, "", "") }()
	defer func() { srv.ListenAndServeTLS("", "") }()
}
`,
			want: []string{
				"pkg/bad.go:4:2: discarded Serve error (assigned to _)",
				"pkg/bad.go:5:2: discarded Serve error (bare call)",
				"pkg/bad.go:6:2: discarded Serve error (bare go statement)",
				"pkg/bad.go:7:2: discarded Serve error (bare defer statement)",
				"pkg/bad.go:8:2: discarded ServeTLS error (assigned to _)",
				"pkg/bad.go:9:2: discarded ServeTLS error (bare call)",
				"pkg/bad.go:10:2: discarded ServeTLS error (bare go statement)",
				"pkg/bad.go:11:2: discarded ServeTLS error (bare defer statement)",
				"pkg/bad.go:12:2: discarded ListenAndServe error (assigned to _)",
				"pkg/bad.go:13:2: discarded ListenAndServe error (bare call)",
				"pkg/bad.go:14:2: discarded ListenAndServe error (bare go statement)",
				"pkg/bad.go:15:2: discarded ListenAndServe error (bare defer statement)",
				"pkg/bad.go:16:2: discarded ListenAndServeTLS error (assigned to _)",
				"pkg/bad.go:17:2: discarded ListenAndServeTLS error (bare call)",
				"pkg/bad.go:18:2: discarded ListenAndServeTLS error (bare go statement)",
				"pkg/bad.go:19:2: discarded ListenAndServeTLS error (bare defer statement)",
				"pkg/bad.go:20:17: discarded ServeTLS error (assigned to _)",
				"pkg/bad.go:21:17: discarded ListenAndServeTLS error (bare call)",
			},
		},
		{
			name: "package-level aliased dot-import and method expression discarded",
			src: `package pkg
import (
	. "net/http"
	nh "net/http"
)
func bad(srv *nh.Server) {
	defer nh.ListenAndServeTLS(":443", "c", "k", nil)
	go ServeTLS(nil, nil, "c", "k")
	_ = (*nh.Server).ServeTLS(srv, nil, "c", "k")
	defer ListenAndServe(":0", nil)
}
`,
			want: []string{
				"pkg/bad.go:7:2: discarded http.ListenAndServeTLS error (bare defer statement)",
				"pkg/bad.go:8:2: discarded http.ServeTLS error (bare go statement)",
				"pkg/bad.go:9:2: discarded ServeTLS error (assigned to _)",
				"pkg/bad.go:10:2: discarded http.ListenAndServe error (bare defer statement)",
			},
		},
		{
			name: "handled serve errors and non-HTTP ServeTLS pass",
			src: `package pkg
import "net/http"
type other struct{}
func (other) Serve(any) error         { return nil }
func (other) ServeTLS(any) error      { return nil }
func ok(srv *http.Server, o other, errCh chan error) error {
	go func() { errCh <- srv.Serve(nil) }()
	go func() { errCh <- srv.ServeTLS(nil, "", "") }()
	if err := srv.ListenAndServeTLS("", ""); err != nil {
		return err
	}
	defer func() {
		if err := srv.ServeTLS(nil, "", ""); err != nil {
			_ = err
		}
	}()
	o.Serve(nil)
	defer o.ServeTLS(nil)
	return srv.ListenAndServe()
}
`,
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := fstest.MapFS{
				"pkg/bad.go": {Data: []byte(tc.src)},
				"pkg/ok_test.go": {Data: []byte(`package pkg
import "net/http"
func testBad(srv *http.Server) {
	go srv.Serve(nil)
	defer srv.ServeTLS(nil, "", "")
	_ = srv.ListenAndServeTLS("", "")
}
`)},
			}
			if got := typedGuardFixture(t, tree, imp, scanDiscardedServeErrors); !slices.Equal(got, tc.want) {
				t.Fatalf("findings = %q, want %q", got, tc.want)
			}
		})
	}
}

type httpFlowNode struct {
	pos token.Pos
	obj types.Object
}

func (n httpFlowNode) valid() bool { return n.pos != 0 || n.obj != nil }

var httpShutdownSink = httpFlowNode{pos: -1}

type httpServerOrigin struct {
	pos    token.Pos
	node   httpFlowNode
	scopes []ast.Node
}

type httpFlowEdge struct {
	dst    httpFlowNode
	pos    token.Pos
	scopes []ast.Node
}

type httpServerPkgUse struct {
	pos  token.Pos
	name string
}

type httpServerShutdownCall struct {
	pos  token.Pos
	fn   ast.Node
	recv httpFlowNode
	ctx  ast.Expr
}

type httpServerCloseCall struct {
	pos      token.Pos
	recv     httpFlowNode
	deferred bool
}

type httpServerFlow struct {
	fset              *token.FileSet
	pkg               *types.Package
	info              *types.Info
	edges             map[httpFlowNode][]httpFlowEdge
	ptrAliases        map[httpFlowNode][]httpFlowNode
	params            map[*types.Func][]*types.Var
	literals          []httpServerOrigin
	zeroOrigins       []httpServerOrigin
	serveSites        []httpServerOrigin
	fieldServeSites   []httpServerOrigin
	pkgUses           []httpServerPkgUse
	shutdowns         []httpServerShutdownCall
	closes            map[ast.Node][]httpServerCloseCall
	ctxSources        map[*types.Var][]ast.Expr
	ctxReturns        map[*types.Func][]ast.Expr
	initializedFields map[types.Object]bool
	timeoutEvents     []httpTimeoutEvent
	timeoutFindings   []string
	findings          []string
}

func (g *httpServerFlow) addEdge(src, dst httpFlowNode, pos token.Pos, scopes []ast.Node) {
	if !src.valid() || !dst.valid() || src == dst {
		return
	}
	g.edges[src] = append(g.edges[src], httpFlowEdge{dst: dst, pos: pos, scopes: slices.Clone(scopes)})
}

func (g *httpServerFlow) addPtrAlias(a, b httpFlowNode) {
	if !a.valid() || !b.valid() || a == b {
		return
	}
	g.ptrAliases[a] = append(g.ptrAliases[a], b)
	g.ptrAliases[b] = append(g.ptrAliases[b], a)
}

func (g *httpServerFlow) nodeOf(expr ast.Expr) httpFlowNode {
	for {
		expr = ast.Unparen(expr)
		u, ok := expr.(*ast.UnaryExpr)
		if !ok || (u.Op != token.AND && u.Op != token.ARROW) {
			break
		}
		expr = u.X
	}
	switch e := expr.(type) {
	case *ast.CompositeLit:
		if isHTTPServer(g.info.TypeOf(e)) {
			return httpFlowNode{pos: e.Pos()}
		}
	case *ast.Ident:
		if e.Name != "_" {
			if obj := g.info.ObjectOf(e); obj != nil {
				return httpFlowNode{obj: obj}
			}
		}
	case *ast.SelectorExpr:
		if sel := g.info.Selections[e]; sel != nil {
			return httpFlowNode{obj: sel.Obj()}
		}
		if obj := g.info.Uses[e.Sel]; obj != nil {
			return httpFlowNode{obj: obj}
		}
	case *ast.IndexExpr:
		return g.nodeOf(e.X)
	case *ast.CallExpr:
		if isHTTPServerNew(e, g.info) {
			return httpFlowNode{pos: e.Pos()}
		}
		if fn := calleeFunc(e, g.info); fn != nil && fn.Pkg() == g.pkg {
			return httpFlowNode{obj: fn}
		}
	}
	return httpFlowNode{}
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

func isHTTPServer(typ types.Type) bool {
	if typ == nil {
		return false
	}
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Name() == "Server" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "net/http"
}

func containsHTTPServer(typ types.Type) bool {
	if typ == nil {
		return false
	}
	if isHTTPServer(typ) {
		return true
	}
	switch t := types.Unalias(typ).(type) {
	case *types.Pointer:
		return containsHTTPServer(t.Elem())
	case *types.Slice:
		return containsHTTPServer(t.Elem())
	case *types.Array:
		return containsHTTPServer(t.Elem())
	case *types.Chan:
		return containsHTTPServer(t.Elem())
	case *types.Map:
		return containsHTTPServer(t.Key()) || containsHTTPServer(t.Elem())
	case *types.Tuple:
		for i := range t.Len() {
			if containsHTTPServer(t.At(i).Type()) {
				return true
			}
		}
	case *types.Named:
		if _, isStruct := t.Underlying().(*types.Struct); !isStruct {
			return containsHTTPServer(t.Underlying())
		}
	}
	return false
}

func isContextType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Name() == "Context" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context"
}

func (g *httpServerFlow) collectFuncDecls(files []*ast.File) {
	for _, f := range files {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			fnObj, ok := g.info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			var params []*types.Var
			if fd.Type.Params != nil {
				for _, field := range fd.Type.Params.List {
					if len(field.Names) == 0 {
						params = append(params, nil)
						continue
					}
					for _, name := range field.Names {
						v, _ := g.info.Defs[name].(*types.Var)
						params = append(params, v)
					}
				}
			}
			g.params[fnObj] = params
			if fd.Type.Results != nil {
				scopes := []ast.Node{fd}
				for _, field := range fd.Type.Results.List {
					for _, name := range field.Names {
						if name.Name == "_" {
							continue
						}
						if v, ok := g.info.Defs[name].(*types.Var); ok && isHTTPServerValue(v.Type()) {
							g.zeroOrigins = append(g.zeroOrigins, httpServerOrigin{
								pos: name.Pos(), node: httpFlowNode{obj: v}, scopes: scopes,
							})
						}
					}
				}
			}
		}
	}
}

func (g *httpServerFlow) recordAssign(lhs, rhs ast.Expr, tok token.Token, stmtPos token.Pos, scopes []ast.Node) {
	if g.recordTimeoutAssign(lhs, rhs, tok, stmtPos, scopes) {
		return
	}
	if idx, ok := ast.Unparen(lhs).(*ast.IndexExpr); ok {
		if containsHTTPServer(g.info.TypeOf(idx.Index)) {
			g.addEdge(g.nodeOf(idx.Index), g.nodeOf(idx.X), stmtPos, scopes)
		}
		if containsHTTPServer(g.info.TypeOf(rhs)) {
			g.addEdge(g.nodeOf(rhs), g.nodeOf(idx.X), stmtPos, scopes)
		}
		return
	}
	if isContextType(g.info.TypeOf(lhs)) {
		if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && id.Name != "_" {
			if v, ok := g.info.ObjectOf(id).(*types.Var); ok {
				g.ctxSources[v] = append(g.ctxSources[v], rhs)
			}
		}
	}
	if containsHTTPServer(g.info.TypeOf(lhs)) {
		src, dst := g.nodeOf(rhs), g.nodeOf(lhs)
		if sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr); ok {
			if selection := g.info.Selections[sel]; selection != nil && selection.Kind() == types.FieldVal && isHTTPServerValue(selection.Type()) {
				if _, isLit := ast.Unparen(rhs).(*ast.CompositeLit); isLit {
					g.initializedFields[selection.Obj()] = true
				}
			}
		}
		if call, ok := ast.Unparen(rhs).(*ast.CallExpr); ok && isBuiltinAppend(call, g.info) {
			for _, arg := range call.Args {
				if containsHTTPServer(g.info.TypeOf(arg)) {
					g.addEdge(g.nodeOf(arg), dst, stmtPos, scopes)
				}
			}
			return
		}
		g.addEdge(src, dst, stmtPos, scopes)
		if isAddrOf(rhs) || (!isHTTPServerValue(g.info.TypeOf(lhs)) && !isHTTPServerValue(g.info.TypeOf(rhs))) {
			g.addPtrAlias(src, dst)
		}
	}
}

func isBuiltinAppend(call *ast.CallExpr, info *types.Info) bool {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return false
	}
	b, ok := info.Uses[id].(*types.Builtin)
	return ok && b.Name() == "append"
}

func servesHTTP(name string) bool {
	switch name {
	case "ListenAndServe", "ListenAndServeTLS", "Serve", "ServeTLS":
		return true
	}
	return false
}

func (g *httpServerFlow) recordHTTPUse(id *ast.Ident, parent ast.Node) {
	fn, ok := g.info.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "net/http" || fn.Signature().Recv() != nil || !servesHTTP(fn.Name()) {
		return
	}
	pos := id.Pos()
	if sel, ok := parent.(*ast.SelectorExpr); ok && sel.Sel == id {
		pos = sel.Pos()
	}
	g.pkgUses = append(g.pkgUses, httpServerPkgUse{pos: pos, name: fn.Name()})
}

func (g *httpServerFlow) recordServeSelection(sel *ast.SelectorExpr, parent ast.Node, scopes []ast.Node) {
	selection := g.info.Selections[sel]
	if selection == nil || !servesHTTP(sel.Sel.Name) {
		return
	}
	fn, ok := selection.Obj().(*types.Func)
	if !ok || !isHTTPServer(fn.Signature().Recv().Type()) {
		return
	}
	var recvExpr ast.Expr
	if selection.Kind() == types.MethodVal {
		recvExpr = sel.X
	} else if call, ok := parent.(*ast.CallExpr); ok && ast.Unparen(call.Fun) == sel && len(call.Args) > 0 {
		recvExpr = call.Args[0]
	}
	if recvExpr == nil {
		return
	}
	site := httpServerOrigin{pos: sel.Pos(), node: g.nodeOf(recvExpr), scopes: slices.Clone(scopes)}
	g.serveSites = append(g.serveSites, site)
	for isAddrOf(recvExpr) {
		recvExpr = ast.Unparen(recvExpr).(*ast.UnaryExpr).X
	}
	if rsel, ok := ast.Unparen(recvExpr).(*ast.SelectorExpr); ok {
		if rselection := g.info.Selections[rsel]; rselection != nil && rselection.Kind() == types.FieldVal && isHTTPServerValue(rselection.Type()) {
			g.fieldServeSites = append(g.fieldServeSites, site)
		}
	}
}

func isHTTPServerNew(call *ast.CallExpr, info *types.Info) bool {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	return ok && info.Uses[id] == types.Universe.Lookup("new") && isHTTPServer(info.TypeOf(call))
}

func (g *httpServerFlow) recordCall(call *ast.CallExpr, scope, parent ast.Node, scopes []ast.Node) {
	if isHTTPServerNew(call, g.info) {
		node := g.nodeOf(call)
		cloned := slices.Clone(scopes)
		g.literals = append(g.literals, httpServerOrigin{pos: call.Pos(), node: node, scopes: cloned})
		if tv, ok := g.info.Types[call.Args[0]]; ok && tv.IsValue() {
			g.addEdge(g.nodeOf(call.Args[0]), node, call.Pos(), cloned)
		} else {
			g.zeroOrigins = append(g.zeroOrigins, httpServerOrigin{pos: call.Pos(), node: node, scopes: cloned})
		}
		return
	}
	fn := calleeFunc(call, g.info)
	if fn == nil {
		return
	}
	if fn.Signature().Recv() != nil && isHTTPServer(fn.Signature().Recv().Type()) {
		g.recordServerCall(call, fn.Name(), scope, parent)
		return
	}
	// shim.Shutdown is checked directly when walkTypedPackages scans package shim
	// (bounded context.WithTimeout + Close fallback); recognize calls passing an
	// *http.Server into it across package boundaries.
	if fn.Pkg() != nil && fn.Pkg().Path() == "github.com/akleizor/ccmorph/shim" && fn.Name() == "Shutdown" && len(call.Args) > 0 && isHTTPServer(g.info.TypeOf(call.Args[0])) {
		g.addEdge(g.nodeOf(call.Args[0]), httpShutdownSink, call.Pos(), nil)
		return
	}
	params, ok := g.params[fn]
	if !ok {
		return
	}
	variadic := fn.Signature().Variadic()
	for i, arg := range call.Args {
		pIdx := i
		if pIdx >= len(params) {
			if variadic && len(params) > 0 {
				pIdx = len(params) - 1
			} else {
				break
			}
		}
		p := params[pIdx]
		if p == nil {
			continue
		}
		if containsHTTPServer(g.info.TypeOf(arg)) {
			g.addEdge(g.nodeOf(arg), httpFlowNode{obj: p}, call.Pos(), scopes)
		}
		if isContextType(p.Type()) {
			g.ctxSources[p] = append(g.ctxSources[p], arg)
		}
	}
}

func (g *httpServerFlow) recordServerCall(call *ast.CallExpr, method string, scope, parent ast.Node) {
	sel := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	recv, args := g.nodeOf(sel.X), call.Args
	if g.info.Selections[sel].Kind() == types.MethodExpr {
		recv, args = g.nodeOf(args[0]), args[1:]
	}
	switch method {
	case "Shutdown":
		g.addEdge(recv, httpShutdownSink, call.Pos(), nil)
		g.shutdowns = append(g.shutdowns, httpServerShutdownCall{pos: call.Pos(), fn: scope, recv: recv, ctx: args[0]})
	case "Close":
		if scope != nil {
			deferStmt, ok := parent.(*ast.DeferStmt)
			g.closes[scope] = append(g.closes[scope], httpServerCloseCall{
				pos: call.Pos(), recv: recv, deferred: ok && deferStmt.Call == call,
			})
		}
	}
}

func (g *httpServerFlow) recordCompositeLit(lit *ast.CompositeLit) {
	typ := g.info.TypeOf(lit)
	if isHTTPServer(typ) {
		g.literals = append(g.literals, httpServerOrigin{
			pos:  lit.Pos(),
			node: httpFlowNode{pos: lit.Pos()},
		})
		g.checkCompositeLitTimeout(lit)
		return
	}
	if typ == nil {
		return
	}
	st, ok := types.Unalias(typ).Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok {
				if fieldObj := g.info.Uses[id]; fieldObj != nil && containsHTTPServer(g.info.TypeOf(kv.Value)) {
					g.addEdge(g.nodeOf(kv.Value), httpFlowNode{obj: fieldObj}, lit.Pos(), nil)
					if isHTTPServerValue(fieldObj.Type()) {
						if _, isLit := ast.Unparen(kv.Value).(*ast.CompositeLit); isLit {
							g.initializedFields[fieldObj] = true
						}
					}
				}
			}
			continue
		}
		if i < st.NumFields() && containsHTTPServer(g.info.TypeOf(elt)) {
			field := st.Field(i)
			g.addEdge(g.nodeOf(elt), httpFlowNode{obj: field}, lit.Pos(), nil)
			if isHTTPServerValue(field.Type()) {
				if _, isLit := ast.Unparen(elt).(*ast.CompositeLit); isLit {
					g.initializedFields[field] = true
				}
			}
		}
	}
}

func (g *httpServerFlow) walkNode(node ast.Node, curFn *ast.FuncDecl, curFnObj *types.Func) {
	var scopes []ast.Node
	ast.PreorderStack(node, nil, func(n ast.Node, stack []ast.Node) bool {
		scopes = scopes[:0]
		for _, anc := range stack {
			switch anc.(type) {
			case *ast.FuncDecl, *ast.FuncLit:
				scopes = append(scopes, anc)
			}
		}
		switch n.(type) {
		case *ast.FuncDecl, *ast.FuncLit:
			scopes = append(scopes, n)
		}
		var parent ast.Node
		for i := len(stack) - 1; i >= 0; i-- {
			if _, paren := stack[i].(*ast.ParenExpr); !paren {
				parent = stack[i]
				break
			}
		}
		switch s := n.(type) {
		case *ast.Ident:
			g.recordHTTPUse(s, parent)
		case *ast.SelectorExpr:
			g.recordServeSelection(s, parent, scopes)
		case *ast.CompositeLit:
			g.recordCompositeLit(s)
		case *ast.AssignStmt:
			if len(s.Rhs) == 1 && len(s.Lhs) > 1 {
				for _, l := range s.Lhs {
					g.recordAssign(l, s.Rhs[0], s.Tok, s.Pos(), scopes)
				}
			} else {
				for i := 0; i < len(s.Lhs) && i < len(s.Rhs); i++ {
					g.recordAssign(s.Lhs[i], s.Rhs[i], s.Tok, s.Pos(), scopes)
				}
			}
		case *ast.ValueSpec:
			if len(s.Values) == 0 {
				for _, name := range s.Names {
					if name.Name == "_" {
						continue
					}
					if v, ok := g.info.Defs[name].(*types.Var); ok && isHTTPServerValue(v.Type()) {
						g.zeroOrigins = append(g.zeroOrigins, httpServerOrigin{
							pos: name.Pos(), node: httpFlowNode{obj: v}, scopes: slices.Clone(scopes),
						})
					}
				}
			} else if len(s.Values) == 1 && len(s.Names) > 1 {
				for _, name := range s.Names {
					g.recordAssign(name, s.Values[0], token.ASSIGN, s.Pos(), scopes)
				}
			} else {
				for i := 0; i < len(s.Names) && i < len(s.Values); i++ {
					g.recordAssign(s.Names[i], s.Values[i], token.ASSIGN, s.Pos(), scopes)
				}
			}
		case *ast.RangeStmt:
			if containsHTTPServer(g.info.TypeOf(s.X)) {
				src := g.nodeOf(s.X)
				if s.Key != nil && containsHTTPServer(g.info.TypeOf(s.Key)) {
					g.addEdge(src, g.nodeOf(s.Key), s.Pos(), scopes)
				}
				if s.Value != nil && containsHTTPServer(g.info.TypeOf(s.Value)) {
					g.addEdge(src, g.nodeOf(s.Value), s.Pos(), scopes)
				}
			}
		case *ast.SendStmt:
			if containsHTTPServer(g.info.TypeOf(s.Value)) {
				g.addEdge(g.nodeOf(s.Value), g.nodeOf(s.Chan), s.Pos(), scopes)
			}
		case *ast.ReturnStmt:
			if curFnObj != nil {
				for _, res := range s.Results {
					if containsHTTPServer(g.info.TypeOf(res)) {
						g.addEdge(g.nodeOf(res), httpFlowNode{obj: curFnObj}, s.Pos(), scopes)
					}
					if isContextType(g.info.TypeOf(res)) {
						g.ctxReturns[curFnObj] = append(g.ctxReturns[curFnObj], res)
					}
				}
			}
		case *ast.CallExpr:
			var scope ast.Node
			if len(scopes) > 0 {
				scope = scopes[len(scopes)-1]
			}
			g.recordCall(s, scope, parent, scopes)
		}
		return true
	})
}

func (g *httpServerFlow) reachableFrom(start httpFlowNode) map[httpFlowNode]bool {
	seen := map[httpFlowNode]bool{}
	if !start.valid() {
		return seen
	}
	queue := []httpFlowNode{start}
	seen[start] = true
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, edge := range g.edges[cur] {
			if !seen[edge.dst] {
				seen[edge.dst] = true
				queue = append(queue, edge.dst)
			}
		}
	}
	return seen
}

func (g *httpServerFlow) isBoundedCtx(expr ast.Expr, visiting map[types.Object]bool) bool {
	if expr == nil {
		return false
	}
	expr = ast.Unparen(expr)
	switch e := expr.(type) {
	case *ast.CallExpr:
		fn := calleeFunc(e, g.info)
		if fn == nil {
			return false
		}
		if fn.Pkg() != nil && fn.Pkg().Path() == "context" {
			switch fn.Name() {
			case "WithTimeout", "WithDeadline", "WithTimeoutCause", "WithDeadlineCause":
				return true
			case "WithCancel", "WithCancelCause", "WithValue":
				return len(e.Args) > 0 && g.isBoundedCtx(e.Args[0], visiting)
			default:
				return false
			}
		}
		if fn.Pkg() == g.pkg {
			if visiting[fn] {
				return false
			}
			rets := g.ctxReturns[fn]
			if len(rets) == 0 {
				return false
			}
			visiting[fn] = true
			defer delete(visiting, fn)
			for _, r := range rets {
				if !g.isBoundedCtx(r, visiting) {
					return false
				}
			}
			return true
		}
		return false
	case *ast.Ident:
		v, ok := g.info.ObjectOf(e).(*types.Var)
		if !ok || visiting[v] {
			return false
		}
		sources := g.ctxSources[v]
		if len(sources) == 0 {
			return false
		}
		visiting[v] = true
		defer delete(visiting, v)
		for _, src := range sources {
			if !g.isBoundedCtx(src, visiting) {
				return false
			}
		}
		return true
	}
	return false
}

func (g *httpServerFlow) hasCloseFallback(sd httpServerShutdownCall) bool {
	reachable := g.reachableFrom(sd.recv)
	for _, close := range g.closes[sd.fn] {
		if (close.deferred || close.pos > sd.pos) && reachable[close.recv] {
			return true
		}
	}
	return false
}

func buildHTTPServerFlow(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) *httpServerFlow {
	g := &httpServerFlow{
		fset:              fset,
		pkg:               pkg,
		info:              info,
		edges:             map[httpFlowNode][]httpFlowEdge{},
		ptrAliases:        map[httpFlowNode][]httpFlowNode{},
		params:            map[*types.Func][]*types.Var{},
		closes:            map[ast.Node][]httpServerCloseCall{},
		ctxSources:        map[*types.Var][]ast.Expr{},
		ctxReturns:        map[*types.Func][]ast.Expr{},
		initializedFields: map[types.Object]bool{},
	}
	g.collectFuncDecls(files)
	for _, f := range files {
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok {
				fnObj, _ := info.Defs[fd.Name].(*types.Func)
				g.walkNode(fd, fd, fnObj)
				continue
			}
			g.walkNode(decl, nil, nil)
		}
	}
	return g
}

// scanMissingHTTPShutdown rejects all references to net/http's package-level
// serving functions. Each Server allocation and serving method selection must
// reach Shutdown along its receiver's value flow. Shutdown must use a timeout
// or deadline and share a function body with a later or deferred Close on the
// same server. This is a source-order check, not a control-flow proof.
func scanMissingHTTPShutdown(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	g := buildHTTPServerFlow(fset, files, pkg, info)
	for _, use := range g.pkgUses {
		g.findings = append(g.findings, fmt.Sprintf("%s: package-level http.%s has no bounded Shutdown; construct an http.Server and call Shutdown with a deadline", fset.PositionFor(use.pos, false), use.name))
	}

	coveredByLiteral := map[httpFlowNode]bool{}
	for _, lit := range g.literals {
		reach := g.reachableFrom(lit.node)
		for n := range reach {
			coveredByLiteral[n] = true
		}
		if !reach[httpShutdownSink] {
			g.findings = append(g.findings, fmt.Sprintf("%s: http.Server never reaches Shutdown", fset.PositionFor(lit.pos, false)))
		}
	}
	for _, site := range g.serveSites {
		if coveredByLiteral[site.node] {
			continue
		}
		if !g.reachableFrom(site.node)[httpShutdownSink] {
			g.findings = append(g.findings, fmt.Sprintf("%s: served http.Server never reaches Shutdown", fset.PositionFor(site.pos, false)))
		}
	}
	for _, sd := range g.shutdowns {
		if !g.isBoundedCtx(sd.ctx, map[types.Object]bool{}) {
			g.findings = append(g.findings, fmt.Sprintf("%s: http.Server.Shutdown context is not bounded by context.WithTimeout or context.WithDeadline", fset.PositionFor(sd.pos, false)))
		}
		if !g.hasCloseFallback(sd) {
			g.findings = append(g.findings, fmt.Sprintf("%s: http.Server.Shutdown missing Close() fallback in same function", fset.PositionFor(sd.pos, false)))
		}
	}
	return g.findings
}

func TestHTTPServersUseBoundedShutdown(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanMissingHTTPShutdown)

	const cleanServer = `package sample
import ("context"; "net/http"; "time")
func run() {
	s := &http.Server{}
	_ = s.Serve(nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}
}
`
	const testOnlyShutdown = `package sample
import ("context"; "net/http"; "time")
func stop(s *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}
}
`
	imp := importer.ForCompiler(token.NewFileSet(), "source", nil)
	for _, tc := range []struct {
		name, server, extra string
		want                []string
	}{
		{
			name: "bare http.ListenAndServe rejected",
			server: `package sample
import "net/http"
func run() error { return http.ListenAndServe(":8080", nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:27: package-level http.ListenAndServe has no bounded Shutdown; construct an http.Server and call Shutdown with a deadline"},
		},
		{
			name: "bare http.ListenAndServeTLS rejected",
			server: `package sample
import "net/http"
func run() error { return http.ListenAndServeTLS(":8443", "c", "k", nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:27: package-level http.ListenAndServeTLS has no bounded Shutdown; construct an http.Server and call Shutdown with a deadline"},
		},
		{
			name: "bare http.ServeTLS rejected",
			server: `package sample
import "net/http"
func run() error { return http.ServeTLS(nil, nil, "c", "k") }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:27: package-level http.ServeTLS has no bounded Shutdown; construct an http.Server and call Shutdown with a deadline"},
		},
		{
			name: "ServeTLS on supplied server without Shutdown rejected",
			server: `package sample
import "net/http"
func run(s *http.Server) error { return s.ServeTLS(nil, "c", "k") }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:41: served http.Server never reaches Shutdown"},
		},
		{
			name: "ListenAndServeTLS on zero-value server without Shutdown rejected",
			server: `package sample
import "net/http"
func run() error {
	var s http.Server
	return s.ListenAndServeTLS("c", "k")
}
`,
			extra: "package sample",
			want:  []string{"sample/server.go:5:9: served http.Server never reaches Shutdown"},
		},
		{
			name:   "ListenAndServeTLS with bounded Shutdown and Close fallback passes",
			server: strings.Replace(cleanServer, "_ = s.Serve(nil)", `_ = s.ListenAndServeTLS("c", "k")`, 1),
			extra:  "package sample",
		},
		{
			name: "indirect package-level Serve rejected",
			server: `package sample
import "net/http"
func run() { f := http.ListenAndServe; _ = f(":0", nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:19: package-level http.ListenAndServe has no bounded Shutdown; construct an http.Server and call Shutdown with a deadline"},
		},
		{
			name: "new server with Serve method value rejected",
			server: `package sample
import "net/http"
func run() { s := new(http.Server); f := s.Serve; _ = f(nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:19: http.Server never reaches Shutdown"},
		},
		{
			name: "Serve method value on a supplied server rejected",
			server: `package sample
import "net/http"
func run(s *http.Server) { f := s.Serve; _ = f(nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:33: served http.Server never reaches Shutdown"},
		},
		{
			name: "close only server rejected",
			server: `package sample
import httpalias "net/http"
func run() {
	s := &httpalias.Server{}
	_ = s.Serve(nil)
	_ = s.Close()
}
`,
			extra: "package sample",
			want:  []string{"sample/server.go:4:8: http.Server never reaches Shutdown"},
		},
		{
			name:   "second http.Server without Shutdown rejected",
			server: cleanServer,
			extra: `package sample
import "net/http"
func runSecond() {
	s2 := &http.Server{}
	_ = s2.Serve(nil)
	_ = s2.Close()
}
`,
			want: []string{"sample/extra.go:4:9: http.Server never reaches Shutdown"},
		},
		{
			name: "unbounded context.Background in Shutdown rejected",
			server: `package sample
import ("context"; "net/http")
func run() {
	s := &http.Server{}
	_ = s.Serve(nil)
	if err := s.Shutdown(context.Background()); err != nil {
		_ = s.Close()
	}
}
`,
			extra: "package sample",
			want:  []string{"sample/server.go:6:12: http.Server.Shutdown context is not bounded by context.WithTimeout or context.WithDeadline"},
		},
		{
			name: "bounded Shutdown without Close fallback rejected",
			server: `package sample
import ("context"; "net/http"; "time")
func run() {
	s := &http.Server{}
	_ = s.Serve(nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = s.Shutdown(ctx)
}
`,
			extra: "package sample",
			want:  []string{"sample/server.go:8:6: http.Server.Shutdown missing Close() fallback in same function"},
		},
		{
			name: "Close before Shutdown rejected",
			server: strings.Replace(cleanServer, `if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}`, `s.Close(); _ = s.Shutdown(ctx)`, 1),
			extra: "package sample",
			want:  []string{"sample/server.go:8:17: http.Server.Shutdown missing Close() fallback in same function"},
		},
		{
			name: "new server with method value and deferred Close passes",
			server: strings.NewReplacer("&http.Server{}", "new(http.Server)", "_ = s.Serve(nil)", "f := s.Serve; _ = f(nil)", `if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}`, `defer s.Close(); _ = s.Shutdown(ctx)`).Replace(cleanServer),
			extra: "package sample",
		},
		{
			name: "imported server with no literal rejected",
			server: `package sample
import "net/http"
func run(s *http.Server) error { return s.Serve(nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:41: served http.Server never reaches Shutdown"},
		},
		{
			name: "unrelated shutdown does not count",
			server: `package sample
import httpalias "net/http"
func run() {
	s := &httpalias.Server{}
	_ = s.Serve(nil)
	_ = s.Close()
}
`,
			extra: `package sample
type other struct{}
func (other) Shutdown() {}
func stop() { other{}.Shutdown() }
`,
			want: []string{"sample/server.go:4:8: http.Server never reaches Shutdown"},
		},
		{
			name:   "clean bounded Shutdown with Close fallback passes",
			server: cleanServer,
			extra:  "package sample",
			want:   nil,
		},
		{
			name: "bounded helper Shutdown across files passes",
			server: `package sample
import "net/http"
func run() {
	s := &http.Server{}
	_ = s.Serve(nil)
	stopHelper(s)
}
`,
			extra: `package sample
import ("context"; "net/http"; "time")
func stopHelper(s *http.Server) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Second))
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}
}
`,
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := fstest.MapFS{
				"sample/server.go":        {Data: []byte(tc.server)},
				"sample/extra.go":         {Data: []byte(tc.extra)},
				"sample/shutdown_test.go": {Data: []byte(testOnlyShutdown)},
			}
			if got := typedGuardFixture(t, tree, imp, scanMissingHTTPShutdown); !slices.Equal(got, tc.want) {
				t.Errorf("findings = %q, want %q", got, tc.want)
			}
		})
	}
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
					findings = append(findings, fmt.Sprintf("%s:%d: use netroute.AnthropicHost", pos.Filename, pos.Line))
					return false
				}
				if !wireOwner && containsProtocolMarker(val) && containsProtocolMarker(protocolRawSpelling(expr, info, aliases)) {
					pos := fset.Position(e.Pos())
					findings = append(findings, fmt.Sprintf("%s:%d: use the protocol constant from util/wire", pos.Filename, pos.Line))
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
}

func TestProtocolLiteralsSingleOwnerFixture(t *testing.T) {
	t.Parallel()

	// The owner spells the markers itself.
	// A consumer that composes from the owner's constants passes; raw copies,
	// folded spellings, a marker reassembled from fragments hidden beside a
	// wire constant, and local aliases all fail. The stub wire package keeps
	// the fixture independent of what util/wire has landed.
	wireSrc := `package wire
const (
	AnthropicVersion = "2023-06-01"
	OAuthBeta       = "oauth-2025-04-20"
	AnthropicBaseURL    = "https://api.anthropic.com"
)
`
	wirePath := guardModulePrefix + "util/wire"
	fset := token.NewFileSet()
	wireFile, err := parser.ParseFile(fset, "wire.go", wireSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	wirePkg, wireInfo := guardTypeCheck(t, fset, types.Config{Importer: sharedFixtureImporter}, wirePath, []*ast.File{wireFile})
	if got := scanProtocolLiterals(fset, []*ast.File{wireFile}, wirePkg, wireInfo); len(got) != 0 {
		t.Fatalf("protocol owner findings = %v, want none", got)
	}
	const routePath = guardModulePrefix + "netroute"
	routeFile, err := parser.ParseFile(fset, "netroute.go", `package netroute
const AnthropicHost = "api.anthropic.com"
const address = "api.anthropic.com:443"
const foldedAddress = "api.anthropic.com" + ":443"
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	routePkg, routeInfo := guardTypeCheck(t, fset, types.Config{}, routePath, []*ast.File{routeFile})
	if got := scanProtocolLiterals(fset, []*ast.File{routeFile}, routePkg, routeInfo); len(got) != 0 {
		t.Fatalf("hostname owner findings = %v, want none", got)
	}
	imp := guardBuildImporter{external: sharedFixtureImporter, checked: map[string]*types.Package{wirePath: wirePkg, routePath: routePkg}}
	got := typedGuardFixture(t, fstest.MapFS{"pkg/headers.go": {Data: []byte(`package pkg
import (
 "net/url"
 wire "` + wirePath + `"
 "` + routePath + `"
)
var prose = "send the client to https://api.anthropic.com for models"
const folded = "https://" + "api.anthropic.com"
var masked = wire.AnthropicBaseURL + ("oauth-" + "2025-04-20")
var headers = [][2]string{{"anthropic-version", "2023-06-01"}}
var alias = "2023-06-01"
var okPath = wire.AnthropicBaseURL + "/v1/messages"
var okAffix = wire.OAuthBeta + "," + wire.AnthropicVersion
const goodAlias = wire.AnthropicBaseURL
var okClean = "api.example.com"
var okAlias = goodAlias + "/v1/messages"
var okSeparated = "https://" + wire.OAuthBeta + "api.anthropic.com"
var bare = url.URL{Scheme: "https", Host: "api.anthropic.com"}
func foldedHost() string { return "api." + "anthropic.com" }
var ownerHost = netroute.AnthropicHost
var foldedOwnerHost = netroute.AnthropicHost + ""
var hostProse = "could not reach api.anthropic.com"
var foldedProse = "could not reach " + ("api." + "anthropic.com")
// Audit 30 D5: a whole host:port is an endpoint, not prose.
const rawAddress = "api.anthropic.com:443"
const foldedAddress = "api.anthropic.com" + ":443"
const ownerAddress = netroute.AnthropicHost + ":443"
const addressProse = "failed to dial api.anthropic.com:443"
const foldedAddressProse = "failed to dial " + ("api.anthropic.com" + ":443")
const convertedAddressProse = "failed to dial " + string("api.anthropic.com:443")
const emptyPort = "api.anthropic.com:"
const nonASCIIPort = "api.anthropic.com:４４３"
const portWithSuffix = "api.anthropic.com:443/path"
`)}}, imp, scanProtocolLiterals)
	for i, finding := range got {
		got[i] = finding[:strings.LastIndex(finding, ": ")]
	}
	want := []string{"pkg/headers.go:7", "pkg/headers.go:8", "pkg/headers.go:9", "pkg/headers.go:10", "pkg/headers.go:11", "pkg/headers.go:18", "pkg/headers.go:19", "pkg/headers.go:25", "pkg/headers.go:26"}
	if !slices.Equal(got, want) {
		t.Fatalf("protocol literal fixture findings = %v, want %v", got, want)
	}
}
