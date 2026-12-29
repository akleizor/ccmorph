package main

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"runtime"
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
	"cli/prepare.go:prepare":                      groupSetup,               // Put the prepare hook in the terminal foreground.
	"cli/prepare.go:handOffTerminal":              groupSignal,              // Resume the hook after its group takes the foreground.
	"cli/run_setup.go:prelaunchCommand":           groupSetup | groupSignal, // ALRM on deadline, KILL on parent cancellation.
	"quota/refresh.go:refreshAuthDir":             groupSetup,               // Signal-aware refresh owns start and wait.
	"shim/catalogue.go:ModelRoutes.runAdapter":    groupSetup,               // Supervise completion and retain bounded stderr.
	"translator/bridge.go:runBridge":              groupSetup,               // Supervise child alongside the bridge server.
	"util/agymodel/agy.go:AgyOutput":              groupSetup,               // Capture output and supervise group shutdown.
}

var detachedSessionOwners = map[string]bool{
	"adapter/proc.go:watchChild":                         true,
	"cli/ops/adapter_start.go:startAdapterCmd":           true,
	"cli/run_bridge.go:adapterSession.routeHold":         true,
	"rc/launcher.go:launcherSession.startProxy":          true,
	"rc/route_watcher.go:RouteWatcher.Retire":            true,
	"util/bridge/bridge.go:serveBridge":                  true,
	"util/daemonclient/daemonclient.go:spawnDaemonChild": true,
}

func sysProcGroupField(field *types.Var) string {
	if field != nil && field.IsField() && field.Pkg() != nil && field.Pkg().Path() == "syscall" {
		switch field.Name() {
		case "Setpgid", "Foreground", "Setsid":
			return field.Name()
		}
	}
	return ""
}

// Foreground implies Setpgid when the child starts.
func enablesProcessGroup(field string) bool {
	return field == "Setpgid" || field == "Foreground"
}

func visitSysProcGroupSetups(n ast.Node, info *types.Info, values guardValues, visit func(string, token.Pos)) {
	check := func(field *types.Var, rhs ast.Expr, pos token.Pos) {
		if name := sysProcGroupField(field); name != "" {
			if rhs != nil && values.matches(rhs, true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
				v := info.Types[e].Value
				return e == nil || (v != nil && v.Kind() == constant.Bool && !constant.BoolVal(v))
			}) {
				return
			}
			visit(name, pos)
		}
	}
	switch n := n.(type) {
	case *ast.CompositeLit:
		visitStructLiteral(n, info, func(field *types.Var, rhs ast.Expr) { check(field, rhs, rhs.Pos()) })
	case *ast.AssignStmt:
		if n.Tok == token.ASSIGN {
			for i, lhs := range n.Lhs {
				var rhs ast.Expr
				if len(n.Lhs) == len(n.Rhs) {
					rhs = n.Rhs[i]
				}
				check(guardVar(lhs, info), rhs, lhs.Pos())
			}
		}
	case *ast.UnaryExpr:
		if n.Op == token.AND {
			check(guardVar(n.X, info), nil, n.Pos())
		}
	}
}

// These single-process owners validate a PID from the process table or a
// live handle. Pin the operation, target and signal, not just the function.
func validatedProcessTarget(owner, operation string, call *ast.CallExpr, info *types.Info) bool {
	pid, ok := ast.Unparen(call.Args[0]).(*ast.Ident)
	if !ok || pid.Name != "pid" {
		return false
	}
	if operation == "FindProcess" {
		return owner == "rc/hosts.go:hostsSupervisor.adopt"
	}
	sig := guardMember(guardIdent(call.Args[1]), info, "syscall")
	switch owner {
	case "cli/sessions.go:killProcess":
		arg, ok := ast.Unparen(call.Args[1]).(*ast.Ident)
		return ok && arg.Name == "sig" // Test seam; reload validates the relay child before calling.
	case "cli/hop.go:switchHopSession", "util/shared_daemon.go:endHolder":
		return sig == "SIGTERM"
	case "adapter/proc.go:Tether", "util/bridge/bridge.go:bridgeStop":
		return sig == "SIGTERM" || sig == "SIGKILL"
	}
	return false
}

func guardPointerTo(t types.Type, path, name string) bool {
	if t == nil {
		return false
	}
	ptr, ok := types.Unalias(t).(*types.Pointer)
	return ok && isNamedType(ptr.Elem(), path, name)
}

func processPIDSelector(e ast.Expr, info *types.Info) (*ast.SelectorExpr, bool) {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Pid" || !guardPointerTo(info.TypeOf(sel.X), "os", "Process") {
		return nil, false
	}
	return sel, true
}

func positiveProcessPID(e ast.Expr, info *types.Info, values guardValues, locals map[*types.Var]ast.Node, fn ast.Node) bool {
	direct := func(e ast.Expr) bool {
		e = ast.Unparen(e)
		if v := info.Types[e].Value; v != nil && v.Kind() == constant.Int {
			return constant.Sign(v) > 0
		}
		if call, ok := e.(*ast.CallExpr); ok {
			name := guardMember(guardIdent(call.Fun), info, "os")
			return name == "Getppid"
		}
		if sel, ok := processPIDSelector(e, info); ok {
			field := guardVar(sel, info)
			return !values.unknown[field] && len(values.writes[field]) == 0
		}
		return false
	}
	if direct(e) {
		return true
	}
	id, ok := ast.Unparen(e).(*ast.Ident)
	if !ok || fn == nil {
		return false
	}
	v := guardVar(id, info)
	writes := values.writes[v]
	return locals[v] == fn && !values.unknown[v] && len(writes) == 1 && writes[0] != nil && direct(writes[0])
}

// Reject acquisition of a self Process handle at FindProcess, before the
// result can be stored or used to signal the current process.
func selfProcessOperation(call *ast.CallExpr, info *types.Info, values guardValues) bool {
	switch groupPrimitive(guardIdent(call.Fun), info) {
	case "Kill", "FindProcess":
		return values.matches(call.Args[0], false, func(e ast.Expr, _ func(ast.Expr) bool) bool {
			pid, ok := e.(*ast.CallExpr)
			return ok && values.matches(pid.Fun, false, func(e ast.Expr, _ func(ast.Expr) bool) bool {
				return guardMember(guardIdent(e), info, "os") == "Getpid"
			})
		})
	}
	return false
}

// The launcher and prepare verb restore the default disposition before
// re-raising an incoming termination signal. Keep those two sites, not a
// general exemption for sending signals (including a literal SIGKILL).
func approvedSignalReraise(path string, call *ast.CallExpr, stack []ast.Node, info *types.Info, values guardValues) bool {
	if groupPrimitive(guardIdent(call.Fun), info) != "Kill" {
		return false
	}
	sig := guardVar(call.Args[1], info)
	if sig == nil || sig.Name() != "sig" {
		return false
	}
	switch processGuardOwner(path, stack, info) {
	case "cli/launch.go:sessionState.signals":
		writes := values.writes[sig]
		if values.unknown[sig] || len(writes) != 1 {
			return false
		}
		cast, ok := writes[0].(*ast.TypeAssertExpr)
		if !ok || !isNamedType(info.TypeOf(cast.Type), "syscall", "Signal") {
			return false
		}
		incoming := guardVar(cast.X, info)
		if incoming == nil || values.unknown[incoming] || len(values.writes[incoming]) != 2 {
			return false
		}
		// The signal is assigned once, from the launcher's signal channel.
		receive, ok := values.writes[incoming][1].(*ast.UnaryExpr)
		if values.writes[incoming][0] != nil || !ok || receive.Op != token.ARROW || guardIdent(receive.X) == nil || guardIdent(receive.X).Name != "ch" {
			return false
		}
	case "cli/verbs.go:verbCLI.use":
		if len(values.writes[sig]) != 0 {
			return false
		}
		fromPrepare := false
		for _, n := range stack {
			branch, ok := n.(*ast.IfStmt)
			if !ok {
				continue
			}
			init, ok := branch.Init.(*ast.AssignStmt)
			if !ok || len(init.Lhs) != 2 || len(init.Rhs) != 1 || info.Defs[guardIdent(init.Lhs[1])] != sig {
				continue
			}
			prepare, ok := init.Rhs[0].(*ast.CallExpr)
			if ok {
				fn, _ := typedCallObject(prepare.Fun, info).(*types.Func)
				fromPrepare = fn != nil && fn.Pkg().Path() == cliPackagePath && fn.Name() == "prepareWithSignals"
			}
		}
		if !fromPrepare {
			return false
		}
		// collectGuardValues already marks a tuple result unknown. Verify this
		// local has no other writes or address escapes before trusting its source.
		for n := range ast.Preorder(enclosingProcessFunc(stack)) {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if guardVar(lhs, info) == sig && info.Defs[guardIdent(lhs)] != sig {
						return false
					}
				}
			case *ast.UnaryExpr:
				if n.Op == token.AND && guardVar(n.X, info) == sig {
					return false
				}
			}
		}
	default:
		return false
	}
	if len(stack) < 2 {
		return false
	}
	block, ok := stack[len(stack)-2].(*ast.BlockStmt)
	if !ok {
		return false
	}
	stmt, ok := stack[len(stack)-1].(ast.Stmt)
	if !ok {
		return false
	}
	i := slices.Index(block.List, stmt)
	if i <= 0 {
		return false
	}
	reset := statementCall(block.List[i-1])
	return reset != nil && guardMember(guardIdent(reset.Fun), info, "os/signal") == "Reset" &&
		len(reset.Args) == 1 && guardVar(reset.Args[0], info) == sig
}

func enclosingProcessFunc(stack []ast.Node) ast.Node {
	for i := len(stack) - 1; i >= 0; i-- {
		switch stack[i].(type) {
		case *ast.FuncDecl, *ast.FuncLit:
			return stack[i]
		}
	}
	return nil
}

func groupPrimitive(id *ast.Ident, info *types.Info) string {
	if guardMember(id, info, "os") == "FindProcess" {
		return "FindProcess"
	}
	switch name := guardMember(id, info, "syscall"); name {
	case "Kill", "Setpgid", "Setsid":
		return name
	}
	return rawSyscallDispatcher(id, info)
}

// Audit the primitives independently of how a Cmd is stored or cancelled.
// Require direct calls so a function value cannot hide its arguments.
func scanBoundedCmd(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	values := collectGuardValues(files, pkg, info)
	groupTraps := map[int64]bool{}
	for _, name := range []string{"SYS_KILL", "SYS_SETSID", "SYS_SETPGID"} {
		if trap, ok := syscallTrap(pkg, name); ok {
			groupTraps[trap] = true
		}
	}
	exitTraps := hardExitTraps(pkg)
	locals := map[*types.Var]ast.Node{}
	processGuardFiles(fset, files, func(_ string, n ast.Node, stack []ast.Node) {
		id, ok := n.(*ast.Ident)
		if !ok {
			return
		}
		v, ok := info.Defs[id].(*types.Var)
		if !ok || len(stack) == 0 {
			return
		}
		switch stack[len(stack)-1].(type) {
		case *ast.AssignStmt, *ast.ValueSpec:
			locals[v] = enclosingProcessFunc(stack)
		}
	})
	var findings []string
	processGuardFiles(fset, files, func(path string, n ast.Node, stack []ast.Node) {
		report := func(pos token.Pos) {
			findings = append(findings, fset.PositionFor(pos, false).String())
		}
		allowed := func(operation int) bool {
			return processGroupOwners[processGuardOwner(path, stack, info)]&operation != 0
		}
		setup := func(field string, pos token.Pos) {
			if enablesProcessGroup(field) && !allowed(groupSetup) || field == "Setsid" && !detachedSessionOwners[processGuardOwner(path, stack, info)] {
				report(pos)
			}
		}
		visitSysProcGroupSetups(n, info, values, setup)
		switch n := n.(type) {
		case *ast.Ident:
			if name := groupPrimitive(n, info); name != "" && !directCallOperand(n, stack) {
				if name == "Setsid" {
					setup(name, n.Pos())
				} else {
					report(n.Pos())
				}
			}
		case *ast.CallExpr:
			name := groupPrimitive(guardIdent(n.Fun), info)
			switch name {
			case "Kill", "FindProcess":
				if selfProcessOperation(n, info, values) {
					if !approvedSignalReraise(path, n, stack, info, values) {
						report(n.Pos())
					}
					break
				}
				if (name != "Kill" || !allowed(groupSignal)) &&
					!positiveProcessPID(n.Args[0], info, values, locals, enclosingProcessFunc(stack)) &&
					!validatedProcessTarget(processGuardOwner(path, stack, info), name, n, info) {
					report(n.Pos())
				}
			case "Setpgid", "Setsid":
				setup(name, n.Pos())
			default:
				if name != "" && len(n.Args) != 0 {
					trap := info.Types[ast.Unparen(n.Args[0])].Value
					if trap == nil {
						report(n.Pos())
					} else if v, ok := constant.Int64Val(trap); ok && (groupTraps[v] || exitTraps[v] != "") {
						report(n.Pos())
					}
				}
			}
		}
	})
	return findings
}

func TestBoundedCmdSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanBoundedCmd)
}

type commandGuardCall struct {
	call   *ast.CallExpr
	owner  ast.Node
	callee types.Object
	scope  *commandGuardScope
}

type commandGuardScope struct {
	typedBuildPkg
	values    guardValues
	calls     map[ast.Node][]commandGuardCall
	owners    map[ast.Node]string
	exits     commandHardExits
	exitTraps map[int64]string
}

type commandHardExits struct {
	funcs   map[*types.Func]bool
	lits    map[*ast.FuncLit]bool
	params  map[*types.Var]bool
	returns map[ast.Node]bool
	decls   map[types.Object]commandGuardCall
}

type commandGuardReturn struct {
	owner ast.Node
	value ast.Expr
	scope *commandGuardScope
}

func commandGuardIdent(e ast.Expr) *ast.Ident {
	switch e := ast.Unparen(e).(type) {
	case *ast.IndexExpr:
		return commandGuardIdent(e.X)
	case *ast.IndexListExpr:
		return commandGuardIdent(e.X)
	default:
		return guardIdent(e)
	}
}

func commandGuardObject(obj types.Object) types.Object {
	if fn, ok := obj.(*types.Func); ok {
		return fn.Origin()
	}
	return obj
}

func typedCallObject(e ast.Expr, info *types.Info) types.Object {
	return commandGuardObject(info.Uses[commandGuardIdent(e)])
}

func buildsExecCommand(t types.Type) bool {
	if t == nil {
		return false
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return false
	}
	for i := range sig.Results().Len() {
		if guardPointerTo(sig.Results().At(i).Type(), "os/exec", "Cmd") {
			return true
		}
	}
	return false
}

func isolationPrimitive(e ast.Expr, info *types.Info) string {
	switch name := guardMember(guardIdent(e), info, guardProcPath); name {
	case "BoundedCmd", "IsolateCmd", "IsolateGracefulCmd":
		return name
	}
	return ""
}

// Match the isolated command, not merely a DrainGroup somewhere in the same
// function. Follow stable aliases and isolation wrappers, which return their input.
func (s *commandGuardScope) matchesCommand(e, target ast.Expr, param *types.Var) bool {
	if param == nil {
		param = guardVar(target, s.info)
	}
	return s.values.matches(e, true, func(e ast.Expr, visit func(ast.Expr) bool) bool {
		if e == nil {
			return false
		}
		if (target != nil && e == ast.Unparen(target)) || (param != nil && guardVar(e, s.info) == param) {
			return true
		}
		if call, ok := e.(*ast.CallExpr); ok {
			switch isolationPrimitive(call.Fun, s.info) {
			case "IsolateCmd", "IsolateGracefulCmd":
				return visit(call.Args[0])
			}
		}
		return false
	})
}

func commandBody(owner ast.Node) *ast.BlockStmt {
	switch fn := owner.(type) {
	case *ast.FuncDecl:
		return fn.Body
	case *ast.FuncLit:
		return fn.Body
	}
	return nil
}

func commandMethod(call *ast.CallExpr, info *types.Info) (string, ast.Expr) {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return "", nil
	}
	selection := info.Selections[sel]
	if selection == nil || !guardPointerTo(selection.Recv(), "os/exec", "Cmd") {
		return "", nil
	}
	if selection.Kind() == types.MethodExpr {
		return selection.Obj().Name(), call.Args[0]
	}
	return selection.Obj().Name(), sel.X
}

func hardExitPrimitive(fn *types.Func) bool {
	if fn.Pkg() == nil {
		return false
	}
	switch fn.Pkg().Path() {
	case "os":
		return fn.Name() == "Exit"
	case "syscall":
		return fn.Name() == "Exit" || fn.Name() == "Exec"
	case "log":
		switch fn.Name() {
		case "Fatal", "Fatalf", "Fatalln":
			recv := fn.Signature().Recv()
			return recv == nil || guardPointerTo(recv.Type(), "log", "Logger")
		}
	}
	return false
}

// The raw dispatchers execute whatever trap their first argument names, so
// they can reach exit and execve without ever mentioning a hard-exit
// primitive. Resolve the traps by identity through the importing package's
// own typed syscall or unix constants; the set varies per target platform.
func hardExitTraps(pkg *types.Package) map[int64]string {
	traps := map[int64]string{}
	for _, imp := range pkg.Imports() {
		switch imp.Path() {
		case "syscall", "golang.org/x/sys/unix":
		default:
			continue
		}
		for _, name := range []string{"SYS_EXIT", "SYS_EXIT_GROUP", "SYS_EXECVE"} {
			c, ok := imp.Scope().Lookup(name).(*types.Const)
			if !ok {
				continue
			}
			if v, ok := constant.Int64Val(c.Val()); ok {
				if _, seen := traps[v]; !seen {
					traps[v] = imp.Name() + "." + name
				}
			}
		}
	}
	return traps
}

func rawSyscallDispatcher(id *ast.Ident, info *types.Info) string {
	fn, ok := info.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Parent() != fn.Pkg().Scope() {
		return ""
	}
	switch fn.Pkg().Path() {
	case "syscall", "golang.org/x/sys/unix":
	default:
		return ""
	}
	switch fn.Name() {
	case "Syscall", "Syscall6", "RawSyscall", "RawSyscall6", "Syscall9", "AllThreadsSyscall", "AllThreadsSyscall6":
		return fn.Name()
	}
	return ""
}

// Only a direct call to a dispatcher function owned by the syscall or unix
// package with a constant trap counts; a function value hides its arguments
// and stays a defect at its declaration in the other guards.
func rawHardExitTrap(call *ast.CallExpr, info *types.Info, traps map[int64]string) (string, bool) {
	if len(traps) == 0 || len(call.Args) == 0 {
		return "", false
	}
	id := guardIdent(call.Fun)
	name := rawSyscallDispatcher(id, info)
	if name == "" {
		return "", false
	}
	value := info.Types[ast.Unparen(call.Args[0])].Value
	if value == nil || value.Kind() != constant.Int {
		return "", false
	}
	v, ok := constant.Int64Val(value)
	if !ok {
		return "", false
	}
	trap, ok := traps[v]
	if !ok {
		return "", false
	}
	return info.Uses[id].Pkg().Name() + "." + name + " trap " + trap, true
}

// Pin both the declaration and the primitive. Only the existing Exec test
// seam may hold a primitive as a value; its sole consumer is execInstalled.
var hardExitOwners = map[string]string{
	"cmd/ccmorph-core/main.go:main":           "os.Exit",
	"cmd/ccmorph-driver-agy/main.go:main":     "os.Exit",
	"cmd/testdata/fakedriver/main.go:main":    "log.Fatal",
	"cli/main.go:execRunLaunch":               "syscall.Exec",
	"cli/ops/session.go:claudeSession":        "syscall.Exec",
	"cli/sessions.go:execInstalled":           "cli.execSyscall",
	"rc/launcher.go:launcherSession.execHost": "syscall.Exec",
}

const execSeamFile = "cli/sessions.go"
const cliPackagePath = "github.com/akleizor/ccmorph/cli"

func isExecSeam(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && v.Name() == "execSyscall" && v.Pkg() != nil && v.Pkg().Path() == cliPackagePath && v.Parent() == v.Pkg().Scope()
}

func scanHardExits(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	traps := hardExitTraps(pkg)
	var findings []string
	for _, file := range files {
		path := fset.PositionFor(file.Pos(), false).Filename
		ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
			// A raw trap is a hard exit by number, so no owner allowlist
			// grants it; only the named primitives above may hard-exit.
			if call, ok := n.(*ast.CallExpr); ok {
				if primitive, ok := rawHardExitTrap(call, info, traps); ok {
					findings = append(findings, fmt.Sprintf("%s: %s outside its approved hard-exit owner or used as a value", fset.PositionFor(call.Pos(), false), primitive))
				}
				return true
			}
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			obj := info.Uses[id]
			fn, isFunc := obj.(*types.Func)
			if !isExecSeam(obj) && (!isFunc || !hardExitPrimitive(fn)) {
				return true
			}
			primitive := obj.Pkg().Name() + "." + obj.Name()
			if isFunc && fn.Signature().Recv() != nil {
				primitive = "(*log.Logger)." + fn.Name()
			}
			if _, named := enclosingProcessFunc(stack).(*ast.FuncDecl); named &&
				directCallOperand(id, stack) && hardExitOwners[processGuardOwner(path, stack, info)] == primitive {
				return true
			}
			if primitive == "syscall.Exec" && path == execSeamFile && enclosingProcessFunc(stack) == nil {
				for i := len(stack) - 1; i >= 0; i-- {
					switch decl := stack[i].(type) {
					case *ast.SelectorExpr, *ast.ParenExpr:
						continue
					case *ast.ValueSpec:
						for j, value := range decl.Values {
							if guardIdent(value) == id && isExecSeam(info.Defs[decl.Names[j]]) {
								return true
							}
						}
					}
					break
				}
			}
			findings = append(findings, fmt.Sprintf("%s: %s outside its approved hard-exit owner or used as a value", fset.PositionFor(id.Pos(), false), primitive))
			return true
		})
	}
	return findings
}

func TestHardExitSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanHardExits)
	// go list ./... skips testdata, but the process tests build this command.
	const driver = "cmd/testdata/fakedriver/main.go"
	source, err := os.ReadFile(filepath.Join(repoRoot(t), driver))
	if err != nil {
		t.Fatal(err)
	}
	pkg := hardExitFixturePkg(t, sharedFixtureImporter, "github.com/akleizor/ccmorph/cmd/testdata/fakedriver", driver, string(source))
	for _, finding := range scanHardExits(pkg.fset, pkg.files, pkg.pkg, pkg.info) {
		t.Error(finding)
	}
}

func (s *commandGuardScope) hardExitCall(call *ast.CallExpr) bool {
	if _, ok := rawHardExitTrap(call, s.info, s.exitTraps); ok {
		return true
	}
	return selfProcessOperation(call, s.info, s.values) || s.hardExitTarget(call.Fun)
}

func (s *commandGuardScope) hardExitTarget(e ast.Expr) bool {
	return s.values.matches(e, false, func(e ast.Expr, _ func(ast.Expr) bool) bool {
		switch e := e.(type) {
		case *ast.FuncLit:
			return s.exits.lits[e]
		case *ast.CallExpr:
			// The factory's execution and execution of its result are distinct.
			return s.exits.returns[s.hardExitCallee(e)]
		}
		switch obj := typedCallObject(e, s.info).(type) {
		case *types.Func:
			return hardExitPrimitive(obj) || s.exits.funcs[obj]
		case *types.Var:
			return isExecSeam(obj) || s.exits.params[obj.Origin()]
		}
		return false
	})
}

func (s *commandGuardScope) hardExitCallee(call *ast.CallExpr) ast.Node {
	if lit, ok := ast.Unparen(call.Fun).(*ast.FuncLit); ok {
		return lit
	}
	return s.exits.decls[typedCallObject(call.Fun, s.info)].owner
}

func deferredCall(call *ast.CallExpr, stack []ast.Node) *ast.DeferStmt {
	if len(stack) != 0 {
		if d, ok := stack[len(stack)-1].(*ast.DeferStmt); ok && d.Call == call {
			return d
		}
	}
	return nil
}

func (s *commandGuardScope) commandExits(stmt ast.Stmt) bool {
	exits := false
	ast.PreorderStack(stmt, nil, func(n ast.Node, stack []ast.Node) bool {
		if exits {
			return false
		}
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt, *ast.LabeledStmt:
			exits = true
		case *ast.BranchStmt:
			exits = n.Tok != token.FALLTHROUGH
		case *ast.CallExpr:
			if deferredCall(n, stack) == nil {
				exits = s.hardExitCall(n) || typedCallObject(n.Fun, s.info) == types.Universe.Lookup("panic") ||
					guardMember(guardIdent(n.Fun), s.info, "runtime") == "Goexit"
			}
		}
		return !exits
	})
	return exits
}

// A deferred call runs in LIFO order, but its operands are evaluated at
// registration time. Only the outer call gets the earlier cutoff.
func (s *commandGuardScope) hardExitAfter(body *ast.BlockStmt, run *ast.CallExpr, drain *ast.DeferStmt) bool {
	after := drain.End()
	if run != nil {
		after = run.End()
	}
	found := false
	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		if found || n.End() < min(after, drain.End()) {
			return false
		}
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.IfStmt:
			if run != nil && run.Pos() >= n.Body.Pos() && run.End() <= n.Body.End() {
				// The else arm cannot execute on the path that ran the command.
				found = s.hardExitAfter(n.Body, run, drain)
				return false
			}
		case *ast.CallExpr:
			relevant := n.End() >= after
			if d := deferredCall(n, stack); d != nil {
				relevant = d.Pos() > drain.Pos()
			}
			found = relevant && s.hardExitCall(n)
		}
		return !found
	})
	return found
}

// startFailure recognizes the error check for Start, not Run: a nonzero
// exit from Run can still leave descendants in a process group.
func (s *commandGuardScope) startFailure(stmt *ast.IfStmt, start *ast.CallExpr, previous ast.Stmt) bool {
	if stmt.Else != nil || len(stmt.Body.List) == 0 {
		return false
	}
	if _, ok := stmt.Body.List[len(stmt.Body.List)-1].(*ast.ReturnStmt); !ok {
		return false
	}
	test, ok := ast.Unparen(stmt.Cond).(*ast.BinaryExpr)
	if !ok || test.Op != token.NEQ || !s.info.Types[ast.Unparen(test.Y)].IsNil() {
		return false
	}
	if ast.Unparen(test.X) == start {
		return stmt.Init == nil
	}
	init := stmt.Init
	if init == nil {
		init = previous
	}
	assign, ok := init.(*ast.AssignStmt)
	return ok && len(assign.Rhs) == 1 && len(assign.Lhs) == 1 && ast.Unparen(assign.Rhs[0]) == start &&
		guardVar(assign.Lhs[0], s.info) != nil && guardVar(assign.Lhs[0], s.info) == guardVar(test.X, s.info)
}

type groupDrainProof struct {
	*commandGuardScope
	target ast.Expr
	param  *types.Var
	decls  map[types.Object]commandGuardCall
	seen   map[*types.Var]bool
	owner  ast.Node
	run    *ast.CallExpr
}

func (p groupDrainProof) pid(e ast.Expr) bool {
	return p.values.matches(e, true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
		if e == nil {
			return false
		}
		pid, ok := processPIDSelector(e, p.info)
		return ok && p.commandField(pid.X, "Process")
	})
}

func (p groupDrainProof) commandField(e ast.Expr, field string) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	return ok && sel.Sel.Name == field && p.matchesCommand(sel.X, p.target, p.param)
}

func (p groupDrainProof) cleanup(call *ast.CallExpr) bool {
	if lit, ok := ast.Unparen(call.Fun).(*ast.FuncLit); ok {
		p.owner, p.run = lit, nil
		return p.block(lit.Body.List, false, false, false)
	}
	switch guardMember(guardIdent(call.Fun), p.info, guardProcPath) {
	case "DrainGroup", "StopGroup":
		return p.pid(call.Args[0])
	}
	site := commandGuardCall{call: call, callee: typedCallObject(call.Fun, p.info), scope: p.commandGuardScope}
	helper := p.decls[site.callee]
	if helper.scope != p.commandGuardScope {
		return false
	}
	for i, arg := range call.Args {
		param := commandGuardParam(site, i)
		if param == nil || p.seen[param] || !guardPointerTo(param.Type(), "os/exec", "Cmd") || !p.matchesCommand(arg, p.target, p.param) {
			continue
		}
		p.seen[param] = true
		found := helper.scope.drains(helper.owner, nil, param, token.NoPos, p.decls, p.seen)
		delete(p.seen, param)
		if found {
			return true
		}
	}
	return false
}

func statementCall(stmt ast.Stmt) *ast.CallExpr {
	if expr, ok := stmt.(*ast.ExprStmt); ok {
		call, _ := ast.Unparen(expr.X).(*ast.CallExpr)
		return call
	}
	return nil
}

func (p groupDrainProof) nilTest(e ast.Expr, field string) bool {
	test, ok := ast.Unparen(e).(*ast.BinaryExpr)
	return ok && test.Op == token.NEQ && p.info.Types[ast.Unparen(test.Y)].IsNil() && p.commandField(test.X, field)
}

func (p groupDrainProof) cleanupStmt(stmt ast.Stmt) bool {
	if call := statementCall(stmt); call != nil {
		return p.cleanup(call)
	}
	switch stmt := stmt.(type) {
	case *ast.AssignStmt:
		for _, rhs := range stmt.Rhs {
			if call, ok := ast.Unparen(rhs).(*ast.CallExpr); ok && p.cleanup(call) {
				return true
			}
		}
	case *ast.DeferStmt:
		return p.cleanup(stmt.Call) && !p.hardExitAfter(commandBody(p.owner), p.run, stmt)
	case *ast.IfStmt:
		if stmt.Init != nil || stmt.Else != nil {
			return false
		}
		guarded := p.nilTest(stmt.Cond, "Process")
		// The sign-in runner also handles the foreground login command. In this
		// proof its input is already known to have Setpgid enabled.
		if p.owners[p.owner] == "cli/add.go:runWithForwardedSignals" {
			if and, ok := ast.Unparen(stmt.Cond).(*ast.BinaryExpr); ok && and.Op == token.LAND && p.nilTest(and.X, "SysProcAttr") {
				if flag, ok := ast.Unparen(and.Y).(*ast.SelectorExpr); ok {
					guarded = sysProcGroupField(guardVar(flag, p.info)) == "Setpgid" && p.commandField(flag.X, "SysProcAttr")
				}
			}
		}
		return guarded && p.block(stmt.Body.List, false, false, false)
	}
	return false
}

// Accept linear cleanup and the supervisors' wait/cancel select. Each select
// arm must drain or reach the common tail; only the signal-forwarding loop
// may repeat an undrained arm instead of leaving the function.
func (p groupDrainProof) block(stmts []ast.Stmt, supervisor, loop, tail bool) bool {
	for i, stmt := range stmts {
		if p.cleanupStmt(stmt) {
			return true
		}
		if supervisor {
			switch control := stmt.(type) {
			case *ast.SelectStmt:
				next := loop || p.block(stmts[i+1:], supervisor, false, tail)
				drainingArm := false
				for _, arm := range control.Body.List {
					body := arm.(*ast.CommClause).Body
					if p.block(body, false, false, false) {
						drainingArm = true
					} else if !next || !p.block(body, false, false, true) {
						return false
					}
				}
				return len(control.Body.List) != 0 && (!loop || drainingArm)
			case *ast.ForStmt:
				if p.owners[p.owner] == "cli/add.go:runWithForwardedSignals" && control.Init == nil && control.Cond == nil && control.Post == nil && len(control.Body.List) == 1 {
					if _, ok := control.Body.List[0].(*ast.SelectStmt); ok {
						return p.block(control.Body.List, true, true, false)
					}
				}
			}
		}
		if p.commandExits(stmt) {
			return false
		}
	}
	return tail
}

func (s *commandGuardScope) drains(owner ast.Node, target ast.Expr, param *types.Var, after token.Pos, decls map[types.Object]commandGuardCall, seen map[*types.Var]bool) bool {
	body := commandBody(owner)
	if body == nil {
		return false
	}
	p := groupDrainProof{commandGuardScope: s, target: target, param: param, decls: decls, seen: seen, owner: owner}
	found := false
	for _, site := range s.calls[owner] {
		call := site.call
		method, cmd := commandMethod(call, s.info)
		switch method {
		case "Start", "Run", "Output", "CombinedOutput", "Wait":
		default:
			continue
		}
		if call.End() < after || !s.matchesCommand(cmd, target, param) {
			continue
		}
		found = true
		if !p.afterExecution(body, call, method) && !(method == "Start" && p.acpHandoff(body, call)) {
			return false
		}
	}
	if found {
		return true
	}
	// A local helper can take ownership and execute/drain the command itself.
	// Its call must be on the enclosing path, not hidden inside a callback.
	for _, stmt := range body.List {
		if stmt.End() < after {
			continue
		}
		if p.cleanupStmt(stmt) {
			return true
		}
		if branch, ok := stmt.(*ast.IfStmt); ok {
			if cond, ok := ast.Unparen(branch.Cond).(*ast.BinaryExpr); ok {
				if call, ok := ast.Unparen(cond.X).(*ast.CallExpr); ok && p.cleanup(call) {
					return true
				}
			}
		}
		if p.commandExits(stmt) {
			return false
		}
	}
	return false
}

func (p groupDrainProof) afterExecution(body *ast.BlockStmt, run *ast.CallExpr, method string) bool {
	p.run = run
	proved := false
	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		if n != run {
			return !proved && run.Pos() >= n.Pos() && run.End() <= n.End()
		}
		for j := len(stack) - 1; j >= 0; j-- {
			var stmts []ast.Stmt
			switch block := stack[j].(type) {
			case *ast.BlockStmt:
				stmts = block.List
			case *ast.CommClause:
				stmts = block.Body
			case *ast.CaseClause:
				stmts = block.Body
			default:
				continue
			}
			if j+1 >= len(stack) {
				return false
			}
			for i, stmt := range stmts {
				if stmt != stack[j+1] {
					continue
				}
				switch stmt.(type) {
				case *ast.GoStmt, *ast.DeferStmt:
					return false // Cleanup in this block cannot follow asynchronous execution.
				}
				for _, before := range slices.Backward(stmts[:i]) {
					if _, ok := before.(*ast.LabeledStmt); ok {
						break // A jump could skip the preceding defer.
					}
					if d, ok := before.(*ast.DeferStmt); ok && p.cleanupStmt(d) {
						proved = true
						return false
					}
				}
				next := i + 1
				if method == "Start" && next < len(stmts) {
					if failure, ok := stmts[next].(*ast.IfStmt); ok && p.startFailure(failure, run, stmt) {
						next++
					}
				}
				if branch, ok := stmt.(*ast.IfStmt); !ok || method != "Start" || !p.startFailure(branch, run, nil) {
					if p.commandExits(stmt) {
						return false
					}
				}
				proved = p.block(stmts[next:], method == "Start", false, false)
				return false
			}
		}
		return false
	})
	return proved
}

func commandGuardParam(site commandGuardCall, i int) *types.Var {
	var sig *types.Signature
	if fn, ok := site.callee.(*types.Func); ok {
		sig = fn.Signature()
	} else if lit, ok := ast.Unparen(site.call.Fun).(*ast.FuncLit); ok {
		sig = site.scope.info.TypeOf(lit).(*types.Signature)
	} else {
		return nil
	}
	if sel, ok := ast.Unparen(site.call.Fun).(*ast.SelectorExpr); ok {
		if selection := site.scope.info.Selections[sel]; selection != nil && selection.Kind() == types.MethodExpr {
			i--
		}
	}
	params := sig.Params()
	if i < 0 || i >= params.Len() {
		return nil
	}
	return params.At(i).Origin()
}

// ACP transfers the running command into a returned client. Initialization
// failures must close that same client; close owns the transport-specific reap.
func (p groupDrainProof) acpHandoff(body *ast.BlockStmt, start *ast.CallExpr) bool {
	if p.owners[p.owner] != "acpbridge/transport.go:startACPClient" {
		return false
	}
	var client *types.Var
	clientType := p.pkg.Scope().Lookup("acpClient")
	if clientType == nil {
		return false
	}
	closeMethod, _, _ := types.LookupFieldOrMethod(types.NewPointer(clientType.Type()), false, p.pkg, "close")
	closeBody := commandBody(p.decls[closeMethod].owner)
	reap := p.pkg.Scope().Lookup("reapGroup")
	reapBody := commandBody(p.decls[reap].owner)
	if closeBody == nil || reapBody == nil {
		return false
	}
	// The cancellation grace is owned by reapGroup, not proc.StopGroup.
	if len(reapBody.List) == 0 {
		return false
	}
	reapCall := statementCall(reapBody.List[len(reapBody.List)-1])
	if reapCall == nil || guardMember(guardIdent(reapCall.Fun), p.info, guardProcPath) != "WaitGroupGone" {
		return false
	}
	pgid := reap.(*types.Func).Signature().Params().At(0)
	if guardVar(reapCall.Args[0], p.info) != pgid {
		return false
	}
	killsGroup := false
	for _, stmt := range reapBody.List {
		assign, ok := stmt.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			continue
		}
		call, ok := ast.Unparen(assign.Rhs[0]).(*ast.CallExpr)
		if !ok || guardMember(guardIdent(call.Fun), p.info, "syscall") != "Kill" || guardMember(guardIdent(call.Args[1]), p.info, "syscall") != "SIGKILL" {
			continue
		}
		neg, ok := ast.Unparen(call.Args[0]).(*ast.UnaryExpr)
		killsGroup = ok && neg.Op == token.SUB && guardVar(neg.X, p.info) == pgid
	}
	if !killsGroup {
		return false
	}
	reaps := false
	for _, stmt := range closeBody.List {
		branch, ok := stmt.(*ast.IfStmt)
		if !ok {
			continue
		}
		// ProbeGroup must be an OR condition, so its result alone can
		// trigger the reap even when the leader has already exited.
		cond := ast.Unparen(branch.Cond)
		for {
			or, ok := cond.(*ast.BinaryExpr)
			if !ok || or.Op != token.LOR {
				break
			}
			cond = ast.Unparen(or.Y)
		}
		cmp, ok := cond.(*ast.BinaryExpr)
		if !ok || cmp.Op != token.NEQ || guardMember(guardIdent(cmp.Y), p.info, guardProcPath) != "Gone" {
			continue
		}
		probe, ok := ast.Unparen(cmp.X).(*ast.CallExpr)
		if !ok || guardMember(guardIdent(probe.Fun), p.info, guardProcPath) != "ProbeGroup" {
			continue
		}
		for _, stmt := range branch.Body.List {
			if call := statementCall(stmt); call != nil && typedCallObject(call.Fun, p.info) == reap &&
				guardVar(call.Args[0], p.info) != nil && guardVar(call.Args[0], p.info) == guardVar(probe.Args[0], p.info) {
				reaps = true
				break
			}
			if p.commandExits(stmt) {
				break
			}
		}
	}
	if !reaps {
		return false
	}
	// Only recognize a successful return of the constructed owner or an error
	// return after a direct close of that owner in the initialization branch.
	for _, stmt := range body.List {
		switch stmt := stmt.(type) {
		case *ast.AssignStmt:
			if stmt.Pos() < start.End() || len(stmt.Lhs) != 1 || len(stmt.Rhs) != 1 || !guardPointerTo(p.info.TypeOf(stmt.Rhs[0]), p.pkg.Path(), "acpClient") {
				continue
			}
			addr, ok := ast.Unparen(stmt.Rhs[0]).(*ast.UnaryExpr)
			if !ok || addr.Op != token.AND {
				continue
			}
			lit, ok := ast.Unparen(addr.X).(*ast.CompositeLit)
			if !ok {
				continue
			}
			var ownsCmd, ownsPID bool
			visitStructLiteral(lit, p.info, func(field *types.Var, rhs ast.Expr) {
				nested, ok := ast.Unparen(rhs).(*ast.CompositeLit)
				if !ok || field.Name() != "proc" {
					return
				}
				visitStructLiteral(nested, p.info, func(field *types.Var, rhs ast.Expr) {
					switch field.Name() {
					case "cmd":
						ownsCmd = p.matchesCommand(rhs, p.target, p.param)
					case "pgid":
						ownsPID = p.pid(rhs)
					}
				})
			})
			if ownsCmd && ownsPID {
				client = guardVar(stmt.Lhs[0], p.info)
			}
		case *ast.IfStmt:
			if stmt.End() < start.Pos() || p.startFailure(stmt, start, nil) || !p.commandExits(stmt) {
				continue
			}
			if client == nil || stmt.Else != nil || len(stmt.Body.List) != 2 {
				return false
			}
			call := statementCall(stmt.Body.List[0])
			if call == nil || typedCallObject(call.Fun, p.info) != closeMethod {
				return false
			}
			sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
			if !ok || guardVar(sel.X, p.info) != client {
				return false
			}
			if _, ok := stmt.Body.List[1].(*ast.ReturnStmt); !ok {
				return false
			}
		case *ast.ReturnStmt:
			if stmt.Pos() > start.End() {
				return client != nil && len(stmt.Results) == 2 && guardVar(stmt.Results[0], p.info) == client && p.info.Types[ast.Unparen(stmt.Results[1])].IsNil()
			}
		default:
			if stmt.Pos() > start.End() && p.commandExits(stmt) {
				return false
			}
		}
	}
	return false
}

// Calls are grouped under their innermost function, so a stored closure
// contributes only when it is actually invoked.
func collectCommandHardExits(exits commandHardExits, calls []commandGuardCall, returns []commandGuardReturn) {
	for changed := true; changed; {
		changed = false
		for _, ret := range returns {
			if !exits.returns[ret.owner] && ret.scope.hardExitTarget(ret.value) {
				exits.returns[ret.owner] = true
				changed = true
			}
		}
		for _, site := range calls {
			s := site.scope
			if s.hardExitCallee(site.call) != nil {
				for i, arg := range site.call.Args {
					p := commandGuardParam(site, i)
					if p == nil || exits.params[p] {
						continue
					}
					if _, ok := p.Type().Underlying().(*types.Signature); ok && s.hardExitTarget(arg) {
						exits.params[p] = true
						changed = true
					}
				}
			}
			switch owner := site.owner.(type) {
			case *ast.FuncDecl:
				fn := s.info.Defs[owner.Name].(*types.Func).Origin()
				if !s.exits.funcs[fn] && s.hardExitCall(site.call) {
					s.exits.funcs[fn] = true
					changed = true
				}
			case *ast.FuncLit:
				if !s.exits.lits[owner] && s.hardExitCall(site.call) {
					s.exits.lits[owner] = true
					changed = true
				}
			}
		}
	}
}

const authCommandPath = "github.com/akleizor/ccmorph/cli/gatewayd"

func scanIsolatedCommands(pkgs []typedBuildPkg) []string {
	const (
		isolated    = 1 << iota
		authBuilder // ClaudeAuthCmd("login") does not isolate the foreground TTY.
	)
	builders := map[types.Object]int{}
	decls := map[types.Object]commandGuardCall{}
	rawSetups := map[ast.Node]bool{}
	var calls, exitCalls []commandGuardCall
	var returns []commandGuardReturn
	exits := commandHardExits{
		funcs: map[*types.Func]bool{}, lits: map[*ast.FuncLit]bool{},
		params: map[*types.Var]bool{}, returns: map[ast.Node]bool{}, decls: decls,
	}
	type builderRef struct {
		id   *ast.Ident
		obj  types.Object
		fset *token.FileSet
	}
	var refs []builderRef
	var findings []string
	for _, pkg := range pkgs {
		s := &commandGuardScope{pkg, collectGuardValues(pkg.files, pkg.pkg, pkg.info), map[ast.Node][]commandGuardCall{}, map[ast.Node]string{}, exits, hardExitTraps(pkg.pkg)}
		for _, file := range pkg.files {
			path := pkg.fset.PositionFor(file.Pos(), false).Filename
			procOwner := strings.HasPrefix(path, "util/proc/")
			ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					owner := enclosingProcessFunc(stack)
					c := commandGuardCall{call, owner, typedCallObject(call.Fun, pkg.info), s}
					exitCalls = append(exitCalls, c)
					if !procOwner {
						calls = append(calls, c)
						s.calls[owner] = append(s.calls[owner], c)
					}
				}
				switch n := n.(type) {
				case *ast.ReturnStmt:
					if len(n.Results) == 1 {
						if _, ok := pkg.info.TypeOf(n.Results[0]).Underlying().(*types.Signature); ok {
							returns = append(returns, commandGuardReturn{enclosingProcessFunc(stack), n.Results[0], s})
						}
					}
				case *ast.FuncDecl:
					decls[pkg.info.Defs[n.Name]] = commandGuardCall{owner: n, scope: s}
				}
				if procOwner {
					return true // Only the isolation policy exempts its primitive owners.
				}
				visitSysProcGroupSetups(n, pkg.info, s.values, func(field string, _ token.Pos) {
					if owner := enclosingProcessFunc(stack); owner != nil && enablesProcessGroup(field) {
						rawSetups[owner] = true
					}
				})
				switch n := n.(type) {
				case *ast.FuncDecl:
					fn := pkg.info.Defs[n.Name]
					owner := processGuardOwner(path, append(stack, n), pkg.info)
					s.owners[n] = owner
					if processGroupOwners[owner]&groupSetup != 0 && buildsExecCommand(fn.Type()) {
						builders[fn] = isolated
					}
				case *ast.FuncLit:
					s.owners[n] = processGuardOwner(path, append(stack, n), pkg.info)
				case *ast.Ident:
					if obj := commandGuardObject(pkg.info.Uses[n]); obj != nil && buildsExecCommand(obj.Type()) {
						refs = append(refs, builderRef{n, obj, pkg.fset})
					}
					switch name := guardMember(n, pkg.info, guardProcPath); name {
					case "BoundedCmd", "IsolateCmd", "IsolateGracefulCmd", "DrainGroup", "StopGroup":
						if !directCallOperand(n, stack) {
							findings = append(findings, fmt.Sprintf("%s: proc.%s must be a direct call", pkg.fset.PositionFor(n.Pos(), false), name))
						}
					}
				}
				return true
			})
		}
	}
	collectCommandHardExits(exits, exitCalls, returns)

	for fn, decl := range decls {
		if rawSetups[decl.owner] && buildsExecCommand(fn.Type()) {
			builders[fn] = isolated
		}
	}

	// Resolve builder wrappers and callbacks to a fixed point. In particular,
	// ClaudeAuthCmd is injected via resolveNonGatewayTarget into SubToken.
	login := func(site commandGuardCall, kind int) bool {
		if kind != authBuilder || len(site.call.Args) < 3 || site.call.Ellipsis.IsValid() {
			return false
		}
		arg := site.scope.info.Types[site.call.Args[2]].Value
		return arg != nil && arg.Kind() == constant.String && constant.StringVal(arg) == "login"
	}
	builderOwner := func(site commandGuardCall) *types.Func {
		if decl, ok := site.owner.(*ast.FuncDecl); ok {
			fn := site.scope.info.Defs[decl.Name].(*types.Func)
			if buildsExecCommand(fn.Type()) {
				return fn
			}
		}
		return nil
	}
	checked := map[*ast.Ident]bool{}
	for changed := true; changed; {
		changed = false
		mark := func(obj types.Object, kind int) {
			if builders[obj]|kind != builders[obj] {
				builders[obj] |= kind
				changed = true
			}
		}
		for _, site := range calls {
			if builders[site.callee] != 0 || isolationPrimitive(site.call.Fun, site.scope.info) != "" {
				if fn := builderOwner(site); fn != nil && !login(site, builders[site.callee]) {
					kind := isolated
					if fn.Pkg().Path() == authCommandPath && fn.Name() == "ClaudeAuthCmd" {
						kind = authBuilder
					}
					mark(fn, kind)
				}
			}
			for i, arg := range site.call.Args {
				if kind := builders[typedCallObject(arg, site.scope.info)]; kind != 0 {
					if p := commandGuardParam(site, i); p != nil && decls[site.callee].scope != nil && buildsExecCommand(p.Type()) {
						mark(p, kind)
						checked[commandGuardIdent(arg)] = true
					}
				}
			}
		}
	}
	for _, site := range calls {
		call, s := site.call, site.scope
		primitive := isolationPrimitive(call.Fun, s.info)
		kind := builders[site.callee]
		if kind != 0 {
			checked[commandGuardIdent(call.Fun)] = true
		}
		if primitive == "" && kind == 0 {
			if (!rawSetups[site.owner] && processGroupOwners[s.owners[site.owner]]&groupSetup == 0) || builderOwner(site) != nil {
				continue
			}
			method, cmd := commandMethod(call, s.info)
			switch method {
			case "Start", "Run", "Output", "CombinedOutput":
				if !s.drains(site.owner, cmd, nil, call.Pos(), decls, map[*types.Var]bool{}) {
					findings = append(findings, fmt.Sprintf("%s: isolated command requires proc.DrainGroup or proc.StopGroup", s.fset.PositionFor(call.Pos(), false)))
				}
			}
			continue
		}
		if builderOwner(site) != nil || login(site, kind) {
			continue
		}
		if s.drains(site.owner, call, nil, call.Pos(), decls, map[*types.Var]bool{}) {
			continue
		}
		if (primitive == "IsolateCmd" || primitive == "IsolateGracefulCmd") &&
			s.drains(site.owner, call.Args[0], nil, call.Pos(), decls, map[*types.Var]bool{}) {
			continue
		}
		findings = append(findings, fmt.Sprintf("%s: isolated command requires proc.DrainGroup or proc.StopGroup", s.fset.PositionFor(call.Pos(), false)))
	}

	// Reject opaque escapes rather than silently missing downstream callers.
	for _, ref := range refs {
		if builders[ref.obj] != 0 && !checked[ref.id] {
			findings = append(findings, fmt.Sprintf("%s: isolated command builder must be called directly or passed to a tracked callback parameter", ref.fset.PositionFor(ref.id.Pos(), false)))
		}
	}
	return findings
}

func TestIsolatedCommandsDrainGroup(t *testing.T) {
	t.Parallel()
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range builds {
		for _, finding := range scanIsolatedCommands(b.pkgs) {
			t.Errorf("%s/%s: %s", b.targetOS, b.arch, finding)
		}
	}
}

const leaseClientPath = "github.com/akleizor/ccmorph/util/daemonclient"

func leaseRoleParam(fn *types.Func) int {
	if fn.Pkg() == nil {
		return -1
	}
	sig := fn.Signature()
	switch fn.Pkg().Path() {
	case leaseClientPath:
		if sig.Recv() != nil || fn.Name() != "AcquireDaemonLease" && fn.Name() != "AcquireDaemonLeaseContext" {
			return -1
		}
	case authCommandPath:
		if fn.Name() != "AcquireProfile" || sig.Recv() == nil || !guardPointerTo(sig.Recv().Type(), authCommandPath, "Server") {
			return -1
		}
	default:
		return -1
	}
	for i := range sig.Params().Len() {
		if sig.Params().At(i).Name() == "role" {
			return i
		}
	}
	return -1
}

func leaseRequestRole(field *types.Var) bool {
	if field == nil || !field.IsField() || field.Pkg() == nil || field.Pkg().Path() != leaseClientPath || field.Name() != "Role" {
		return false
	}
	req := field.Pkg().Scope().Lookup("LeaseRequest")
	if req == nil {
		return false
	}
	obj, _, _ := types.LookupFieldOrMethod(req.Type(), false, field.Pkg(), "Role")
	return field == obj
}

func scanLeaseRoles(pkgs []typedBuildPkg) []string {
	type roleExpr struct {
		expr  ast.Node
		scope *commandGuardScope
	}
	inputs := map[*types.Var][]roleExpr{}
	writes := map[*types.Var][]roleExpr{}
	unknown := map[*types.Var]bool{}
	params := map[*types.Var]*types.Func{}
	returns := map[*types.Func][]roleExpr{}
	escaped := map[*types.Func]bool{}
	forwarded := map[roleExpr]*types.Var{}
	isString := func(t types.Type) bool {
		b, ok := t.Underlying().(*types.Basic)
		return ok && b.Info()&types.IsString != 0
	}
	var sinks []roleExpr
	for _, pkg := range pkgs {
		scope := &commandGuardScope{typedBuildPkg: pkg}
		// Parameters get their initial values from callers. Exclude their
		// declarations so collectGuardValues still reports any opaque writes.
		valueInfo := *pkg.info
		valueInfo.Defs = maps.Clone(pkg.info.Defs)
		called := map[*ast.Ident]bool{}
		check := func(e ast.Expr) { sinks = append(sinks, roleExpr{e, scope}) }
		for _, file := range pkg.files {
			ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
				switch n := n.(type) {
				case *ast.FuncDecl:
					fn := pkg.info.Defs[n.Name].(*types.Func)
					for _, field := range n.Type.Params.List {
						for _, id := range field.Names {
							params[guardVar(id, pkg.info)] = fn
							delete(valueInfo.Defs, id)
						}
					}
				case *ast.ReturnStmt:
					if decl, ok := enclosingProcessFunc(stack).(*ast.FuncDecl); ok {
						fn := pkg.info.Defs[decl.Name].(*types.Func)
						if res := fn.Signature().Results(); res.Len() == 1 && isString(res.At(0).Type()) {
							var result ast.Node = n
							if len(n.Results) == 1 {
								result = n.Results[0]
							}
							returns[fn] = append(returns[fn], roleExpr{result, scope})
						}
					}
				case *ast.CallExpr:
					fn, ok := typedCallObject(n.Fun, pkg.info).(*types.Func)
					if !ok {
						break
					}
					called[commandGuardIdent(n.Fun)] = true
					site := commandGuardCall{call: n, callee: fn, scope: scope}
					var tuple *types.Tuple
					if len(n.Args) == 1 {
						tuple, _ = pkg.info.TypeOf(n.Args[0]).(*types.Tuple)
					}
					if tuple != nil {
						for p := range fn.Signature().Params().Variables() {
							unknown[p.Origin()] = true
						}
					} else {
						for i, arg := range n.Args {
							if param := commandGuardParam(site, i); param != nil && isString(param.Type()) {
								inputs[param] = append(inputs[param], roleExpr{arg, scope})
							}
						}
					}
					if i := leaseRoleParam(fn); i >= 0 {
						if sel, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok {
							if selection := pkg.info.Selections[sel]; selection != nil && selection.Kind() == types.MethodExpr {
								i++
							}
						}
						if tuple == nil && i < len(n.Args) {
							check(n.Args[i])
						} else {
							check(n)
						}
					}
				case *ast.Ident:
					if fn, ok := commandGuardObject(pkg.info.Uses[n]).(*types.Func); ok && !called[n] {
						escaped[fn] = true
						if leaseRoleParam(fn) >= 0 {
							check(n) // An indirect call hides its role argument.
						}
					}
				case *ast.CompositeLit:
					visitStructLiteral(n, pkg.info, func(field *types.Var, e ast.Expr) {
						if !leaseRequestRole(field) {
							return
						}
						check(e)
						if decl, ok := enclosingProcessFunc(stack).(*ast.FuncDecl); ok && decl.Recv == nil && pkg.pkg.Path() == leaseClientPath && decl.Name.Name == "AcquireDaemonLeaseContext" {
							if role := guardVar(e, pkg.info); role != nil && role.Name() == "role" && params[role] == pkg.info.Defs[decl.Name] {
								forwarded[roleExpr{e, scope}] = role
							}
						}
					})
				case *ast.AssignStmt:
					for i, lhs := range n.Lhs {
						if leaseRequestRole(guardVar(lhs, pkg.info)) {
							if n.Tok == token.ASSIGN && len(n.Lhs) == len(n.Rhs) {
								check(n.Rhs[i])
							} else {
								check(lhs)
							}
						}
					}
				case *ast.UnaryExpr:
					if n.Op == token.AND && leaseRequestRole(guardVar(n.X, pkg.info)) {
						check(n)
					}
				}
				return true
			})
		}
		values := collectGuardValues(pkg.files, pkg.pkg, &valueInfo)
		for v, history := range values.writes {
			if !isString(v.Type()) {
				continue
			}
			for _, e := range history {
				writes[v] = append(writes[v], roleExpr{e, scope})
			}
		}
		for v := range values.unknown {
			unknown[v] = true
		}
	}

	// Only the untouched parameter forwarded into the client's own wire
	// payload is exempt. The direct call boundaries check its inputs.
	sinks = slices.DeleteFunc(sinks, func(site roleExpr) bool {
		v := forwarded[site]
		return v != nil && !unknown[v] && len(writes[v]) == 0
	})
	isNamed := func(site roleExpr) bool {
		e, _ := site.expr.(ast.Expr)
		info := site.scope.info
		obj, ok := info.Uses[guardIdent(e)].(*types.Const)
		if !ok || obj.Pkg() == nil || obj.Pkg().Path() != leaseClientPath || obj.Parent() != obj.Pkg().Scope() {
			return false
		}
		return obj.Name() == "RoleSession" || obj.Name() == "RoleSubagent"
	}
	sources := func(site roleExpr) []roleExpr {
		info := site.scope.info
		e, _ := site.expr.(ast.Expr)
		if v := guardVar(e, info); v != nil && !v.IsField() && !unknown[v] {
			if fn := params[v]; fn != nil && (escaped[fn] || len(inputs[v]) == 0) {
				return nil
			}
			if slices.ContainsFunc(writes[v], func(write roleExpr) bool { return write.expr == nil }) {
				return nil // The variable can still have its zero value.
			}
			return slices.Concat(inputs[v], writes[v])
		}
		if call, ok := ast.Unparen(e).(*ast.CallExpr); ok {
			if fn, ok := typedCallObject(call.Fun, info).(*types.Func); ok && fn.Signature().Results().Len() == 1 {
				return returns[fn]
			}
		}
		return nil
	}

	// Follow all possible sources. A recursive forwarding chain is allowed
	// only if it has a concrete source; a cycle alone proves nothing.
	deps := map[roleExpr][]roleExpr{}
	users := map[roleExpr][]roleExpr{}
	grounded := map[roleExpr]bool{}
	var terminals []roleExpr
	var collect func(roleExpr)
	collect = func(site roleExpr) {
		if _, visited := deps[site]; visited {
			return
		}
		deps[site] = sources(site)
		if len(deps[site]) == 0 {
			terminals = append(terminals, site)
			grounded[site] = true
		}
		for _, source := range deps[site] {
			users[source] = append(users[source], site)
			collect(source)
		}
	}
	for _, sink := range sinks {
		collect(sink)
	}
	for len(terminals) > 0 {
		site := terminals[len(terminals)-1]
		terminals = terminals[:len(terminals)-1]
		for _, user := range users[site] {
			if !grounded[user] {
				grounded[user] = true
				terminals = append(terminals, user)
			}
		}
	}
	var findings []string
	seen := map[roleExpr]bool{}
	var trace func(roleExpr)
	trace = func(site roleExpr) {
		if seen[site] {
			return
		}
		seen[site] = true
		if !grounded[site] || len(deps[site]) == 0 {
			if !isNamed(site) {
				findings = append(findings, fmt.Sprintf("%s: use daemonclient.RoleSession or daemonclient.RoleSubagent", site.scope.fset.PositionFor(site.expr.Pos(), false)))
			}
			return
		}
		for _, source := range deps[site] {
			trace(source)
		}
	}
	for _, sink := range sinks {
		trace(sink)
	}
	return findings
}

func TestLeaseRoleUsesNamedConstants(t *testing.T) {
	t.Parallel()
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range builds {
		for _, finding := range scanLeaseRoles(b.pkgs) {
			t.Errorf("%s/%s: %s", b.targetOS, b.arch, finding)
		}
	}
}

func TestLeaseRoleUsesNamedConstantsFixture(t *testing.T) {
	t.Parallel()
	imp := processFixtureImporter(t).(guardBuildImporter)
	var pkgs []typedBuildPkg
	var want []string
	wantFindings := func(path, source string) {
		for i, line := range strings.Split(source, "\n") {
			if strings.HasSuffix(line, "// want finding") {
				want = append(want, fmt.Sprintf("%s:%d", path, i+1))
			}
		}
	}
	for _, stub := range []struct{ pkg, source string }{
		{leaseClientPath, `package daemonclient
const RoleSession = "session"
const RoleSubagent = "subagent"
type LeaseRequest struct { Profile, Role string }
func AcquireDaemonLease(profile, role string)
func AcquireDaemonLeaseContext(ctx any, profile, role string) { _ = LeaseRequest{Role: role} }
func otherInternalCall() { AcquireDaemonLease("p", "session") } // want finding
func otherInternalRole() { _ = LeaseRequest{Role: "session"} } // want finding
`},
		{authCommandPath, `package gatewayd
import d "` + leaseClientPath + `"
var SavedRole = d.RoleSession
func NamedRole(ok bool) string { if ok { return d.RoleSubagent }; return SavedRole }
func Wrap(r string) { forward(r) }
func forward(r string) { _ = d.LeaseRequest{Role: r}; Wrap(r) }
type Server struct{}
func (*Server) AcquireProfile(ctx any, profile, model, role string, pid int)
`},
	} {
		fset := token.NewFileSet()
		path := stub.pkg + "/stub.go"
		wantFindings(path, stub.source)
		f, err := parser.ParseFile(fset, path, stub.source, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files := []*ast.File{f}
		pkg, info := guardTypeCheck(t, fset, types.Config{Importer: imp}, stub.pkg, files)
		imp.checked[stub.pkg] = pkg
		pkgs = append(pkgs, typedBuildPkg{fset, files, pkg, info})
	}
	const fixture = `package fixture
import (d "` + leaseClientPath + `"; g "` + authCommandPath + `")
const other = d.RoleSession
func roles(s *g.Server, request *d.LeaseRequest, dynamic string, ok bool) {
 d.AcquireDaemonLease("profile", "session") // want finding
 d.AcquireDaemonLeaseContext(nil, "profile", other) // want finding
 s.AcquireProfile(nil, "profile", "model", "sub" + "agent", 0) // want finding
 (*g.Server).AcquireProfile(s, nil, "profile", "model", "subagent", 0) // want finding
 _ = d.LeaseRequest{Role: "session"} // want finding
 _ = d.LeaseRequest{"profile", "subagent"} // want finding
 request.Role = "session" // want finding
 d.AcquireDaemonLease("profile", d.RoleSession)
 d.AcquireDaemonLeaseContext(nil, "profile", d.RoleSubagent)
 s.AcquireProfile(nil, "profile", "model", d.RoleSession, 0)
 (*g.Server).AcquireProfile(s, nil, "profile", "model", d.RoleSubagent, 0)
 _ = d.LeaseRequest{Role: d.RoleSession}
 request.Role = d.RoleSubagent
 roleFromBranch := d.RoleSubagent
 if ok { roleFromBranch = d.RoleSession }
 d.AcquireDaemonLease("p", roleFromBranch)
 s.AcquireProfile(nil, "profile", "model", dynamic, 0) // want finding
 _ = struct{ Role string }{Role: "same field name"}
 role := "session" // want finding
 d.AcquireDaemonLease("p", role)
 wrap("subagent") // want finding
 named := d.RoleSession
 d.AcquireDaemonLease("p", named)
 wrap(d.RoleSubagent)
 g.Wrap("session") // want finding
 g.Wrap(d.RoleSession)
 d.AcquireDaemonLease("p", typo())
 m := map[string]string{"k": "session"}
 d.AcquireDaemonLease("p", m["k"]) // want finding
 d.AcquireDaemonLease("p", "se" + tail()) // want finding
 d.AcquireDaemonLease("p", g.NamedRole(ok))
 d.AcquireDaemonLease("p", cycle()) // want finding
 d.AcquireDaemonLease("p", g.SavedRole)
 g.SavedRole = d.RoleSubagent
}
func wrap(r string) { d.AcquireDaemonLease("p", r) }
func typo() string { return "sesion" } // want finding
func tail() string { return "ssion" }
func cycle() string { return cycle() }
`
	fset := token.NewFileSet()
	const path = "pkg/lease.go"
	wantFindings(path, fixture)
	f, err := parser.ParseFile(fset, path, fixture, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	files := []*ast.File{f}
	pkg, info := guardTypeCheck(t, fset, types.Config{Importer: imp}, "example.com/fixture", files)
	got := scanLeaseRoles(append(pkgs, typedBuildPkg{fset, files, pkg, info}))
	for i, finding := range got {
		pos, _, _ := strings.Cut(finding, ": ")
		got[i] = pos[:strings.LastIndexByte(pos, ':')]
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("fixture finding lines = %v, want %v", got, want)
	}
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
func RunOutput(context.Context, string, ...string) ([]byte, error)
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
import ("os"; "os/exec"; s "syscall")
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
func parameterPID(pid int) { _ = s.Kill(pid, s.SIGTERM) }
var callback = func(pid int) { _ = s.Kill(pid, s.SIGTERM) }
func multiply(pid int) { _ = s.Kill(pid * -1, s.SIGTERM) }
func negate(pid int) int { return -pid }
func helper(pid int) { _ = s.Kill(negate(pid), s.SIGTERM) }
const killTrap = s.SYS_KILL
func raw(pid uintptr) { _, _, _ = s.Syscall(killTrap, pid, 0, 0) }
func raw6(pid uintptr) { _, _, _ = s.Syscall6(killTrap, pid, 0, 0, 0, 0, 0) }
func rawDirect(pid uintptr) { _, _, _ = s.RawSyscall(s.SYS_KILL, pid, 0, 0) }
func setGroup(pid int) { _ = s.Setpgid(pid, pid) }
func pointer(a *s.SysProcAttr) { p := &(a.Setpgid); *p = true }
func groupProcess(pid int) { p, _ := os.FindProcess(-pid); _ = p.Kill() }
func selfGroup() { _ = s.Kill(0, s.SIGTERM) }
var killAlias = s.Kill
func overwritten() { pid := os.Getpid(); pid = -pid; _ = s.Kill(pid, s.SIGTERM) }
func escaped() { pid := os.Getpid(); p := &pid; *p = -pid; _ = s.Kill(pid, s.SIGTERM) }
func disabled(a *s.SysProcAttr) {
 a.Setpgid = false
 _ = s.SysProcAttr{Setpgid: false}
}
func detached() {
 cmd := exec.Command("x")
 cmd.SysProcAttr = &s.SysProcAttr{Setsid: true}
 _ = cmd.Run()
}
func assignSession(a *s.SysProcAttr) { a.Setsid = true }
func pointerSession(a *s.SysProcAttr) { p := &(a.Setsid); *p = true }
func setSession() { s.Setsid() }
var setSessionAlias = s.Setsid
func rawSetGroup() { s.RawSyscall(s.SYS_SETPGID, 0, 0, 0) }
func rawSetSession() { s.RawSyscall(s.SYS_SETSID, 0, 0, 0) }
func foregroundLiteral() { _ = s.SysProcAttr{Foreground: true} }
func foregroundAssignment(a *s.SysProcAttr) { a.Foreground = true }
func foregroundPointer(a *s.SysProcAttr) { p := &a.Foreground; *p = true }
func foregroundDisabled(a *s.SysProcAttr) { a.Foreground = false; _ = s.SysProcAttr{Foreground: false} }
func audit26R3SelfKill() { _ = s.Kill(os.Getpid(), s.SIGKILL) }
func audit26R3SelfHandle() { self, _ := os.FindProcess(os.Getpid()); _ = self.Kill() }
func audit26R3SelfAlias() { own := os.Getpid(); _ = s.Kill(own, s.SIGTERM) }
func rawExitTrapAudit27D3() { _, _, _ = s.RawSyscall(s.SYS_EXIT, 1, 0, 0) }
func rawExecveTrapAudit27D3() { _, _, _ = s.Syscall(s.SYS_EXECVE, 0, 0, 0) }
`
	assertGuardFixture(t, "pkg/bounded.go", fixture, scanBoundedCmd, 3, 4, 5, 8, 11, 15, 18, 20, 21, 22, 23, 25, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36, 43, 46, 47, 48, 49, 50, 51, 52, 53, 54, 56, 57, 58, 59, 60)
	assertGuardFixture(t, "util/proc/bounded.go", fixture, scanBoundedCmd)
	assertGuardFixture(t, "cli/launch.go", `package cli
import ("os"; "os/signal"; "syscall")
type sessionState struct{}
func (sessionState) signals() {
 sig := syscall.SIGKILL
 signal.Reset(sig)
 _ = syscall.Kill(os.Getpid(), sig)
}
`, scanBoundedCmd, 7)

	const canonical = `package fixture
import ("context"; "os"; "os/exec"; "syscall"; p "` + guardProcPath + `")
func run(ctx context.Context, cmd *exec.Cmd, pid int, done <-chan struct{}) {
 _ = p.BoundedCmd(ctx, "helper")
 _ = p.IsolateCmd(cmd)
 _ = p.IsolateGracefulCmd(cmd, 0)
 p.StopGroup(pid, done, 0)
 p.DrainGroup(pid, 0)
 _ = syscall.Kill(cmd.Process.Pid, syscall.SIGTERM)
 const one = 1
 _ = syscall.Kill(one, syscall.SIGTERM)
 _ = syscall.Kill(os.Getppid(), syscall.SIGTERM)
 var child = cmd.Process.Pid
 _, _ = os.FindProcess(child)
}
`
	got := typedGuardFixture(t, fstest.MapFS{"pkg/shared.go": {Data: []byte(canonical)}}, processFixtureImporter(t), scanBoundedCmd)
	if len(got) != 0 {
		t.Fatalf("shared process operations flagged: %v", got)
	}
}

func TestIsolatedCommandsDrainGroupFixture(t *testing.T) {
	t.Parallel()
	imp := processFixtureImporter(t).(guardBuildImporter)
	fset := token.NewFileSet()
	parse := func(path, source string) *ast.File {
		t.Helper()
		f, err := parser.ParseFile(fset, path, source, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	gateway := []*ast.File{parse("cli/gatewayd/fake.go", `package gatewayd
import ("context"; "os/exec"; "syscall"; p "`+guardProcPath+`")
var execSyscall = syscall.Exec
func Hop() { _ = execSyscall("x", []string{"x"}, nil) }
func ClaudeAuthCmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
 if len(args) > 0 && args[0] == "login" { return exec.CommandContext(ctx, "x") }
 return p.BoundedCmd(ctx, "x")
}
func Inject(ctx context.Context, build func(context.Context, string, ...string) *exec.Cmd) {
 _, _ = build(ctx, "dir", "status").Output()
}
`)}
	gatewayPkg, gatewayInfo := guardTypeCheck(t, fset, types.Config{Importer: imp}, authCommandPath, gateway)
	imp.checked[authCommandPath] = gatewayPkg
	caller := []*ast.File{parse("cli/fake.go", `package cli
import ("context"; "log"; "os"; "os/exec"; "runtime"; "syscall"; p "`+guardProcPath+`"; g "`+authCommandPath+`")
func missing(ctx context.Context) { _, _ = p.BoundedCmd(ctx, "x").Output() }
func direct(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 _ = cmd.Run()
 if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) }
}
func shared(ctx context.Context) { _, _ = p.RunOutput(ctx, "x") }
func login(ctx context.Context) { _ = g.ClaudeAuthCmd(ctx, "dir", "login").Run() }
func status(ctx context.Context) { _ = g.ClaudeAuthCmd(ctx, "dir", "status").Run() }
func helper(cmd *exec.Cmd) { _ = cmd.Run(); p.StopGroup(cmd.Process.Pid, nil, 0) }
func forwarded(cmd *exec.Cmd) { p.IsolateGracefulCmd(cmd, 0); helper(cmd) }
func withAlias(ctx context.Context) {
 cmd := p.IsolateCmd(exec.CommandContext(ctx, "x"))
 alias := cmd
 defer func() { if alias.Process != nil { p.DrainGroup(alias.Process.Pid, 0) } }()
 _ = alias.Run()
}
func wrong(ctx context.Context, other *exec.Cmd) {
 _ = p.BoundedCmd(ctx, "x").Run()
 p.DrainGroup(other.Process.Pid, 0)
}
func inject(ctx context.Context) { g.Inject(ctx, g.ClaudeAuthCmd) }
var opaque = g.ClaudeAuthCmd
func exitBeforeDrain(ctx context.Context) error {
 cmd := p.BoundedCmd(ctx, "x")
 if err := cmd.Run(); err != nil { return err }
 p.DrainGroup(cmd.Process.Pid, 0)
 return nil
}
func deadDrain(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 _ = cmd.Run()
 if false { p.DrainGroup(cmd.Process.Pid, 0) }
}
func deferAfterStart(ctx context.Context) error {
 cmd := p.BoundedCmd(ctx, "x")
 if err := cmd.Start(); err != nil { return err }
 defer p.DrainGroup(cmd.Process.Pid, 0)
 return cmd.Wait()
}
func guardedDefer(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if false { p.DrainGroup(cmd.Process.Pid, 0) } }()
 _ = cmd.Run()
}
func exitAfterRun(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 if err := cmd.Run(); err != nil { os.Exit(1) }
 p.DrainGroup(cmd.Process.Pid, 0)
}
func panicAfterRun(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 if err := cmd.Run(); err != nil { panic(err) }
 p.DrainGroup(cmd.Process.Pid, 0)
}
func panicWithDefer(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 if err := cmd.Run(); err != nil { panic(err) }
}
func exitWithDefer(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 if err := cmd.Run(); err != nil { os.Exit(1) }
}
func goexitAfterRun(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 _ = cmd.Run()
 runtime.Goexit()
 p.DrainGroup(cmd.Process.Pid, 0)
}
func fatalWithDefer(ctx context.Context, l *log.Logger) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 _ = cmd.Run()
 (*log.Logger).Fatalf(l, "failed")
}
func lateDeferBeforeExit(ctx context.Context) error {
 cmd := p.BoundedCmd(ctx, "x")
 if err := cmd.Start(); err != nil { return err }
 defer p.DrainGroup(cmd.Process.Pid, 0)
 log.Fatalln("failed")
 return cmd.Wait()
}
func foregroundWithoutDrain() {
 cmd := exec.Command("x")
 cmd.SysProcAttr = &syscall.SysProcAttr{Foreground: true}
 _ = cmd.Run()
}
func syscallExitWithDefer(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 if err := cmd.Run(); err != nil { syscall.Exit(1) }
}
func syscallExecWithDeferAudit23Defect2(ctx context.Context) error {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 _ = cmd.Run()
 return syscall.Exec("x", []string{"x"}, nil)
}
var execSyscall = syscall.Exec
func hop() { _ = syscall.Exec("x", []string{"x"}, nil) }
func relay() { g.Hop() }
func aliasAudit24Defect3(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 _ = cmd.Run()
 _ = execSyscall("x", []string{"x"}, nil)
}
func helperAudit24Defect3(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 _ = cmd.Run()
 hop()
}
func crossPackageAudit24Defect3(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 _ = cmd.Run()
 relay()
}
func closureAudit24Defect3(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 _ = cmd.Run()
 exit := func() { hop() }
 exit()
}
func storeExit() { _ = func() { hop() } }
func uncalledClosureAudit24Defect3(ctx context.Context) {
 cmd := p.BoundedCmd(ctx, "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 _ = cmd.Run()
 storeExit()
}
`)}
	caller = append(caller, parse("adapter/adapter.go", `package cli
import ("os/exec"; "syscall")
var runCommandContext = func(cmd *exec.Cmd) {
 cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
 _ = cmd.Run()
}
`))
	callerPkg, callerInfo := guardTypeCheck(t, fset, types.Config{Importer: imp}, "example.com/fixture", caller)
	got := scanIsolatedCommands([]typedBuildPkg{{fset, gateway, gatewayPkg, gatewayInfo}, {fset, caller, callerPkg, callerInfo}})
	for i, finding := range got {
		pos, _, _ := strings.Cut(finding, ": ")
		got[i] = pos[:strings.LastIndexByte(pos, ':')]
	}
	want := []string{"cli/gatewayd/fake.go:10", "cli/fake.go:3", "cli/fake.go:11", "cli/fake.go:21", "cli/fake.go:27", "cli/fake.go:33", "cli/fake.go:44", "cli/fake.go:49", "cli/fake.go:54", "cli/fake.go:64", "cli/fake.go:69", "cli/fake.go:75", "cli/fake.go:81", "cli/fake.go:90", "cli/fake.go:93", "cli/fake.go:98", "cli/fake.go:107", "cli/fake.go:113", "cli/fake.go:119", "cli/fake.go:125", "adapter/adapter.go:5", "cli/fake.go:25"}
	if !slices.Equal(got, want) {
		t.Fatalf("fixture findings = %v, want %v", got, want)
	}
}

func TestHardExitDrainAudit25D5Fixture(t *testing.T) {
	t.Parallel()
	imp := processFixtureImporter(t)
	const setup = `cmd := p.BoundedCmd(context.Background(), "x")`
	const drain = `defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()`
	const run = `_ = cmd.Run()`
	const exec = `syscall.Exec("x", nil, nil)`
	const signature = `func(string, []string, []string) error`
	const hop = `func hop(f ` + signature + `) { _ = f("x", nil, nil) }`
	tests := []struct {
		name, decls, params, body string
		want                      []string
		requiresTrap              string
	}{
		{"audit26-r3-allowlisted-owner-must-drain", "", "", drain + "; defer " + exec + "; " + run, []string{"drain"}, ""},
		{"late-transitive-defer", `func hop() { _ = ` + exec + ` }`, "", drain + "; defer hop(); " + run, []string{"drain"}, ""},
		{"passed-primitive", hop, "", drain + "; " + run + "; hop(syscall.Exec)", []string{"drain"}, ""},
		{"enclosing-param", `func caller() { execRunLaunch(syscall.Exec) }`, "ex " + signature, drain + "; " + run + `; _ = ex("x", nil, nil)`, []string{"drain"}, ""},
		{"invoked-return", `func ex() ` + signature + ` { return syscall.Exec }`, "", drain + "; " + run + `; _ = ex()("x", nil, nil)`, []string{"drain"}, ""},
		{"passed-literal", `func hop(f func()) { f() }`, "", drain + "; " + run + `; hop(func(){ os.Exit(1) })`, []string{"drain"}, ""},
		{"returned-literal", `func ex() func() { return func(){ os.Exit(1) } }`, "", drain + "; " + run + `; ex()()`, []string{"drain"}, ""},
		{"earlier-defer", "", "", "defer os.Exit(1); " + drain + "; " + run, nil, ""},
		{"earlier-defer-after-run", "", "", run + "; defer os.Exit(1); " + drain, nil, ""},
		{"eager-defer-operand-before-run", `func ex() int { os.Exit(1); return 0 }; func noop(int) {}`, "", drain + "; defer noop(ex()); " + run, nil, ""},
		{"eager-defer-operand-after-run", `func ex() int { os.Exit(1); return 0 }; func noop(int) {}`, "", drain + "; " + run + "; defer noop(ex())", []string{"drain"}, ""},
		{"audit26-r3-self-kill", "", "", drain + "; " + run + "; syscall.Kill(os.Getpid(), syscall.SIGKILL)", []string{"drain"}, ""},
		{"audit26-r3-self-handle", "", "", drain + "; " + run + "; self, _ := os.FindProcess(os.Getpid()); self.Kill()", []string{"drain"}, ""},
		{"callback-not-called", `func ex() func() { return func(){ os.Exit(1) } }; func store(func()) {}`, "", drain + "; " + run + `; store(ex())`, nil, ""},
		{"raw-exit-trap-audit27-d3", "", "", drain + "; " + run + "; _, _, _ = syscall.RawSyscall(syscall.SYS_EXIT, 1, 0, 0)", []string{"drain"}, ""},
		{"raw-execve-trap-audit27-d3", "", "", drain + "; " + run + "; _, _, _ = syscall.Syscall(syscall.SYS_EXECVE, 0, 0, 0)", []string{"drain"}, ""},
		{"raw-exit-group-trap-audit27-d3", "", "", drain + "; " + run + "; _, _, _ = syscall.RawSyscall6(syscall.SYS_EXIT_GROUP, 1, 0, 0, 0, 0, 0)", []string{"drain"}, "SYS_EXIT_GROUP"},
		{"raw-benign-trap-audit27-d3", "", "", drain + "; " + run + "; _, _, _ = syscall.Syscall(syscall.SYS_READ, 0, 0, 0)", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.requiresTrap != "" && !hostTrapAvailable(t, tt.requiresTrap) {
				t.Skipf("syscall.%s is not defined on %s", tt.requiresTrap, runtime.GOOS)
			}
			source := `package cli
import ("context"; "os"; "syscall"; p "` + guardProcPath + `")
var _ = syscall.EINVAL
var _ = os.Args
` + tt.decls + `
func execRunLaunch(` + tt.params + `) { ` + setup + `; ` + tt.body + ` }`
			findings := scanIsolatedCommands([]typedBuildPkg{hardExitFixturePkg(t, imp, "github.com/akleizor/ccmorph/cli", "cli/main.go", source)})
			var got []string
			for _, f := range findings {
				switch {
				case strings.Contains(f, "isolated command requires proc.DrainGroup"):
					got = append(got, "drain")
				default:
					t.Errorf("unexpected finding: %s", f)
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("findings = %v, want %v; diagnostics: %v", got, tt.want, findings)
			}
		})
	}
}

func TestRawHardExitDispatchersAudit29D3Fixture(t *testing.T) {
	t.Parallel()
	const dispatchers = `
const SYS_EXIT = 1
func Syscall9(trap, a1, a2, a3, a4, a5, a6, a7, a8, a9 uintptr) (uintptr, uintptr, uintptr)
func AllThreadsSyscall(trap, a1, a2, a3 uintptr) (uintptr, uintptr, uintptr)
func AllThreadsSyscall6(trap, a1, a2, a3, a4, a5, a6 uintptr) (uintptr, uintptr, uintptr)
`
	// Type-check the Darwin and Linux dispatcher signatures on every host.
	base := processFixtureImporter(t)
	for _, path := range []string{"syscall", "golang.org/x/sys/unix"} {
		t.Run(path, func(t *testing.T) {
			stub := hardExitFixturePkg(t, base, path, "dispatch.go", "package "+filepath.Base(path)+dispatchers)
			imp := guardBuildImporter{external: base, checked: map[string]*types.Package{path: stub.pkg}}
			for _, tt := range []struct{ name, args string }{
				{"Syscall9", "1, 0, 0, 0, 0, 0, 0, 0, 0"},
				{"AllThreadsSyscall", "1, 0, 0"},
				{"AllThreadsSyscall6", "1, 0, 0, 0, 0, 0"},
			} {
				t.Run(tt.name, func(t *testing.T) {
					source := `package cli
import ("context"; sys "` + path + `"; p "` + guardProcPath + `")
func caller() {
 cmd := p.BoundedCmd(context.Background(), "x")
 defer func() { if cmd.Process != nil { p.DrainGroup(cmd.Process.Pid, 0) } }()
 _ = cmd.Run()
 _, _, _ = sys.` + tt.name + `(sys.SYS_EXIT, ` + tt.args + `)
}`
					pkg := hardExitFixturePkg(t, imp, cliPackagePath, "cli/fake.go", source)
					if got := scanBoundedCmd(pkg.fset, pkg.files, pkg.pkg, pkg.info); !slices.Equal(got, []string{"cli/fake.go:7:12"}) {
						t.Errorf("bounded-command findings = %v, want the raw exit call", got)
					}
					if got := scanIsolatedCommands([]typedBuildPkg{pkg}); len(got) != 1 || !strings.Contains(got[0], "isolated command requires proc.DrainGroup") {
						t.Errorf("isolated-command findings = %v, want one drain violation", got)
					}
				})
			}
		})
	}
}

func TestHardExitReferencePolicyFixture(t *testing.T) {
	t.Parallel()
	imp := processFixtureImporter(t)
	const seam = `var execSyscall = syscall.Exec`
	const call = `("x", nil, nil)`
	tests := []struct {
		name, path, source, primitive, requiresTrap string
	}{
		{"approved-core", "cmd/ccmorph-core/main.go", `func main() { os.Exit(1) }`, "", ""},
		{"approved-driver", "cmd/ccmorph-driver-agy/main.go", `func main() { os.Exit(1) }`, "", ""},
		{"approved-fake-driver", "cmd/testdata/fakedriver/main.go", `func main() { log.Fatal("exit") }`, "", ""},
		{"unapproved-logger-method", "cmd/testdata/fakedriver/main.go", `func main() { log.Default().Fatal("exit") }`, "(*log.Logger).Fatal", ""},
		{"wrong-primitive", "cmd/ccmorph-core/main.go", `func main() { syscall.Exit(1) }`, "syscall.Exit", ""},
		{"cmd-helper", "cmd/ccmorph-core/main.go", `func helper() { os.Exit(1) }`, "os.Exit", ""},
		{"approved-owner-callback", "cmd/ccmorph-core/main.go", `func main() { var once sync.Once; once.Do(func(){ os.Exit(1) }) }`, "os.Exit", ""},
		{"audit26-r3-interface", "cli/fake.go", `type E interface{ X() }; type impl struct{}; func (impl) X(){ os.Exit(1) }; func caller(){ var e E = impl{}; e.X() }`, "os.Exit", ""},
		{"audit26-r3-map", "cli/fake.go", `func caller(){ m := map[string]func(){"a":func(){ os.Exit(1) }}; m["a"]() }`, "os.Exit", ""},
		{"audit26-r3-slice", "cli/fake.go", `func caller(){ fs := []func(int){os.Exit}; for _, f := range fs { f(1) } }`, "os.Exit", ""},
		{"audit26-r3-multi-return", "cli/fake.go", `func ex() (func(int), error){ return os.Exit, nil }; func caller(){ f, _ := ex(); f(1) }`, "os.Exit", ""},
		{"audit26-r3-variadic", "cli/fake.go", `func r(fs ...func()){ for _, f := range fs { f() } }; func caller(){ r(func(){ os.Exit(1) }) }`, "os.Exit", ""},
		{"audit26-r3-stdlib-callback", "cli/fake.go", `func caller(){ var once sync.Once; once.Do(func(){ os.Exit(1) }) }`, "os.Exit", ""},
		{"approved-cli", "cli/main.go", `func execRunLaunch() { _ = syscall.Exec` + call + ` }`, "", ""},
		{"approved-ops", "cli/ops/session.go", `func claudeSession() { _ = syscall.Exec` + call + ` }`, "", ""},
		{"approved-rc", "rc/launcher.go", `type launcherSession struct{}; func (*launcherSession) execHost() { _ = syscall.Exec` + call + ` }`, "", ""},
		{"approved-seam", "cli/sessions.go", seam + `; func execInstalled() { _ = execSyscall` + call + ` }`, "", ""},
		{"approved-owner-wrong-function", "cli/main.go", `func other() { _ = syscall.Exec` + call + ` }`, "syscall.Exec", ""},
		{"proc-not-exempt", "util/proc/fake.go", `func other() { _ = syscall.Exec` + call + ` }`, "syscall.Exec", ""},
		{"seam-escape", "cli/sessions.go", seam + `; var alias = execSyscall`, "cli.execSyscall", ""},
		{"seam-wrong-file", "cli/fake.go", seam, "syscall.Exec", ""},
		{"os-exit-escape", "cli/fake.go", `var alias = os.Exit`, "os.Exit", ""},
		{"syscall-exit-escape", "cli/fake.go", `var alias = syscall.Exit`, "syscall.Exit", ""},
		{"log-method-escape", "cli/fake.go", `func other(l *log.Logger) { _ = l.Fatalf }`, "(*log.Logger).Fatalf", ""},
		{"audit27-d3-raw-exit-trap", "cli/fake.go", `func caller() { _, _, _ = syscall.RawSyscall(syscall.SYS_EXIT, 1, 0, 0) }`, "syscall.RawSyscall trap syscall.SYS_EXIT", ""},
		{"audit27-d3-raw-execve-trap", "cli/fake.go", `func caller() { _, _, _ = syscall.Syscall(syscall.SYS_EXECVE, 0, 0, 0) }`, "syscall.Syscall trap syscall.SYS_EXECVE", ""},
		{"audit27-d3-raw-exit-group-trap", "cli/fake.go", `func caller() { _, _, _ = syscall.RawSyscall6(syscall.SYS_EXIT_GROUP, 1, 0, 0, 0, 0, 0) }`, "syscall.RawSyscall6 trap syscall.SYS_EXIT_GROUP", "SYS_EXIT_GROUP"},
		{"audit27-d3-benign-ioctl-trap", "cli/fake.go", `func caller() { _, _, e := syscall.Syscall(syscall.SYS_IOCTL, 0, 0, 0); _ = e }`, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.requiresTrap != "" && !hostTrapAvailable(t, tt.requiresTrap) {
				t.Skipf("syscall.%s is not defined on %s", tt.requiresTrap, runtime.GOOS)
			}
			source := `package cli
import ("log"; "os"; "sync"; "syscall")
var _, _, _, _ = log.Flags, os.Args, sync.Once{}, syscall.EINVAL
` + tt.source
			pkg := hardExitFixturePkg(t, imp, "github.com/akleizor/ccmorph/cli", tt.path, source)
			findings := scanHardExits(pkg.fset, pkg.files, pkg.pkg, pkg.info)
			var got, want []string
			for _, f := range findings {
				_, reason, _ := strings.Cut(f, ": ")
				got = append(got, reason)
			}
			if tt.primitive != "" {
				want = []string{tt.primitive + " outside its approved hard-exit owner or used as a value"}
			}
			if !slices.Equal(got, want) {
				t.Errorf("findings = %v, want %v", findings, want)
			}
		})
	}
}

// Fixture sources compile against the host's syscall package, so a fixture
// for a platform-specific trap runs only where that constant is defined.
func hostTrapAvailable(t *testing.T, name string) bool {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "probe.go", "package probe\nimport \"syscall\"\nvar _ = syscall."+name, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{Importer: sharedFixtureImporter}).Check("example.com/hostprobe", fset, []*ast.File{f}, nil)
	if err != nil {
		return false
	}
	_, ok := syscallTrap(pkg, name)
	return ok
}

func hardExitFixturePkg(t *testing.T, imp types.Importer, pkgPath, filePath, source string) typedBuildPkg {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filePath, source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	files := []*ast.File{f}
	pkg, info := guardTypeCheck(t, fset, types.Config{Importer: imp}, pkgPath, files)
	return typedBuildPkg{fset, files, pkg, info}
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
