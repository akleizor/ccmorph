package main

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"
)

const (
	guardProcPath   = "github.com/akleizor/ccmorph/util/proc"
	authCommandPath = "github.com/akleizor/ccmorph/cli/gatewayd"
	cliPackagePath  = "github.com/akleizor/ccmorph/cli"
	leaseClientPath = "github.com/akleizor/ccmorph/util/daemonclient"
)

func isPtrTo(t types.Type, pkg, name string) bool {
	p, ok := t.(*types.Pointer)
	return ok && isNamedType(p.Elem(), pkg, name)
}

func guardOwner(path string, stack []ast.Node, info *types.Info) string {
	for _, node := range stack {
		switch d := node.(type) {
		case *ast.FuncDecl:
			fn := info.Defs[d.Name].(*types.Func)
			if r := fn.Signature().Recv(); r != nil {
				t := types.Unalias(r.Type())
				if p, ok := t.(*types.Pointer); ok {
					t = types.Unalias(p.Elem())
				}
				return path + ":" + t.(*types.Named).Obj().Name() + "." + fn.Name()
			}
			return path + ":" + fn.Name()
		case *ast.ValueSpec:
			for i, v := range d.Values {
				if call, ok := ast.Unparen(v).(*ast.CallExpr); ok {
					v = call.Fun
				}
				if lit, ok := ast.Unparen(v).(*ast.FuncLit); ok && slices.Contains(stack, ast.Node(lit)) {
					return path + ":" + d.Names[i].Name
				}
			}
		}
	}
	return path + ":"
}

func procFiles(fset *token.FileSet, files []*ast.File, visit func(string, ast.Node, []ast.Node)) {
	for _, f := range files {
		if path := fset.PositionFor(f.Pos(), false).Filename; !strings.HasPrefix(path, "util/proc/") {
			ast.PreorderStack(f, nil, func(n ast.Node, s []ast.Node) bool { visit(path, n, s); return true })
		}
	}
}

func int64Val(v constant.Value) (int64, bool) {
	if v == nil || v.Kind() != constant.Int {
		return 0, false
	}
	return constant.Int64Val(v)
}

func trapSet(pkg *types.Package, names ...string) map[int64]string {
	traps := map[int64]string{}
	for _, imp := range pkg.Imports() {
		if imp.Path() != "syscall" && imp.Path() != "golang.org/x/sys/unix" {
			continue
		}
		for _, name := range names {
			if c, ok := imp.Scope().Lookup(name).(*types.Const); ok {
				if v, ok := constant.Int64Val(c.Val()); ok && traps[v] == "" {
					traps[v] = imp.Name() + "." + name
				}
			}
		}
	}
	return traps
}

func rawSyscall(id *ast.Ident, info *types.Info) string {
	fn, ok := info.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Parent() != fn.Pkg().Scope() || (fn.Pkg().Path() != "syscall" && fn.Pkg().Path() != "golang.org/x/sys/unix") {
		return ""
	}
	if slices.Contains([]string{"Syscall", "Syscall6", "RawSyscall", "RawSyscall6", "Syscall9", "AllThreadsSyscall", "AllThreadsSyscall6"}, fn.Name()) {
		return fn.Name()
	}
	return ""
}

func groupField(f *types.Var) string {
	if f != nil && f.IsField() && f.Pkg() != nil && f.Pkg().Path() == "syscall" && (f.Name() == "Setpgid" || f.Name() == "Foreground" || f.Name() == "Setsid") {
		return f.Name()
	}
	return ""
}

func visitGroupSetups(n ast.Node, info *types.Info, visit func(string, token.Pos)) {
	check := func(f *types.Var, rhs ast.Expr, pos token.Pos) {
		if name := groupField(f); name != "" && (rhs == nil || info.Types[ast.Unparen(rhs)].Value == nil || info.Types[ast.Unparen(rhs)].Value.Kind() != constant.Bool || constant.BoolVal(info.Types[ast.Unparen(rhs)].Value)) {
			visit(name, pos)
		}
	}
	switch x := n.(type) {
	case *ast.CompositeLit:
		visitStructLiteral(x, info, func(f *types.Var, rhs ast.Expr) { check(f, rhs, rhs.Pos()) })
	case *ast.AssignStmt:
		for i, lhs := range x.Lhs {
			if x.Tok == token.ASSIGN {
				var rhs ast.Expr
				if len(x.Lhs) == len(x.Rhs) {
					rhs = x.Rhs[i]
				}
				check(guardVar(lhs, info), rhs, lhs.Pos())
			}
		}
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			check(guardVar(x.X, info), nil, x.Pos())
		}
	}
}

func scanTermSignals(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	bits := map[string]uint8{"SIGHUP": 1, "SIGTERM": 2, "SIGINT": 4, "SIGQUIT": 8}
	nums := map[int64]uint8{}
	for name, bit := range bits {
		if v, ok := syscallTrap(pkg, name); ok {
			nums[v] = bit
		}
	}
	allFour := func(n ast.Node) bool {
		var mask uint8
		ast.Inspect(n, func(cur ast.Node) bool {
			if cur == n {
				return true
			}
			if _, ok := cur.(*ast.FuncLit); ok {
				return false
			}
			if e, ok := cur.(ast.Expr); ok && isNamedType(info.Types[e].Type, "syscall", "Signal") {
				if v, ok := int64Val(info.Types[e].Value); ok {
					mask |= nums[v]
				}
			}
			if id, ok := cur.(*ast.Ident); ok {
				mask |= bits[guardMember(id, info, "syscall")]
				if guardMember(id, info, "os") == "Interrupt" {
					mask |= bits["SIGINT"]
				}
			}
			return true
		})
		return mask == 15
	}
	var out []string
	procFiles(fset, files, func(path string, n ast.Node, stack []ast.Node) {
		add := func(pos token.Pos) { out = append(out, fset.PositionFor(pos, false).String()) }
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Body != nil && allFour(x.Body) {
				add(x.Pos())
			}
		case *ast.FuncLit:
			if allFour(x.Body) {
				add(x.Pos())
			}
		case *ast.ValueSpec:
			for i, id := range x.Names {
				if obj := info.Defs[id]; obj != nil && obj.Parent() == pkg.Scope() && i < len(x.Values) && allFour(x.Values[i]) {
					add(id.Pos())
				}
			}
		case *ast.CallExpr:
			name := guardMember(guardIdent(x.Fun), info, "os/signal")
			if name != "Notify" && name != "NotifyContext" {
				return
			}
			owner := guardOwner(path, stack, info)
			if len(x.Args) == 2 && x.Ellipsis.IsValid() {
				arg, _ := ast.Unparen(x.Args[1]).(*ast.CallExpr)
				if (arg != nil && len(arg.Args) == 0 && guardMember(guardIdent(arg.Fun), info, guardProcPath) == "TermSignals") || (name == "NotifyContext" && owner == "rc/launcher.go:launcherSignalContext") {
					return
				}
			} else if name == "Notify" && len(x.Args) == 2 {
				sig := guardMember(guardIdent(x.Args[1]), info, "syscall")
				if (owner == "cli/ui/ui.go:uiTheme.pickKeys" && sig == "SIGWINCH") || ((owner == "cli/ops/session.go:claudeSession" || owner == "cli/ops/session.go:waitPrivateSession") && sig == "SIGPIPE") {
					return
				}
			}
			add(x.Pos())
		case *ast.Ident:
			if name := guardMember(x, info, "os/signal"); (name == "Notify" || name == "NotifyContext") && !directCallOperand(x, stack) {
				add(x.Pos())
			}
		}
	})
	return out
}

func TestTermSignalsSingleOwner(t *testing.T) { t.Parallel(); walkTypedPackages(t, scanTermSignals) }

const (
	groupSetup = 1 << iota
	groupSignal
)

var processGroupOwners = map[string]int{
	"acpbridge/transport.go:startACPClient": groupSetup, "acpbridge/transport.go:acpClient.signalTerm": groupSignal,
	"adapter/adapter.go:runCommandContext": groupSetup, "cli/add.go:signalChild": groupSignal,
	"cli/prepare.go:prepare": groupSetup, "cli/prepare.go:handOffTerminal": groupSignal,
	"cli/run_setup.go:prelaunchCommand": groupSetup | groupSignal, "quota/refresh.go:refreshAuthDir": groupSetup,
	"shim/catalogue.go:ModelRoutes.runAdapter": groupSetup, "translator/bridge.go:runBridge": groupSetup,
	"util/agymodel/agy.go:AgyOutput": groupSetup,
}

var detachedSessionOwners = map[string]bool{
	"adapter/proc.go:watchChild": true, "cli/ops/adapter_start.go:startAdapterCmd": true,
	"cli/run_bridge.go:adapterSession.routeHold": true, "rc/launcher.go:launcherSession.startProxy": true,
	"rc/route_watcher.go:RouteWatcher.Retire": true, "util/bridge/bridge.go:serveBridge": true,
	"util/daemonclient/daemonclient.go:spawnDaemonChild": true,
}

func scanBoundedCmd(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	blocked := trapSet(pkg, "SYS_KILL", "SYS_SETSID", "SYS_SETPGID", "SYS_EXIT", "SYS_EXIT_GROUP", "SYS_EXECVE")
	prim := func(id *ast.Ident) string {
		if guardMember(id, info, "os") == "FindProcess" {
			return "FindProcess"
		}
		if n := guardMember(id, info, "syscall"); n == "Kill" || n == "Setpgid" || n == "Setsid" {
			return n
		}
		return rawSyscall(id, info)
	}
	reraiseOK := func(owner string, c *ast.CallExpr, s []ast.Node) bool {
		if (owner != "cli/launch.go:sessionState.signals" && owner != "cli/verbs.go:verbCLI.use") || len(s) < 2 {
			return false
		}
		b, _ := s[len(s)-2].(*ast.BlockStmt)
		st, _ := s[len(s)-1].(ast.Stmt)
		if b == nil {
			return false
		}
		if i := slices.Index(b.List, st); i > 0 {
			if e, ok := b.List[i-1].(*ast.ExprStmt); ok {
				r, ok := ast.Unparen(e.X).(*ast.CallExpr)
				return ok && guardMember(guardIdent(r.Fun), info, "os/signal") == "Reset" && len(r.Args) == 1 && guardVar(r.Args[0], info) != nil && guardVar(r.Args[0], info) == guardVar(c.Args[1], info)
			}
		}
		return false
	}
	pidOK := func(owner, op string, c *ast.CallExpr) bool {
		a := ast.Unparen(c.Args[0])
		if v, ok := int64Val(info.Types[a].Value); ok && v > 0 {
			return true
		}
		if k, ok := a.(*ast.CallExpr); ok && guardMember(guardIdent(k.Fun), info, "os") == "Getppid" {
			return true
		}
		if sel, ok := a.(*ast.SelectorExpr); ok && sel.Sel.Name == "Pid" && isPtrTo(types.Unalias(info.TypeOf(sel.X)), "os", "Process") {
			return true
		}
		id, ok := a.(*ast.Ident)
		if op == "FindProcess" {
			return ok && id.Name == "pid" && owner == "rc/hosts.go:hostsSupervisor.adopt"
		}
		sig := guardMember(guardIdent(c.Args[1]), info, "syscall")
		return ok && id.Name == "pid" && ((owner == "cli/sessions.go:killProcess" && guardIdent(c.Args[1]) != nil && guardIdent(c.Args[1]).Name == "sig") || ((owner == "cli/hop.go:switchHopSession" || owner == "util/shared_daemon.go:endHolder") && sig == "SIGTERM") || (owner == "util/bridge/bridge.go:bridgeStop" && (sig == "SIGTERM" || sig == "SIGKILL")))
	}
	var out []string
	procFiles(fset, files, func(path string, n ast.Node, s []ast.Node) {
		owner, add := guardOwner(path, s, info), func(p token.Pos) { out = append(out, fset.PositionFor(p, false).String()) }
		visitGroupSetups(n, info, func(f string, p token.Pos) {
			if (f == "Setsid" && !detachedSessionOwners[owner]) || (f != "Setsid" && processGroupOwners[owner]&groupSetup == 0) {
				add(p)
			}
		})
		if x, ok := n.(*ast.Ident); ok {
			if name := prim(x); name != "" && !directCallOperand(x, s) && (name != "Setsid" || !detachedSessionOwners[owner]) {
				add(x.Pos())
			}
		} else if x, ok := n.(*ast.CallExpr); ok {
			switch name := prim(guardIdent(x.Fun)); name {
			case "Kill", "FindProcess":
				pid, isCall := ast.Unparen(x.Args[0]).(*ast.CallExpr)
				if (name == "Kill" && path == "adapter/proc.go") || (isCall && guardMember(guardIdent(pid.Fun), info, "os") == "Getpid" && (name != "Kill" || !reraiseOK(owner, x, s))) || (!(isCall && guardMember(guardIdent(pid.Fun), info, "os") == "Getpid") && (name != "Kill" || processGroupOwners[owner]&groupSignal == 0) && !pidOK(owner, name, x)) {
					add(x.Pos())
				}
			case "Setpgid", "Setsid":
				if (name == "Setsid" && !detachedSessionOwners[owner]) || (name == "Setpgid" && processGroupOwners[owner]&groupSetup == 0) {
					add(x.Pos())
				}
			default:
				if name != "" && len(x.Args) != 0 {
					if num, ok := int64Val(info.Types[ast.Unparen(x.Args[0])].Value); !ok || blocked[num] != "" {
						add(x.Pos())
					}
				}
			}
		}
	})
	return out
}

func TestBoundedCmdSingleOwner(t *testing.T) { t.Parallel(); walkTypedPackages(t, scanBoundedCmd) }

var hardExitOwners = map[string]string{
	"cmd/ccmorph-core/main.go:main": "os.Exit", "cmd/ccmorph-driver-agy/main.go:main": "os.Exit",
	"cli/main.go:launchController.runVerb": "syscall.Exec",
	"cli/ops/session.go:claudeSession":     "syscall.Exec", "cli/sessions.go:execInstalled": "cli.execSyscall",
	"rc/launcher.go:launcherSession.execHost": "syscall.Exec",
}

func scanHardExits(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	traps := trapSet(pkg, "SYS_EXIT", "SYS_EXIT_GROUP", "SYS_EXECVE")
	isSeam := func(o types.Object) bool {
		v, ok := o.(*types.Var)
		return ok && v.Name() == "execSyscall" && v.Pkg() != nil && v.Pkg().Path() == cliPackagePath && v.Parent() == v.Pkg().Scope()
	}
	var out []string
	for _, f := range files {
		path := fset.PositionFor(f.Pos(), false).Filename
		ast.PreorderStack(f, nil, func(n ast.Node, s []ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && rawSyscall(guardIdent(c.Fun), info) != "" && len(c.Args) > 0 {
				if v, ok := int64Val(info.Types[ast.Unparen(c.Args[0])].Value); ok && traps[v] != "" {
					out = append(out, fmt.Sprintf("%s: raw hard-exit trap %s", fset.PositionFor(c.Pos(), false), traps[v]))
				}
				return true
			}
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			obj, fn := info.Uses[id], (*types.Func)(nil)
			fn, _ = obj.(*types.Func)
			hard := isExitPrimitive(obj) || guardMember(id, info, "syscall") == "Exec"
			if !isSeam(obj) && !hard {
				return true
			}
			prim := obj.Pkg().Name() + "." + obj.Name()
			if fn != nil && fn.Signature().Recv() != nil {
				prim = "(*log.Logger)." + fn.Name()
			}
			if directCallOperand(id, s) && hardExitOwners[guardOwner(path, s, info)] == prim {
				return true
			}
			if prim == "syscall.Exec" && path == "cli/sessions.go" {
				for i := len(s) - 1; i >= 0; i-- {
					switch p := s[i].(type) {
					case *ast.SelectorExpr, *ast.ParenExpr:
						continue
					case *ast.ValueSpec:
						if slices.ContainsFunc(p.Names, func(n *ast.Ident) bool { return isSeam(info.Defs[n]) }) {
							return true
						}
					}
					break
				}
			}
			out = append(out, fmt.Sprintf("%s: %s outside approved hard-exit owner", fset.PositionFor(id.Pos(), false), prim))
			return true
		})
	}
	return out
}

func TestHardExitSingleOwner(t *testing.T) { t.Parallel(); walkTypedPackages(t, scanHardExits) }

func scanIsolatedCommands(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	var out []string
	procFiles(fset, files, func(path string, n ast.Node, s []ast.Node) {
		if id, ok := n.(*ast.Ident); ok {
			if name := guardMember(id, info, guardProcPath); slices.Contains([]string{"BoundedCmd", "IsolateCmd", "IsolateGracefulCmd", "DrainGroup", "StopGroup"}, name) && !directCallOperand(id, s) {
				out = append(out, fmt.Sprintf("%s: proc.%s must be a direct call", fset.PositionFor(id.Pos(), false), name))
			}
			return
		}
		decl, ok := n.(*ast.FuncDecl)
		if !ok || decl.Body == nil {
			return
		}
		for r := range info.Defs[decl.Name].Type().(*types.Signature).Results().Variables() {
			if isPtrTo(types.Unalias(r.Type()), "os/exec", "Cmd") {
				return
			}
		}
		owner, isolated, drains, handoff := guardOwner(path, append(s, decl), info), false, false, false
		ast.Inspect(decl.Body, func(cur ast.Node) bool {
			visitGroupSetups(cur, info, func(f string, _ token.Pos) { isolated = isolated || f != "Setsid" })
			if x, ok := cur.(*ast.CallExpr); ok {
				id := guardIdent(x.Fun)
				switch guardMember(id, info, guardProcPath) {
				case "BoundedCmd", "IsolateCmd", "IsolateGracefulCmd":
					isolated = true
				case "DrainGroup", "StopGroup":
					drains = true
				}
				if guardMember(id, info, authCommandPath) == "ClaudeAuthCmd" && (len(x.Args) < 3 || info.Types[x.Args[2]].Value == nil || constant.StringVal(info.Types[x.Args[2]].Value) != "login") {
					isolated = true
				}
				cn := guardMember(id, info, cliPackagePath)
				handoff = handoff || (cn == "runPrepareCmd" && owner == "cli/prepare.go:prepare") || (cn == "runWithForwardedSignals" && strings.HasPrefix(owner, "cli/add")) || (owner == "translator/bridge.go:runBridge" && guardMember(id, info, "github.com/akleizor/ccmorph/translator") == "stopBridgeProcess") || (owner == "acpbridge/transport.go:startACPClient" && id != nil && id.Name == "close")
			}
			return true
		})
		if isolated && !drains && !handoff {
			out = append(out, fmt.Sprintf("%s: isolated command in %s requires proc.DrainGroup or proc.StopGroup", fset.PositionFor(decl.Pos(), false), owner))
		}
		if slices.Contains([]string{"cli/prepare.go:runPrepareCmd", "cli/add.go:runWithForwardedSignals", "cli/gatewayd/resolve.go:SubToken", "translator/bridge.go:stopBridgeProcess", "acpbridge/transport.go:reapGroup"}, owner) && !drains {
			out = append(out, fmt.Sprintf("%s: draining helper %s must call proc.DrainGroup or proc.StopGroup", fset.PositionFor(decl.Pos(), false), owner))
		}
	})
	return out
}

func TestIsolatedCommandsDrainGroup(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanIsolatedCommands)
}

func scanLeaseRoles(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	named := func(e ast.Expr) bool {
		return slices.Contains([]string{"RoleSession", "RoleSubagent"}, guardMember(guardIdent(e), info, leaseClientPath))
	}
	// Collect writes once, rather than rescanning the containing function for every use.
	writes := map[*types.Var][]ast.Expr{}
	for _, f := range files {
		for n := range ast.Preorder(f) {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, e := range x.Lhs {
					if v := guardVar(e, info); v != nil {
						var rhs ast.Expr
						if len(x.Lhs) == len(x.Rhs) {
							rhs = x.Rhs[i]
						}
						writes[v] = append(writes[v], rhs)
					}
				}
			case *ast.UnaryExpr:
				if x.Op == token.AND {
					if v := guardVar(x.X, info); v != nil {
						writes[v] = append(writes[v], nil)
					}
				}
			}
		}
	}
	role := func(e ast.Expr) bool {
		values := writes[guardVar(e, info)]
		return named(e) || len(values) > 0 && !slices.ContainsFunc(values, func(x ast.Expr) bool { return !named(x) })
	}
	field := func(v *types.Var) bool {
		return v != nil && v.IsField() && v.Pkg() != nil && v.Pkg().Path() == leaseClientPath && v.Name() == "Role"
	}
	return scanGuardNodes(fset, files, "util/proc", func(n ast.Node, s []ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			fn := calleeFunc(x, info)
			if fn == nil || fn.Pkg() == nil {
				return false
			}
			if !(fn.Pkg().Path() == leaseClientPath && slices.Contains([]string{"AcquireDaemonLease", "AcquireDaemonLeaseContext"}, fn.Name()) || fn.Pkg().Path() == authCommandPath && fn.Name() == "AcquireProfile") {
				return false
			}
			offset := 0
			if sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); ok && info.Selections[sel] != nil && info.Selections[sel].Kind() == types.MethodExpr {
				offset = 1
			}
			for i := range fn.Signature().Params().Len() {
				if fn.Signature().Params().At(i).Name() == "role" {
					return !role(x.Args[i+offset])
				}
			}
		case *ast.CompositeLit:
			bad := false
			visitStructLiteral(x, info, func(v *types.Var, e ast.Expr) {
				if field(v) && !role(e) && !(guardOwner(fset.Position(x.Pos()).Filename, s, info) == "util/daemonclient/daemonclient.go:AcquireDaemonLeaseContext" && guardIdent(e) != nil && guardIdent(e).Name == "role") {
					bad = true
				}
			})
			return bad
		case *ast.AssignStmt:
			for i, e := range x.Lhs {
				if field(guardVar(e, info)) && (x.Tok != token.ASSIGN || len(x.Lhs) != len(x.Rhs) || !role(x.Rhs[i])) {
					return true
				}
			}
		case *ast.UnaryExpr:
			return x.Op == token.AND && field(guardVar(x.X, info))
		}
		return false
	})
}

func TestLeaseRoleUsesNamedConstants(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanLeaseRoles)
}

func isFatalLogName(name string) bool {
	return slices.Contains([]string{"Fatal", "Fatalf", "Fatalln"}, name)
}

func isExitPrimitive(o types.Object) bool {
	fn, ok := o.(*types.Func)
	if !ok || fn.Pkg() == nil {
		return false
	}
	switch fn.Pkg().Path() {
	case "os", "syscall":
		return fn.Name() == "Exit"
	case "log":
		return isFatalLogName(fn.Name())
	}
	return false
}
