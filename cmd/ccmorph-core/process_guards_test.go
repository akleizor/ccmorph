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
func scanTermSignalSets(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info, values guardValues) []string {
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
	numbers := map[int64]uint8{}
	for name, bit := range map[string]uint8{"SIGHUP": hup, "SIGTERM": term, "SIGINT": interrupt, "SIGQUIT": quit} {
		if n, ok := syscallTrap(pkg, name); ok {
			numbers[n] = bit
		}
	}
	collect := func(s *scope, n ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			if e, ok := n.(ast.Expr); ok {
				tv := info.Types[e]
				if tv.Value != nil && tv.Value.Kind() == constant.Int && isNamedType(tv.Type, "syscall", "Signal") {
					if n, ok := constant.Int64Val(tv.Value); ok {
						s.mask |= numbers[n]
					}
				}
			}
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
					if isSignalCollection(results.At(i).Type()) {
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

const guardProcPath = "github.com/akleizor/ccmorph/util/proc"

func isSignalCollection(t types.Type) bool {
	var elem types.Type
	switch t := t.Underlying().(type) {
	case *types.Slice:
		elem = t.Elem()
	case *types.Array:
		elem = t.Elem()
	default:
		return false
	}
	return isNamedType(elem, "os", "Signal") || isNamedType(elem, "syscall", "Signal")
}

func isNamedType(t types.Type, path, name string) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Name() == name && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == path
}

// The outer declaration owns callbacks nested in its body. Package-level
// function values are named only when the literal is the variable initializer.
func processGuardOwner(path string, stack []ast.Node, info *types.Info) string {
	for _, node := range stack {
		switch decl := node.(type) {
		case *ast.FuncDecl:
			fn := info.Defs[decl.Name].(*types.Func)
			name := fn.Name()
			if recv := fn.Signature().Recv(); recv != nil {
				typ := types.Unalias(recv.Type())
				if ptr, ok := typ.(*types.Pointer); ok {
					typ = types.Unalias(ptr.Elem())
				}
				name = typ.(*types.Named).Obj().Name() + "." + name
			}
			return path + ":" + name
		case *ast.ValueSpec:
			for i, value := range decl.Values {
				if lit, ok := ast.Unparen(value).(*ast.FuncLit); ok && slices.Contains(stack, ast.Node(lit)) {
					return path + ":" + decl.Names[i].Name
				}
			}
		}
	}
	return path + ":"
}

func processGuardFiles(fset *token.FileSet, files []*ast.File, visit func(string, ast.Node, []ast.Node)) {
	for _, f := range files {
		path := fset.PositionFor(f.Pos(), false).Filename
		if strings.HasPrefix(path, "util/proc/") {
			continue
		}
		ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
			visit(path, n, stack)
			return true
		})
	}
}

func usesTermSignals(call *ast.CallExpr, info *types.Info) bool {
	if len(call.Args) != 2 || !call.Ellipsis.IsValid() {
		return false
	}
	arg, ok := ast.Unparen(call.Args[1]).(*ast.CallExpr)
	return ok && len(arg.Args) == 0 && guardMember(guardIdent(arg.Fun), info, guardProcPath) == "TermSignals"
}

func specialSignalRegistration(owner, registration string, call *ast.CallExpr, info *types.Info) bool {
	if len(call.Args) != 2 {
		return false
	}
	if registration == "NotifyContext" && call.Ellipsis.IsValid() {
		// The launcher leaves inherited ignores in place for HUP and QUIT.
		return owner == "rc/launcher.go:launcherSignalContext"
	}
	if registration != "Notify" || call.Ellipsis.IsValid() {
		return false
	}
	sig := guardMember(guardIdent(call.Args[1]), info, "syscall")
	switch owner {
	case "cli/ui/ui.go:uiTheme.pickKeys":
		return sig == "SIGWINCH" // Redraw the picker on terminal resize.
	case "cli/ops/session.go:claudeSession", "cli/ops/session.go:waitPrivateSession":
		return sig == "SIGPIPE" // Writing a notice to a closed pipe must not kill the session.
	}
	return false
}

func scanTermSignals(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	values := collectGuardValues(files, pkg, info)
	findings := scanTermSignalSets(fset, files, pkg, info, values)
	processGuardFiles(fset, files, func(path string, n ast.Node, stack []ast.Node) {
		switch n := n.(type) {
		case *ast.CallExpr:
			name := guardMember(guardIdent(n.Fun), info, "os/signal")
			if (name == "Notify" || name == "NotifyContext") && !usesTermSignals(n, info) &&
				!specialSignalRegistration(processGuardOwner(path, stack, info), name, n, info) {
				findings = append(findings, fset.PositionFor(n.Pos(), false).String())
			}
		case *ast.Ident:
			name := guardMember(n, info, "os/signal")
			// Passing registration around as a function value would move the
			// call out of the typed chokepoint and hide its signal arguments.
			if (name == "Notify" || name == "NotifyContext") && !directCallOperand(n, stack) {
				findings = append(findings, fset.PositionFor(n.Pos(), false).String())
			}
		}
	})
	return findings
}

// These owners start or signal supervised or interactive groups with their own
// lifecycle. A setup exception does not also grant permission to signal a group.
const (
	groupSetup = 1 << iota
	groupSignal
)

var processGroupOwners = map[string]int{
	"acpbridge/transport.go:startACPClient":       groupSetup,               // Worker transport owns wait and restart.
	"acpbridge/transport.go:acpClient.signalTerm": groupSignal,              // Timestamp the first cancellation.
	"acpbridge/transport.go:reapGroup":            groupSignal,              // Escalate after the remaining cancellation grace.
	"adapter/adapter.go:runCommandContext":        groupSetup,               // Capture streams while supervising the command.
	"cli/add.go:signalChild":                      groupSignal,              // Forward interactive signals to the child or its group.
	"cli/prepare.go:handOffTerminal":              groupSignal,              // Resume the hook after its group takes the foreground.
	"cli/run_setup.go:prelaunchCommand":           groupSetup | groupSignal, // ALRM on deadline, KILL on parent cancellation.
	"quota/refresh.go:refreshAuthDir":             groupSetup,               // Signal-aware refresh owns start and wait.
	"shim/catalogue.go:ModelRoutes.runAdapter":    groupSetup,               // Supervise completion and retain bounded stderr.
	"translator/bridge.go:runBridge":              groupSetup,               // Supervise child alongside the bridge server.
	"util/agymodel/agy.go:AgyOutput":              groupSetup,               // Capture output and supervise group shutdown.
}

func sysProcSetpgid(field *types.Var) bool {
	return field != nil && field.IsField() && field.Name() == "Setpgid" &&
		field.Pkg() != nil && field.Pkg().Path() == "syscall"
}

// Audit the primitives, independently of how a Cmd is stored, configured or
// cancelled. No matching between SysProcAttr, Cancel and the command is needed.
func scanBoundedCmd(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	values := collectGuardValues(files, pkg, info)
	isFalse := func(e ast.Expr) bool {
		return values.matches(e, true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
			v := info.Types[e].Value
			return e == nil || (v != nil && v.Kind() == constant.Bool && !constant.BoolVal(v))
		})
	}
	negativePID := func(e ast.Expr) bool {
		return values.matches(e, false, func(e ast.Expr, visit func(ast.Expr) bool) bool {
			if v := info.Types[e].Value; v != nil && v.Kind() == constant.Int {
				return constant.Sign(v) < 0
			}
			switch e := e.(type) {
			case *ast.UnaryExpr:
				return e.Op == token.SUB || (e.Op == token.ADD && visit(e.X))
			case *ast.BinaryExpr:
				return e.Op == token.SUB && values.stableInt(e.X, 0)
			case *ast.CallExpr:
				return len(e.Args) == 1 && info.Types[e.Fun].IsType() && visit(e.Args[0])
			}
			return false
		})
	}
	var findings []string
	processGuardFiles(fset, files, func(path string, n ast.Node, stack []ast.Node) {
		record := func(pos token.Pos, operation int) {
			if processGroupOwners[processGuardOwner(path, stack, info)]&operation == 0 {
				findings = append(findings, fset.PositionFor(pos, false).String())
			}
		}
		switch n := n.(type) {
		case *ast.CompositeLit:
			visitStructLiteral(n, info, func(field *types.Var, rhs ast.Expr) {
				if sysProcSetpgid(field) && !isFalse(rhs) {
					record(rhs.Pos(), groupSetup)
				}
			})
		case *ast.AssignStmt:
			if n.Tok != token.ASSIGN {
				return
			}
			for i, lhs := range n.Lhs {
				if sysProcSetpgid(guardVar(lhs, info)) && (len(n.Lhs) != len(n.Rhs) || !isFalse(n.Rhs[i])) {
					record(lhs.Pos(), groupSetup)
				}
			}
		case *ast.CallExpr:
			if len(n.Args) == 2 && values.matches(n.Fun, false, func(e ast.Expr, _ func(ast.Expr) bool) bool {
				return guardMember(guardIdent(e), info, "syscall") == "Kill"
			}) && negativePID(n.Args[0]) {
				record(n.Pos(), groupSignal)
			}
		}
	})
	return findings
}

func TestBoundedCmdSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanBoundedCmd)
}

func processFixtureImporter(t *testing.T) types.Importer {
	t.Helper()
	fset := token.NewFileSet()
	decl, err := parser.ParseFile(fset, "util/proc/proc.go", `package proc
import ("context"; "os"; "os/exec"; "time")
func TermSignals() []os.Signal
func BoundedCmd(context.Context, string, ...string) *exec.Cmd
func IsolateCmd(*exec.Cmd) *exec.Cmd
func IsolateGracefulCmd(*exec.Cmd, time.Duration) *exec.Cmd
func StopGroup(int, <-chan struct{}, time.Duration)
func DrainGroup(int, time.Duration)
`, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	procPkg, _ := guardTypeCheck(t, fset, types.Config{Importer: sharedFixtureImporter}, guardProcPath, []*ast.File{decl})
	return guardBuildImporter{external: sharedFixtureImporter, checked: map[string]*types.Package{guardProcPath: procPkg}}
}

func TestBoundedCmdSingleOwnerFixture(t *testing.T) {
	t.Parallel()
	const fixture = `package fixture
import ("os/exec"; s "syscall")
func makeAttr() *s.SysProcAttr { return &s.SysProcAttr{Setpgid: true} }
func setAttr(a *s.SysProcAttr) { a.Setpgid = true }
func killGroup(pid int) error { return s.Kill(-pid, s.SIGTERM) }
type worker struct { cmd *exec.Cmd }
func (w worker) setup(pid int) {
 w.cmd.SysProcAttr = &s.SysProcAttr{Setpgid: true}
 w.cmd.Cancel = func() error { return killGroup(pid) }
}
func zeroMinus(pid int) { _ = s.Kill(0 - pid, s.SIGKILL) }
func localTarget(pid int) {
 const zero = 0
 target := zero - pid
 _ = s.Kill(target, s.SIGTERM)
}
const group = -42
func constantTarget() { _ = s.Kill(group, s.SIGTERM) }
type embedded struct { s.SysProcAttr }
func (e *embedded) setup() { e.Setpgid = true }
func singlePID(pid int) { _ = s.Kill(pid, s.SIGTERM) }
func disabled(a *s.SysProcAttr) {
 a.Setpgid = false
 _ = s.SysProcAttr{Setpgid: false}
}
`
	assertGuardFixture(t, "pkg/bounded.go", fixture, scanBoundedCmd, 3, 4, 5, 8, 11, 15, 18, 20)
	assertGuardFixture(t, "util/proc/bounded.go", fixture, scanBoundedCmd)

	const canonical = `package fixture
import ("context"; "os/exec"; p "` + guardProcPath + `")
func run(ctx context.Context, cmd *exec.Cmd, pid int, done <-chan struct{}) {
 _ = p.BoundedCmd(ctx, "helper")
 _ = p.IsolateCmd(cmd)
 _ = p.IsolateGracefulCmd(cmd, 0)
 p.StopGroup(pid, done, 0)
 p.DrainGroup(pid, 0)
}
`
	got := typedGuardFixture(t, fstest.MapFS{"pkg/shared.go": {Data: []byte(canonical)}}, processFixtureImporter(t), scanBoundedCmd)
	if len(got) != 0 {
		t.Fatalf("shared process operations flagged: %v", got)
	}
}

func TestTermSignalsSingleOwnerFixture(t *testing.T) {
	t.Parallel()
	const fixture = `package fixture
import ("context"; "os"; sig "os/signal"; s "syscall")
func numeric(ch chan os.Signal, n int) { sig.Notify(ch, s.Signal(n)) }
func noSignals(ch chan os.Signal) { sig.Notify(ch) }
func first() []os.Signal { return []os.Signal{s.SIGHUP, os.Interrupt} }
func second() []os.Signal { return []os.Signal{s.SIGQUIT, s.SIGTERM} }
func split(ch chan os.Signal) { sig.Notify(ch, append(first(), second()...)...) }
func array() [4]os.Signal { return [4]os.Signal{s.SIGQUIT, s.SIGTERM, os.Interrupt, s.SIGHUP} }
var saved = array()
func fromArray(ch chan os.Signal) { sig.Notify(ch, saved[:]...) }
func direct(ctx context.Context) {
 sig.NotifyContext(ctx, s.SIGQUIT, s.SIGTERM, os.Interrupt, s.SIGHUP)
}
func nonstandard(ch chan os.Signal) { sig.Notify(ch, s.SIGWINCH) }
func duplicateInterrupt() []os.Signal { return []os.Signal{s.SIGHUP, s.SIGINT, os.Interrupt, s.SIGTERM} }
func numericSet() []os.Signal { return []os.Signal{s.Signal(1), s.Signal(2), s.Signal(3), s.Signal(15)} }
var indirect = sig.Notify
`
	assertGuardFixture(t, "pkg/signals.go", fixture, scanTermSignals, 7, 8, 9, 10, 11, 16, 3, 4, 7, 10, 12, 14, 17)
	assertGuardFixture(t, "util/proc/signals.go", fixture, scanTermSignals)

	const canonical = `package fixture
import ("context"; "os"; sig "os/signal"; s "syscall"; p "` + guardProcPath + `")
func direct(ch chan os.Signal, ctx context.Context) {
 sig.Notify(ch, p.TermSignals()...)
 sig.NotifyContext(ctx, p.TermSignals()...)
}
type uiTheme struct{}
func (uiTheme) pickKeys(ch chan os.Signal) { sig.Notify(ch, s.SIGWINCH) }
`
	got := typedGuardFixture(t, fstest.MapFS{"cli/ui/ui.go": {Data: []byte(canonical)}}, processFixtureImporter(t), scanTermSignals)
	if len(got) != 0 {
		t.Fatalf("shared termination signals or picker resize flagged: %v", got)
	}
}
