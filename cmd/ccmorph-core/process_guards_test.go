package main

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

func scanTermSignals(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	values := collectGuardValues(files, pkg, info)
	return scanGuardNodes(fset, files, "util/proc", func(n ast.Node, _ []ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return false
		}
		switch guardMember(guardIdent(call.Fun), info, "os/signal") {
		case "Notify", "NotifyContext":
		default:
			return false
		}
		args := call.Args[1:]
		has := func(args []ast.Expr) bool {
			// os.Interrupt and syscall.SIGINT denote the same member of this set.
			var found uint8
			for _, arg := range args {
				for i, name := range [...]string{"SIGHUP", "SIGTERM", "SIGINT", "SIGQUIT"} {
					if values.matches(arg, true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
						switch id := guardIdent(e); {
						case guardMember(id, info, "syscall") == name:
							return true
						case name == "SIGINT" && guardMember(id, info, "os") == "Interrupt":
							return true
						}
						return false
					}) {
						found |= 1 << i
					}
				}
			}
			return found == 0b1111
		}
		if call.Ellipsis.IsValid() {
			return values.matches(args[0], true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
				if slice, ok := e.(*ast.SliceExpr); ok && slice.Low == nil && slice.High == nil {
					e = ast.Unparen(slice.X) // array[:] or slice[:]
					return values.matches(e, true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
						lit, ok := e.(*ast.CompositeLit)
						return ok && has(literalValues(lit))
					})
				}
				lit, ok := e.(*ast.CompositeLit)
				return ok && has(literalValues(lit))
			})
		}
		return has(args)
	})
}

func literalValues(lit *ast.CompositeLit) []ast.Expr {
	out := make([]ast.Expr, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			elt = kv.Value
		}
		out = append(out, elt)
	}
	return out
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
func register(ch chan os.Signal, ctx context.Context) {
 sig.Notify(ch, s.SIGHUP, s.SIGINT, s.SIGTERM, s.SIGQUIT)
 sig.NotifyContext(ctx, []os.Signal{s.SIGQUIT, s.SIGTERM, os.Interrupt, s.SIGHUP}...)
 sig.Notify(ch, term[:]...)
 for _, s := range []os.Signal{s.SIGINT, s.SIGTERM} {
  if !sig.Ignored(s) { sig.Notify(ch, s) }
 }
 sig.Notify(ch, s.SIGHUP, s.SIGINT, os.Interrupt, s.SIGTERM)
}
`
	assertGuardFixture(t, "pkg/signals.go", fixture, scanTermSignals, 5, 6, 7)
	assertGuardFixture(t, "util/proc/signals.go", fixture, scanTermSignals)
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
	var posOrder []httpFlowNode
	groupAttr := func(e ast.Expr) bool {
		return values.matches(e, true, func(e ast.Expr, visit func(ast.Expr) bool) bool {
			switch e := e.(type) {
			case *ast.UnaryExpr:
				return e.Op == token.AND && visit(e.X)
			case *ast.CompositeLit:
				if namedGuardType(info.TypeOf(e), "syscall", "SysProcAttr") == nil {
					return false
				}
				set := false
				visitStructLiteral(e, info, func(field *types.Var, value ast.Expr) {
					if field != nil && field.Name() == "Setpgid" {
						set = values.matches(value, true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
							v := info.Types[e].Value
							return v != nil && v.Kind() == constant.Bool && constant.BoolVal(v)
						})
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
		state, seen := setups[node]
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
		if !seen {
			posOrder = append(posOrder, node)
		}
		setups[node] = state
	}
	// Resolve a stable pointer copy back to the variable that holds the command.
	var commandNode func(ast.Expr, map[*types.Var]bool) httpFlowNode
	commandNode = func(e ast.Expr, seen map[*types.Var]bool) httpFlowNode {
		e = ast.Unparen(e)
		if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
			return commandNode(u.X, seen)
		}
		if ptr, ok := types.Unalias(info.TypeOf(e)).(*types.Pointer); ok && namedGuardType(ptr.Elem(), "os/exec", "Cmd") != nil {
			if id, ok := e.(*ast.Ident); ok {
				v := guardVar(id, info)
				if v != nil && !seen[v] && !values.unknown[v] && len(values.writes[v]) == 1 {
					if src := values.writes[v][0]; src != nil {
						seen[v] = true
						if node := commandNode(src, seen); node.valid() {
							return node
						}
					}
				}
			}
		}
		switch e := e.(type) {
		case *ast.Ident:
			return httpFlowNode{obj: guardVar(e, info)}
		case *ast.CompositeLit, *ast.CallExpr:
			return httpFlowNode{pos: e.Pos()}
		}
		return httpFlowNode{}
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
						if node := commandNode(sel.X, map[*types.Var]bool{}); node.valid() {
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
	var findings []string
	for _, node := range posOrder {
		s := setups[node]
		if s.setpgid && s.cancel.IsValid() {
			findings = append(findings, fset.PositionFor(s.cancel, false).String())
		}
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
`
	assertGuardFixture(t, "pkg/bounded.go", fixture, scanBoundedCmd, 5, 14, 15)
	assertGuardFixture(t, "util/proc/bounded.go", fixture, scanBoundedCmd)
}
