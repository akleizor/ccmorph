package main

import (
	"fmt"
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
			return name == "Getpid" || name == "Getppid"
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
	case "Kill", "Setpgid", "Syscall", "RawSyscall", "Syscall6", "RawSyscall6":
		return name
	}
	return ""
}

// Audit the primitives independently of how a Cmd is stored or cancelled.
// Require direct calls so a function value cannot hide its arguments.
func scanBoundedCmd(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	values := collectGuardValues(files, pkg, info)
	killTrap, hasKillTrap := syscallTrap(pkg, "SYS_KILL")
	isFalse := func(e ast.Expr) bool {
		return values.matches(e, true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
			v := info.Types[e].Value
			return e == nil || (v != nil && v.Kind() == constant.Bool && !constant.BoolVal(v))
		})
	}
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
		setup := func(pos token.Pos) {
			if !allowed(groupSetup) {
				report(pos)
			}
		}
		switch n := n.(type) {
		case *ast.CompositeLit:
			visitStructLiteral(n, info, func(field *types.Var, rhs ast.Expr) {
				if sysProcSetpgid(field) && !isFalse(rhs) {
					setup(rhs.Pos())
				}
			})
		case *ast.AssignStmt:
			if n.Tok != token.ASSIGN {
				return
			}
			for i, lhs := range n.Lhs {
				if sysProcSetpgid(guardVar(lhs, info)) && (len(n.Lhs) != len(n.Rhs) || !isFalse(n.Rhs[i])) {
					setup(lhs.Pos())
				}
			}
		case *ast.UnaryExpr:
			if n.Op == token.AND && sysProcSetpgid(guardVar(n.X, info)) {
				setup(n.Pos())
			}
		case *ast.Ident:
			if name := groupPrimitive(n, info); name != "" && !directCallOperand(n, stack) {
				report(n.Pos())
			}
		case *ast.CallExpr:
			name := groupPrimitive(guardIdent(n.Fun), info)
			switch name {
			case "Kill", "FindProcess":
				if (name != "Kill" || !allowed(groupSignal)) &&
					!positiveProcessPID(n.Args[0], info, values, locals, enclosingProcessFunc(stack)) &&
					!validatedProcessTarget(processGuardOwner(path, stack, info), name, n, info) {
					report(n.Pos())
				}
			case "Setpgid":
				setup(n.Pos())
			case "Syscall", "RawSyscall", "Syscall6", "RawSyscall6":
				trap := info.Types[n.Args[0]].Value
				if trap == nil {
					report(n.Pos())
				} else if v, ok := constant.Int64Val(trap); hasKillTrap && ok && v == killTrap {
					report(n.Pos())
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
	values guardValues
	calls  map[ast.Node][]commandGuardCall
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

// Directly invoked closures (including deferred calls) share their caller's
// cleanup scope. Merely declaring a closure does not perform cleanup.
func commandGuardOwner(stack []ast.Node) ast.Node {
	for len(stack) != 0 {
		i := len(stack) - 1
		n := stack[i]
		stack = stack[:i]
		switch n.(type) {
		case *ast.FuncDecl:
			return n
		case *ast.FuncLit:
			if !directCallOperand(n, stack) {
				return n
			}
		}
	}
	return nil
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

func (s *commandGuardScope) drains(owner ast.Node, after token.Pos, target ast.Expr, param *types.Var, decls map[types.Object]commandGuardCall, seen map[*types.Var]bool) bool {
	for _, site := range s.calls[owner] {
		call := site.call
		if call.Pos() < after && call.End() < after {
			continue
		}
		switch guardMember(guardIdent(call.Fun), s.info, guardProcPath) {
		case "DrainGroup", "StopGroup":
			if s.values.matches(call.Args[0], true, func(e ast.Expr, _ func(ast.Expr) bool) bool {
				if e == nil {
					return false
				}
				pid, ok := processPIDSelector(e, s.info)
				if !ok {
					return false
				}
				process, ok := ast.Unparen(pid.X).(*ast.SelectorExpr)
				return ok && process.Sel.Name == "Process" && s.matchesCommand(process.X, target, param)
			}) {
				return true
			}
		}
		helper := decls[site.callee]
		if helper.scope == nil || helper.scope.pkg != s.pkg {
			continue
		}
		for i, arg := range call.Args {
			p := commandGuardParam(site, i)
			if p == nil || seen[p] || !guardPointerTo(p.Type(), "os/exec", "Cmd") || !s.matchesCommand(arg, target, param) {
				continue
			}
			seen[p] = true
			found := helper.scope.drains(helper.owner, token.NoPos, nil, p, decls, seen)
			delete(seen, p)
			if found {
				return true
			}
		}
	}
	return false
}

func commandGuardParam(site commandGuardCall, i int) *types.Var {
	fn, ok := site.callee.(*types.Func)
	if !ok {
		return nil
	}
	if sel, ok := ast.Unparen(site.call.Fun).(*ast.SelectorExpr); ok {
		if selection := site.scope.info.Selections[sel]; selection != nil && selection.Kind() == types.MethodExpr {
			i--
		}
	}
	params := fn.Signature().Params()
	if i < 0 || i >= params.Len() {
		return nil
	}
	return params.At(i).Origin()
}

const authCommandPath = "github.com/akleizor/ccmorph/cli/gatewayd"

func scanIsolatedCommands(pkgs []typedBuildPkg) []string {
	const (
		isolated    = 1 << iota
		authBuilder // ClaudeAuthCmd("login") does not isolate the foreground TTY.
	)
	builders := map[types.Object]int{}
	decls := map[types.Object]commandGuardCall{}
	var calls []commandGuardCall
	type builderRef struct {
		id   *ast.Ident
		obj  types.Object
		fset *token.FileSet
	}
	var refs []builderRef
	var findings []string
	for _, pkg := range pkgs {
		s := &commandGuardScope{pkg, collectGuardValues(pkg.files, pkg.pkg, pkg.info), map[ast.Node][]commandGuardCall{}}
		processGuardFiles(pkg.fset, pkg.files, func(_ string, n ast.Node, stack []ast.Node) {
			switch n := n.(type) {
			case *ast.FuncDecl:
				decls[pkg.info.Defs[n.Name]] = commandGuardCall{owner: n, scope: s}
			case *ast.CallExpr:
				owner := commandGuardOwner(stack)
				c := commandGuardCall{n, owner, typedCallObject(n.Fun, pkg.info), s}
				calls = append(calls, c)
				s.calls[owner] = append(s.calls[owner], c)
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
		})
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
		if primitive == "" && kind == 0 || builderOwner(site) != nil || login(site, kind) {
			continue
		}
		if s.drains(site.owner, call.Pos(), call, nil, decls, map[*types.Var]bool{}) {
			continue
		}
		if (primitive == "IsolateCmd" || primitive == "IsolateGracefulCmd") &&
			s.drains(site.owner, call.Pos(), call.Args[0], nil, decls, map[*types.Var]bool{}) {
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
`
	assertGuardFixture(t, "pkg/bounded.go", fixture, scanBoundedCmd, 3, 4, 5, 8, 11, 15, 18, 20, 21, 22, 23, 25, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36)
	assertGuardFixture(t, "util/proc/bounded.go", fixture, scanBoundedCmd)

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
 own := os.Getpid()
 _ = syscall.Kill(own, syscall.SIGTERM)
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
import ("context"; "os/exec"; p "`+guardProcPath+`")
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
import ("context"; "os/exec"; p "`+guardProcPath+`"; g "`+authCommandPath+`")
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
`)}
	callerPkg, callerInfo := guardTypeCheck(t, fset, types.Config{Importer: imp}, "example.com/fixture", caller)
	got := scanIsolatedCommands([]typedBuildPkg{{fset, gateway, gatewayPkg, gatewayInfo}, {fset, caller, callerPkg, callerInfo}})
	for i, finding := range got {
		pos, _, _ := strings.Cut(finding, ": ")
		got[i] = pos[:strings.LastIndexByte(pos, ':')]
	}
	want := []string{"cli/gatewayd/fake.go:8", "cli/fake.go:3", "cli/fake.go:11", "cli/fake.go:21", "cli/fake.go:25"}
	if !slices.Equal(got, want) {
		t.Fatalf("fixture findings = %v, want %v", got, want)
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
