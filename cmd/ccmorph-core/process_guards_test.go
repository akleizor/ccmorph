package main

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// Track the set of termination signals named by each function or package
// initializer, independent of how the set is assembled or registered.
func scanTermSignals(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	const (
		hup = 1 << iota
		term
		interrupt
		quit
		all = hup | term | interrupt | quit
	)
	type scope struct {
		pos  token.Pos
		mask uint8
		refs []types.Object
	}
	var scopes []*scope
	bindings := map[types.Object]*scope{}
	collect := func(s *scope, n ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false // Each function literal has its own scope.
			case *ast.Ident:
				switch guardMember(n, info, "syscall") {
				case "SIGHUP":
					s.mask |= hup
				case "SIGTERM":
					s.mask |= term
				case "SIGINT":
					s.mask |= interrupt
				case "SIGQUIT":
					s.mask |= quit
				}
				if guardMember(n, info, "os") == "Interrupt" {
					s.mask |= interrupt
				}
				if obj := info.Uses[n]; obj != nil && obj.Pkg() == pkg {
					if fn, ok := obj.(*types.Func); ok {
						s.refs = append(s.refs, fn.Origin())
					} else if obj.Parent() == pkg.Scope() {
						s.refs = append(s.refs, obj)
					}
				}
			}
			return true
		})
	}
	values := collectGuardValues(files, pkg, info)
	for _, f := range files {
		if strings.HasPrefix(fset.PositionFor(f.Pos(), false).Filename, "util/proc/") {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			var s *scope
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Body == nil {
					return true
				}
				s = &scope{pos: n.Pos()}
				collect(s, n.Body)
				fn := info.Defs[n.Name].(*types.Func)
				results := fn.Signature().Results()
				for i := range results.Len() {
					if slice, ok := results.At(i).Type().Underlying().(*types.Slice); ok &&
						(namedGuardType(slice.Elem(), "os", "Signal") != nil || namedGuardType(slice.Elem(), "syscall", "Signal") != nil) {
						bindings[fn] = s
						break
					}
				}
			case *ast.FuncLit:
				s = &scope{pos: n.Pos()}
				collect(s, n.Body)
			case *ast.ValueSpec:
				for i, id := range n.Names {
					obj := info.Defs[id]
					if obj == nil || obj.Parent() != pkg.Scope() {
						continue
					}
					value := &scope{pos: id.Pos()}
					if v, ok := obj.(*types.Var); ok {
						for _, expr := range values.writes[v] {
							if expr != nil {
								collect(value, expr)
							}
						}
					} else if i < len(n.Values) {
						collect(value, n.Values[i])
					}
					bindings[obj] = value
					scopes = append(scopes, value)
				}
				return true
			default:
				return true
			}
			scopes = append(scopes, s)
			return true
		})
	}
	// Propagate through aliases and helpers, including recursive dependencies.
	for changed := true; changed; {
		changed = false
		for _, s := range scopes {
			before := s.mask
			for _, ref := range s.refs {
				if source := bindings[ref]; source != nil {
					s.mask |= source.mask
				}
			}
			changed = changed || s.mask != before
		}
	}
	var findings []string
	for _, s := range scopes {
		if s.mask == all {
			findings = append(findings, fset.PositionFor(s.pos, false).String())
		}
	}
	return findings
}

func TestTermSignalsSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanTermSignals)
}

func TestTermSignalsSingleOwnerFixture(t *testing.T) {
	t.Parallel()
	const fixture = `package fixture
import ("context"; "os"; sig "os/signal"; s "syscall")
var term = [...]os.Signal{s.SIGQUIT, s.SIGTERM, os.Interrupt, s.SIGHUP}
func direct(ch chan os.Signal, ctx context.Context) {
 sig.Notify(ch, s.SIGHUP, s.SIGINT, s.SIGTERM, s.SIGQUIT)
 sig.NotifyContext(ctx, []os.Signal{s.SIGQUIT, s.SIGTERM, os.Interrupt, s.SIGHUP}...)
}
func array(ch chan os.Signal) { sig.Notify(ch, term[:]...) }
func helper() []os.Signal { return []os.Signal{s.SIGTERM, s.SIGINT, s.SIGHUP, s.SIGQUIT} }
func fromHelper(ch chan os.Signal) { sig.Notify(ch, helper()...) }
func loop(ch chan os.Signal) {
 for _, signal := range []os.Signal{s.SIGTERM, s.SIGINT, s.SIGHUP, s.SIGQUIT} { sig.Notify(ch, signal) }
}
func split(ch chan os.Signal) {
 sig.Notify(ch, s.SIGINT, s.SIGTERM)
 sig.Notify(ch, s.SIGHUP, s.SIGQUIT)
}
func appended(ch chan os.Signal) {
 sigs := append([]os.Signal{s.SIGINT, s.SIGTERM}, s.SIGHUP, s.SIGQUIT)
 sig.Notify(ch, sigs...)
}
var first = []s.Signal{s.SIGTERM, s.SIGQUIT}
var second = []s.Signal{s.SIGHUP}
func partial() []s.Signal { return append(first, second...) }
func combined() []s.Signal { return append(partial(), s.SIGINT) }
func partialRegistration(ch chan os.Signal) {
 sig.Notify(ch, s.SIGWINCH)
 sig.Notify(ch, s.SIGTERM)
 sig.Notify(ch, s.SIGHUP, s.SIGTERM)
}
func duplicateInterrupt(ch chan os.Signal) { sig.Notify(ch, s.SIGHUP, s.SIGINT, os.Interrupt, s.SIGTERM) }
`
	assertGuardFixture(t, "pkg/signals.go", fixture, scanTermSignals, 3, 4, 8, 9, 10, 11, 14, 18, 25)
	assertGuardFixture(t, "util/proc/signals.go", fixture, scanTermSignals)

	const procPath = "github.com/akleizor/ccmorph/util/proc"
	fset := token.NewFileSet()
	decl, err := parser.ParseFile(fset, "util/proc/proc.go", `package proc; import "os"; func TermSignals() []os.Signal`, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	procPkg, _ := guardTypeCheck(t, fset, types.Config{Importer: sharedFixtureImporter}, procPath, []*ast.File{decl})
	imp := guardBuildImporter{external: sharedFixtureImporter, checked: map[string]*types.Package{procPath: procPkg}}
	got := typedGuardFixture(t, fstest.MapFS{"pkg/signals.go": {Data: []byte(`package fixture
import ("os"; "os/signal"; "syscall"; "` + procPath + `")
func direct(ch chan os.Signal) { signal.Notify(ch, proc.TermSignals()...) }
func filtered(ch chan os.Signal) {
 for _, sig := range proc.TermSignals() {
  if sig != syscall.SIGHUP { signal.Notify(ch, sig) }
 }
}
`)}}, imp, scanTermSignals)
	if len(got) != 0 {
		t.Fatalf("shared termination signals flagged: %v", got)
	}
}

func namedGuardType(typ types.Type, path, name string) *types.Named {
	named, ok := types.Unalias(typ).(*types.Named)
	if ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == path && named.Obj().Name() == name {
		return named
	}
	return nil
}

// Match the two writes on the same command, not merely in the same function.
// Track literal origins and simple variable aliases; this is not pointer analysis.
func scanBoundedCmd(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	values := collectGuardValues(files, pkg, info)
	bodies := map[*types.Func]*ast.BlockStmt{}
	for _, file := range files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				bodies[info.Defs[fn.Name].(*types.Func)] = fn.Body
			}
		}
	}
	type setup struct {
		setpgid bool
		cancel  token.Pos
	}
	setups := map[httpFlowNode]setup{}
	groupAttrs := map[httpFlowNode]bool{}
	isTrue := func(e ast.Expr) bool {
		return values.matches(e, true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
			v := info.Types[e].Value
			return v != nil && v.Kind() == constant.Bool && constant.BoolVal(v)
		})
	}
	groupAttr := func(e ast.Expr) bool {
		return values.matches(e, true, func(e ast.Expr, visit func(ast.Expr) bool) bool {
			switch e := e.(type) {
			case *ast.UnaryExpr:
				return e.Op == token.AND && visit(e.X)
			case *ast.Ident:
				return groupAttrs[httpFlowNode{obj: guardVar(e, info)}]
			case *ast.CallExpr:
				return groupAttrs[httpFlowNode{pos: e.Pos()}]
			case *ast.CompositeLit:
				if groupAttrs[httpFlowNode{pos: e.Pos()}] {
					return true
				}
				if namedGuardType(info.TypeOf(e), "syscall", "SysProcAttr") == nil {
					return false
				}
				set := false
				visitStructLiteral(e, info, func(field *types.Var, value ast.Expr) {
					if field != nil && field.Name() == "Setpgid" {
						set = isTrue(value)
					}
				})
				return set
			}
			return false
		})
	}
	killsGroup := func(e ast.Expr) bool {
		return values.matches(e, true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
			var body *ast.BlockStmt
			if lit, ok := e.(*ast.FuncLit); ok {
				body = lit.Body
			} else {
				body = bodies[guardFunc(e, info)]
			}
			if body == nil {
				return false
			}
			found := false
			ast.Inspect(body, func(n ast.Node) bool {
				if _, nested := n.(*ast.FuncLit); nested || found {
					return false
				}
				call, ok := n.(*ast.CallExpr)
				if !ok || guardMember(guardIdent(call.Fun), info, "syscall") != "Kill" {
					return true
				}
				// A cancellation handler that selects a different signal for a different
				// path does not reproduce the fixed-SIGKILL policy of proc.IsolateCmd.
				sigkill, ok := syscallTrap(pkg, "SIGKILL")
				if !ok || !values.stableInt(call.Args[1], sigkill) {
					return true
				}
				found = values.matches(call.Args[0], true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
					if v := info.Types[e].Value; v != nil && v.Kind() == constant.Int {
						return constant.Sign(v) < 0
					}
					u, ok := e.(*ast.UnaryExpr)
					return ok && u.Op == token.SUB
				})
				return !found
			})
			return found
		})
	}
	record := func(node httpFlowNode, field *types.Var, rhs ast.Expr, pos token.Pos) {
		if field == nil || field.Pkg() == nil || field.Pkg().Path() != "os/exec" {
			return
		}
		state := setups[node]
		switch field.Name() {
		case "SysProcAttr":
			state.setpgid = state.setpgid || groupAttr(rhs)
		case "Cancel":
			if !state.cancel.IsValid() && killsGroup(rhs) {
				state.cancel = pos
			}
		default:
			return
		}
		setups[node] = state
	}
	fieldOf := func(e ast.Expr, path, typ, name string) *ast.SelectorExpr {
		sel, _ := ast.Unparen(e).(*ast.SelectorExpr)
		selection := info.Selections[sel]
		if selection == nil || selection.Kind() != types.FieldVal || selection.Obj().Name() != name {
			return nil
		}
		recv := selection.Recv()
		if ptr, ok := types.Unalias(recv).(*types.Pointer); ok {
			recv = ptr.Elem()
		}
		if namedGuardType(recv, path, typ) == nil {
			return nil
		}
		return sel
	}
	// Resolve stable pointer copies back to their command or attribute origin.
	var origin func(ast.Expr, map[*types.Var]bool) httpFlowNode
	origin = func(e ast.Expr, seen map[*types.Var]bool) httpFlowNode {
		e = ast.Unparen(e)
		if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
			return origin(u.X, seen)
		}
		if _, ok := types.Unalias(info.TypeOf(e)).(*types.Pointer); ok {
			if id, ok := e.(*ast.Ident); ok {
				v := guardVar(id, info)
				if v != nil && !seen[v] && !values.unknown[v] && len(values.writes[v]) == 1 {
					if src := values.writes[v][0]; src != nil {
						seen[v] = true
						if node := origin(src, seen); node.valid() {
							return node
						}
					}
				}
			}
		}
		if attr := fieldOf(e, "os/exec", "Cmd", "SysProcAttr"); attr != nil {
			// Key writes through this field (or a local alias of it) by command.
			return origin(attr.X, seen)
		}
		switch e := e.(type) {
		case *ast.Ident:
			return httpFlowNode{obj: guardVar(e, info)}
		case *ast.CompositeLit, *ast.CallExpr:
			return httpFlowNode{pos: e.Pos()}
		}
		return httpFlowNode{}
	}
	// Collect field writes before matching Cmd setups: an attribute can be
	// mutated either before or after it is attached to the command.
	for _, f := range files {
		if strings.HasPrefix(fset.PositionFor(f.Pos(), false).Filename, "util/proc/") {
			continue
		}
		for node := range ast.Preorder(f) {
			n, ok := node.(*ast.AssignStmt)
			if !ok || n.Tok != token.ASSIGN || len(n.Lhs) != len(n.Rhs) {
				continue
			}
			for i, lhs := range n.Lhs {
				sel := fieldOf(lhs, "syscall", "SysProcAttr", "Setpgid")
				if sel == nil || !isTrue(n.Rhs[i]) {
					continue
				}
				if attr := origin(sel.X, map[*types.Var]bool{}); attr.valid() {
					groupAttrs[attr] = true
				}
			}
		}
	}
	for _, f := range files {
		if strings.HasPrefix(fset.PositionFor(f.Pos(), false).Filename, "util/proc/") {
			continue
		}
		for n := range ast.Preorder(f) {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if n.Tok != token.ASSIGN || len(n.Lhs) != len(n.Rhs) {
					continue
				}
				for i, lhs := range n.Lhs {
					if sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr); ok {
						field := guardVar(sel, info)
						if field == nil || field.Pkg() == nil || field.Pkg().Path() != "os/exec" || (field.Name() != "SysProcAttr" && field.Name() != "Cancel") {
							continue
						}
						if node := origin(sel.X, map[*types.Var]bool{}); node.valid() {
							record(node, field, n.Rhs[i], sel.Pos())
						}
					}
				}
			case *ast.CompositeLit:
				if namedGuardType(info.TypeOf(n), "os/exec", "Cmd") == nil {
					continue
				}
				visitStructLiteral(n, info, func(field *types.Var, rhs ast.Expr) { record(httpFlowNode{pos: n.Pos()}, field, rhs, n.Pos()) })
			}
		}
	}
	var positions []token.Pos
	for cmd, s := range setups {
		if s.cancel.IsValid() && (s.setpgid || groupAttrs[cmd]) {
			positions = append(positions, s.cancel)
		}
	}
	slices.Sort(positions)
	var findings []string
	for _, pos := range positions {
		findings = append(findings, fset.PositionFor(pos, false).String())
	}
	return findings
}

func TestBoundedCmdSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanBoundedCmd)
}

func TestBoundedCmdSingleOwnerFixture(t *testing.T) {
	t.Parallel()
	const fixture = `package fixture
import ("os/exec"; s "syscall")
func run(cmd, other *exec.Cmd, pid int) {
 cmd.SysProcAttr = &s.SysProcAttr{Setpgid: true}
 cmd.Cancel = func() error { return s.Kill(-pid, s.SIGKILL) }
 other.Cancel = func() error { return s.Kill(-pid, s.SIGKILL) }
 isolated := &exec.Cmd{SysProcAttr: &s.SysProcAttr{Setpgid: true}}
 isolated.Cancel = func() error { return s.Kill(pid, s.SIGKILL) }
 term := &exec.Cmd{SysProcAttr: &s.SysProcAttr{Setpgid: true}}
 term.Cancel = func() error { return s.Kill(-pid, s.SIGTERM) }
 attrs := &s.SysProcAttr{Setpgid: true}
 a := &exec.Cmd{SysProcAttr: attrs}
 alias := a
 alias.Cancel = func() error { return s.Kill(-pid, s.SIGKILL) }
 _ = &exec.Cmd{SysProcAttr: attrs, Cancel: func() error { return s.Kill(-pid, s.SIGKILL) }}
}
func field(cmd, other *exec.Cmd, pid int) {
 cmd.SysProcAttr = new(s.SysProcAttr)
 cmd.SysProcAttr.Setpgid = true
 cmd.Cancel = func() error { return s.Kill(-pid, s.SIGKILL) }
 other.Cancel = func() error { return s.Kill(-pid, s.SIGKILL) }
}
func local(cmd, other *exec.Cmd, pid int) {
 attr := new(s.SysProcAttr)
 attr.Setpgid = true
 cmd.SysProcAttr = attr
 cmd.Cancel = func() error { return s.Kill(-pid, s.SIGKILL) }
 other.SysProcAttr = new(s.SysProcAttr)
 other.SysProcAttr.Setpgid = false
 other.Cancel = func() error { return s.Kill(-pid, s.SIGKILL) }
}
`
	assertGuardFixture(t, "pkg/bounded.go", fixture, scanBoundedCmd, 5, 14, 15, 20, 27)
	assertGuardFixture(t, "util/proc/bounded.go", fixture, scanBoundedCmd)
}
