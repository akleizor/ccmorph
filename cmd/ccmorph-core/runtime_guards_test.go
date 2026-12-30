package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/util/paths"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		if parent := filepath.Dir(dir); parent == dir {
			t.Fatal("could not locate go.mod above " + dir)
		} else {
			dir = parent
		}
	}
}

func skipGuardDir(path string, d fs.DirEntry) bool {
	return d.IsDir() && path != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata")
}

func isHTTPServerType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	n, ok := types.Unalias(typ).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "net/http" && n.Obj().Name() == "Server"
}

func isNewHTTPServer(call *ast.CallExpr, info *types.Info) bool {
	id, ok := call.Fun.(*ast.Ident)
	if !ok || len(call.Args) != 1 {
		return false
	}
	b, ok := info.Uses[id].(*types.Builtin)
	return ok && b.Name() == "new" && isHTTPServerType(info.TypeOf(call.Args[0]))
}

func litHasPositiveTimeout(lit *ast.CompositeLit, info *types.Info) bool {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "ReadHeaderTimeout" {
			tv, ok := info.Types[kv.Value]
			return !ok || tv.Value == nil || constant.Sign(tv.Value) > 0
		}
	}
	return false
}

func isHTTPServeMember(name string) bool {
	return name == "ListenAndServe" || name == "ListenAndServeTLS" || name == "Serve" || name == "ServeTLS"
}

func scanHTTPServersReadHeaderTimeout(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	var findings []string
	for _, f := range files {
		file := fset.PositionFor(f.Pos(), false).Filename
		allowed := file == "netroute/netroute.go" || file == "acpbridge/serve.go"
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if isHTTPServerType(info.TypeOf(x)) {
					if !allowed {
						findings = append(findings, fmt.Sprintf("%s: construct http.Server via netroute.NewServer", fset.PositionFor(x.Pos(), false)))
					} else if !litHasPositiveTimeout(x, info) {
						findings = append(findings, fmt.Sprintf("%s: http.Server literal must set a positive ReadHeaderTimeout", fset.PositionFor(x.Pos(), false)))
					}
				}
			case *ast.CallExpr:
				if !allowed && isNewHTTPServer(x, info) {
					findings = append(findings, fmt.Sprintf("%s: construct http.Server via netroute.NewServer", fset.PositionFor(x.Pos(), false)))
				}
			case *ast.ValueSpec:
				if !allowed && len(x.Values) == 0 {
					for _, name := range x.Names {
						if obj := info.Defs[name]; obj != nil && isHTTPServerType(obj.Type()) {
							findings = append(findings, fmt.Sprintf("%s: construct http.Server via netroute.NewServer", fset.PositionFor(name.Pos(), false)))
						}
					}
				}
			case *ast.Ident:
				if name := guardMember(x, info, "net/http"); isHTTPServeMember(name) {
					findings = append(findings, fmt.Sprintf("%s: package-level http.%s has no ReadHeaderTimeout; construct via netroute.NewServer", fset.PositionFor(x.Pos(), false), name))
				}
			}
			return true
		})
	}
	return findings
}

func isHTTPServerLitWithTimeout(n ast.Node) bool {
	lit, ok := n.(*ast.CompositeLit)
	if !ok {
		return false
	}
	sel, ok := lit.Type.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Server" {
		return false
	}
	if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "http" {
		return false
	}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "ReadHeaderTimeout" {
				return true
			}
		}
	}
	return false
}

func assertServerLitSetsTimeout(t *testing.T, root, relPath, fnName string) {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, relPath), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && (fnName == "" || fn.Name.Name == fnName) && fn.Body != nil {
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				found = found || isHTTPServerLitWithTimeout(n)
				return !found
			})
		}
	}
	if !found {
		t.Fatalf("%s (%s) does not set ReadHeaderTimeout on an http.Server literal", relPath, fnName)
	}
}

func TestHTTPServersSetReadHeaderTimeout(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanHTTPServersReadHeaderTimeout)
	root := repoRoot(t)
	assertServerLitSetsTimeout(t, root, "netroute/netroute.go", "NewServer")
	assertServerLitSetsTimeout(t, root, "acpbridge/serve.go", "")
	assertGuardFixture(t, "pkg/bad.go", "package pkg\nimport (\"net/http\"; nh \"net/http\")\ntype Alias = http.Server\nfunc bad(h http.Handler) {\n_ = &http.Server{Handler: h}\n_ = nh.Server{Handler: h}\n_ = &Alias{Handler: h}\n_ = new(http.Server)\nvar zero http.Server; _ = zero\n_ = http.ListenAndServe(\":0\", nil)\n_ = http.ListenAndServeTLS(\":0\", \"c\", \"k\", nil)\n_ = http.Serve(nil, nil)\n_ = http.ServeTLS(nil, nil, \"c\", \"k\")\n}", scanHTTPServersReadHeaderTimeout, 5, 6, 7, 8, 9, 10, 11, 12, 13)
	assertGuardFixture(t, "netroute/netroute.go", "package netroute\nimport (\"net/http\"; \"time\")\nfunc ok(d time.Duration) { _ = &http.Server{ReadHeaderTimeout: d}; _ = &http.Server{ReadHeaderTimeout: time.Second} }\nfunc bad() { _ = &http.Server{}; _ = &http.Server{ReadHeaderTimeout: 0}; _ = &http.Server{ReadHeaderTimeout: -time.Second} }", scanHTTPServersReadHeaderTimeout, 4, 4, 4)
	assertGuardFixture(t, "acpbridge/serve.go", "package acpbridge\nimport (\"net/http\"; \"time\")\nfunc ok() { _ = &http.Server{ReadHeaderTimeout: time.Second} }\nfunc bad() { _ = &http.Server{} }", scanHTTPServersReadHeaderTimeout, 4)
}

func isLoggerFatalMethod(m *types.Selection) bool {
	if m == nil || (m.Kind() != types.MethodVal && m.Kind() != types.MethodExpr) {
		return false
	}
	fn := m.Obj().(*types.Func)
	ptr, ok := types.Unalias(fn.Signature().Recv().Type()).(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := types.Unalias(ptr.Elem()).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "log" && n.Obj().Name() == "Logger" && isFatalLogName(fn.Name())
}

func scanLibraryOsExit(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "cmd", func(n ast.Node, _ []ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			return isLoggerFatalMethod(info.Selections[sel])
		}
		id, ok := n.(*ast.Ident)
		return ok && (guardMember(id, info, "os") == "Exit" || guardMember(id, info, "syscall") == "Exit" || isFatalLogName(guardMember(id, info, "log")))
	})
}

func isFatalLogName(name string) bool {
	return name == "Fatal" || name == "Fatalf" || name == "Fatalln"
}

func TestNoLibraryOsExit(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanLibraryOsExit)
}

func TestNoLibraryOsExitFixture(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, src string
		lines     []int
	}{
		{"pkg/os.go", "package pkg\nimport \"os\"\nvar exit = os.Exit\nfunc fail() { os.Exit(1) }", []int{3, 4}},
		{"pkg/os_dot.go", `package pkg; import . "os"; var f = Exit`, []int{1}},
		{"pkg/syscall.go", "package pkg\nimport sys \"syscall\"\nvar exit = sys.Exit\nfunc fail() { sys.Exit(1) }", []int{3, 4}},
		{"pkg/syscall_dot.go", `package pkg; import . "syscall"; var f = Exit`, []int{1}},
		{"pkg/log.go", "package pkg\nimport logger \"log\"\nvar a, b, c = logger.Fatal, logger.Fatalf, logger.Fatalln\nfunc fail() { logger.Fatal(\"stop\") }\nfunc methods(l *logger.Logger) { logger.Default().Fatal(\"x\"); l.Fatalf(\"x\"); _ = l.Fatal }\nvar methodExpr = (*logger.Logger).Fatalln\nfunc ok(l *logger.Logger) { l.Printf(\"x\") }\ntype local struct{}\nfunc (local) Fatal(...any) {}\nvar unrelated = local.Fatal", []int{3, 3, 3, 4, 5, 5, 5, 6}},
		{"pkg/log_dot.go", "package pkg\nimport . \"log\"\nvar fatal = Fatal\nfunc fail() { Fatalf(\"stop\"); Fatalln(\"stop\") }\nfunc ok(Fatal func()) { Fatal() }", []int{3, 4, 4}},
		{"cmd/tool/main.go", `package main; import "os"; func main() { os.Exit(1) }`, nil},
	} {
		assertGuardFixture(t, tc.path, tc.src, scanLibraryOsExit, tc.lines...)
	}
}

func isAllowedBlockingFileOpen(filename, pkgName, fnName string, call *ast.CallExpr, info *types.Info) bool {
	if strings.HasPrefix(filename, "cmd/testdata/") {
		return true
	}
	if call == nil {
		// Function-value references (e.g. `var r = os.ReadFile`) bypass call-site
		// argument checks and are never allowed.
		return false
	}
	if pkgName == "syscall" && fnName == "Open" {
		if len(call.Args) < 2 {
			return false
		}
		if guardMember(guardIdent(call.Args[0]), info, "os") == "DevNull" {
			return true
		}
		var safe bool
		ast.Inspect(call.Args[1], func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && guardMember(id, info, "syscall") == "O_NONBLOCK" {
				safe = true
			}
			return !safe
		})
		return safe
	}
	if pkgName == "io/fs" || pkgName == "io/ioutil" || pkgName == "os.Root" {
		return false
	}
	switch fnName {
	case "ReadFile":
		// procfs pseudo-files are not regular files on Linux/procfs.
		return filename == "util/proc/start_linux.go" || filename == "util/proc_table_other.go"
	case "WriteFile", "Create", "DirFS", "OpenRoot", "OpenInRoot":
		// Every production write/create/fs-root open must go through
		// util/paths.AtomicWrite, OpenRegularFile, OpenRegular, or OpenDir.
		return false
	case "Open":
		// Only os.DevNull is allowed directly; directories use util/paths.OpenDir.
		return len(call.Args) == 1 && guardMember(guardIdent(call.Args[0]), info, "os") == "DevNull"
	case "OpenFile":
		if len(call.Args) < 2 {
			return false
		}
		if guardMember(guardIdent(call.Args[0]), info, "os") == "DevNull" {
			return true
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Value == `"/dev/tty"` {
			return true
		}
		// Require O_NONBLOCK, or BOTH O_CREATE and O_EXCL (atomic exclusive create).
		var hasNonBlock, hasCreate, hasExcl bool
		ast.Inspect(call.Args[1], func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			if guardMember(id, info, "syscall") == "O_NONBLOCK" {
				hasNonBlock = true
			}
			switch guardMember(id, info, "os") {
			case "O_CREATE":
				hasCreate = true
			case "O_EXCL":
				hasExcl = true
			}
			return !(hasNonBlock || (hasCreate && hasExcl))
		})
		return hasNonBlock || (hasCreate && hasExcl)
	}
	return true
}

func blockingOpenTarget(id *ast.Ident, info *types.Info) (pkgName, fnName string) {
	if name := guardMember(id, info, "os"); name == "ReadFile" || name == "Open" || name == "OpenFile" ||
		name == "WriteFile" || name == "Create" || name == "DirFS" || name == "OpenRoot" || name == "OpenInRoot" {
		return "os", name
	}
	if guardMember(id, info, "syscall") == "Open" {
		return "syscall", "Open"
	}
	if guardMember(id, info, "io/fs") == "ReadFile" {
		return "io/fs", "ReadFile"
	}
	if name := guardMember(id, info, "io/ioutil"); name == "ReadFile" || name == "WriteFile" {
		return "io/ioutil", name
	}
	if fn, ok := info.Uses[id].(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == "os" {
		if recv := fn.Signature().Recv(); recv != nil && strings.HasSuffix(recv.Type().String(), "os.Root") {
			switch fn.Name() {
			case "Open", "OpenFile", "ReadFile", "WriteFile", "Create":
				return "os.Root", fn.Name()
			}
		}
	}
	return "", ""
}

func scanBlockingStateFileOpens(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	var findings []string
	for _, f := range files {
		filename := fset.PositionFor(f.Pos(), false).Filename
		// Map each call's callee identifier to its enclosing CallExpr so both direct
		// calls and function-value references (e.g. `readFile = os.ReadFile`) are checked.
		callForIdent := map[*ast.Ident]*ast.CallExpr{}
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id := guardIdent(call.Fun); id != nil {
					callForIdent[id] = call
				}
			}
			return true
		})
		ast.Inspect(f, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			pkgName, fnName := blockingOpenTarget(id, info)
			if pkgName == "" {
				return true
			}
			call := callForIdent[id]
			if !isAllowedBlockingFileOpen(filename, pkgName, fnName, call, info) {
				pos := id.Pos()
				if call != nil {
					pos = call.Pos()
				}
				findings = append(findings, fmt.Sprintf("%s: blocking %s.%s on state file; use util/paths.ReadRegularFile, OpenRegular, OpenRegularFile, OpenDir, or AtomicWrite", fset.PositionFor(pos, false), pkgName, fnName))
			}
			return true
		})
	}
	return findings
}

func TestNoBlockingStateFileOpens(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanBlockingStateFileOpens)
	assertGuardFixture(t, "util/paths/other.go", `package sample
import (
	"io/fs"
	"io/ioutil"
	"os"
	"syscall"
)
var readVal = os.ReadFile
var writeVal = os.WriteFile
var sysOpenVal = syscall.Open
func probe(d, p string) {
	_, _ = readVal(p)
	_ = writeVal(p, nil, 0o600)
	_, _ = sysOpenVal(p, syscall.O_RDONLY, 0)
	_, _ = os.ReadFile(p)
	_, _ = os.Open(p)
	_, _ = os.Open(os.DevNull)
	_, _ = os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600)
	_, _ = os.OpenFile(p, os.O_RDONLY|os.O_EXCL, 0)
	_, _ = os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	_, _ = os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	_, _ = os.OpenFile("/dev/tty", os.O_RDWR, 0)
	_ = os.WriteFile(p, nil, 0o600)
	_, _ = os.Create(p)
	_, _ = syscall.Open(p, syscall.O_CREAT|syscall.O_RDWR, 0o600)
	_, _ = syscall.Open(p, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	_, _ = syscall.Open(os.DevNull, syscall.O_RDONLY, 0)
	_, _ = fs.ReadFile(os.DirFS(d), p)
	r, _ := os.OpenRoot(d)
	_, _ = r.Open(p)
	_, _ = ioutil.ReadFile(p)
}
`, scanBlockingStateFileOpens, 8, 9, 10, 15, 16, 18, 19, 23, 24, 25, 28, 28, 29, 30, 31)
}

func exprHasNonBlockingOrUnlock(expr ast.Expr, info *types.Info) bool {
	var safe bool
	ast.Inspect(expr, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		switch guardMember(id, info, "syscall") {
		case "LOCK_NB", "LOCK_UN":
			safe = true
		}
		return !safe
	})
	return safe
}

func isUnboundedContextExpr(expr ast.Expr, info *types.Info, unboundedVars map[types.Object]bool) bool {
	expr = ast.Unparen(expr)
	if id, ok := expr.(*ast.Ident); ok {
		if id.Name == "nil" {
			return true
		}
		if obj := info.Uses[id]; obj != nil && unboundedVars[obj] {
			return true
		}
	}
	if call, ok := expr.(*ast.CallExpr); ok {
		fn := guardIdent(call.Fun)
		if name := guardMember(fn, info, "context"); name == "Background" || name == "TODO" || name == "WithCancel" {
			return true
		}
		if guardMember(fn, info, "os/signal") == "NotifyContext" {
			return true
		}
	}
	return false
}

func collectUnboundedCtxVars(f *ast.File, info *types.Info) map[types.Object]bool {
	unbounded := map[types.Object]bool{}
	record := func(id *ast.Ident, rhs ast.Expr) {
		if obj := info.ObjectOf(id); obj != nil && isUnboundedContextExpr(rhs, info, unbounded) {
			unbounded[obj] = true
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range node.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && i < len(node.Rhs) {
					record(id, node.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			for i, id := range node.Names {
				if i < len(node.Values) {
					record(id, node.Values[i])
				}
			}
		}
		return true
	})
	return unbounded
}

func scanUnboundedLaunchLocks(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	var findings []string
	const pathsPkg = "github.com/akleizor/ccmorph/util/paths"
	for _, f := range files {
		filename := fset.PositionFor(f.Pos(), false).Filename
		if filename == "util/paths/flock.go" || filename == "util/paths/livelock.go" ||
			filename == "util/paths/usagestore.go" || strings.HasPrefix(filename, "cmd/testdata/") {
			continue
		}
		unboundedVars := collectUnboundedCtxVars(f, info)
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id := guardIdent(call.Fun)
			if guardMember(id, info, "syscall") == "Flock" && len(call.Args) >= 2 {
				if !exprHasNonBlockingOrUnlock(call.Args[1], info) {
					findings = append(findings, fmt.Sprintf("%s: unbounded blocking syscall.Flock; use util/paths.FlockWithin, OpenLockedFileContext with a deadline, LOCK_NB, or LOCK_UN", fset.PositionFor(call.Pos(), false)))
				}
				return true
			}
			switch guardMember(id, info, pathsPkg) {
			case "FlockFile":
				if len(call.Args) >= 2 && !exprHasNonBlockingOrUnlock(call.Args[1], info) {
					findings = append(findings, fmt.Sprintf("%s: unbounded blocking paths.FlockFile; use paths.FlockWithin, LOCK_NB, or LOCK_UN", fset.PositionFor(call.Pos(), false)))
				}
			case "OpenLockedFile":
				if len(call.Args) >= 3 && !exprHasNonBlockingOrUnlock(call.Args[2], info) {
					findings = append(findings, fmt.Sprintf("%s: unbounded blocking paths.OpenLockedFile; use paths.OpenLockedFileContext with a deadline or LOCK_NB", fset.PositionFor(call.Pos(), false)))
				}
			case "OpenLockedFileContext":
				if len(call.Args) >= 4 && isUnboundedContextExpr(call.Args[0], info, unboundedVars) && !exprHasNonBlockingOrUnlock(call.Args[3], info) {
					findings = append(findings, fmt.Sprintf("%s: paths.OpenLockedFileContext with unbounded context; pass a deadline context or LOCK_NB", fset.PositionFor(call.Pos(), false)))
				}
			case "FlockContext":
				if len(call.Args) >= 3 && isUnboundedContextExpr(call.Args[0], info, unboundedVars) && !exprHasNonBlockingOrUnlock(call.Args[2], info) {
					findings = append(findings, fmt.Sprintf("%s: paths.FlockContext with unbounded context; pass a deadline context or LOCK_NB", fset.PositionFor(call.Pos(), false)))
				}
			}
			return true
		})
	}
	return findings
}

func TestNoUnboundedLaunchLocks(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanUnboundedLaunchLocks)
	assertGuardFixture(t, "other/lock.go", `package sample
import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"github.com/akleizor/ccmorph/util/paths"
)
func probe(ctx context.Context, f *os.File, p string) {
	how := syscall.LOCK_EX
	bg := context.Background()
	cctx, cancel := context.WithCancel(bg)
	sctx, stop := signal.NotifyContext(bg, syscall.SIGINT)
	defer cancel()
	defer stop()
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	_ = paths.FlockFile(int(f.Fd()), syscall.LOCK_EX)
	_ = paths.FlockFile(int(f.Fd()), syscall.LOCK_SH)
	_ = paths.FlockFile(int(f.Fd()), how)
	_ = paths.FlockFile(int(f.Fd()), syscall.LOCK_UN)
	_ = paths.FlockFile(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	_, _ = paths.OpenLockedFile(p, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
	_, _ = paths.OpenLockedFile(p, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	_, _ = paths.OpenLockedFileContext(context.Background(), p, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
	_, _ = paths.OpenLockedFileContext(bg, p, os.O_CREATE|os.O_RDWR, how)
	_, _ = paths.OpenLockedFileContext(cctx, p, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
	_, _ = paths.OpenLockedFileContext(sctx, p, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
	_, _ = paths.OpenLockedFileContext(nil, p, os.O_CREATE|os.O_RDWR, how)
	_, _ = paths.OpenLockedFileContext(ctx, p, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
}
`, scanUnboundedLaunchLocks, 16, 18, 19, 20, 23, 25, 26, 27, 28, 29)

	// Poka-yoke runtime guarantee: even when a caller passes a deadline-free
	// context (including signal.NotifyContext or WithCancel), paths' lock
	// helpers enforce LockWait so an unbounded wait cannot be written.
	lockPath := filepath.Join(t.TempDir(), "held.lock")
	holder, err := paths.OpenLockedFile(lockPath, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { holder.Close() })
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT)
	t.Cleanup(stop)
	_, err = paths.OpenLockedFileContext(sigCtx, lockPath, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), lockPath) {
		t.Fatalf("OpenLockedFileContext(signal.NotifyContext) = %v, want DeadlineExceeded naming %s", err, lockPath)
	}
}
