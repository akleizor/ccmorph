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
	"slices"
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

func isNamedType(typ types.Type, pkg, name string) bool {
	if typ == nil {
		return false
	}
	n, ok := types.Unalias(typ).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg && n.Obj().Name() == name
}

func exprHasMember(expr ast.Expr, info *types.Info, pkg string, names ...string) bool {
	for n := range ast.Preorder(expr) {
		if id, ok := n.(*ast.Ident); ok && slices.Contains(names, guardMember(id, info, pkg)) {
			return true
		}
	}
	return false
}

func litField(lit *ast.CompositeLit, name string) ast.Expr {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == name {
				return kv.Value
			}
		}
	}
	return nil
}

func scanHTTPServersReadHeaderTimeout(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	var findings []string
	add := func(pos token.Pos, msg string) {
		findings = append(findings, fmt.Sprintf("%s: %s", fset.PositionFor(pos, false), msg))
	}
	for _, f := range files {
		file := fset.PositionFor(f.Pos(), false).Filename
		allowed := file == "netroute/netroute.go" || file == "acpbridge/serve.go"
		for n := range ast.Preorder(f) {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if isNamedType(info.TypeOf(x), "net/http", "Server") {
					if !allowed {
						add(x.Pos(), "construct http.Server via netroute.NewServer")
					} else if v := litField(x, "ReadHeaderTimeout"); v == nil || (info.Types[v].Value != nil && constant.Sign(info.Types[v].Value) <= 0) {
						add(x.Pos(), "http.Server literal must set a positive ReadHeaderTimeout")
					}
				}
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); !allowed && ok && len(x.Args) == 1 {
					if b, ok := info.Uses[id].(*types.Builtin); ok && b.Name() == "new" && isNamedType(info.TypeOf(x.Args[0]), "net/http", "Server") {
						add(x.Pos(), "construct http.Server via netroute.NewServer")
					}
				}
			case *ast.ValueSpec:
				for _, name := range x.Names {
					if !allowed && len(x.Values) == 0 && info.Defs[name] != nil && isNamedType(info.Defs[name].Type(), "net/http", "Server") {
						add(name.Pos(), "construct http.Server via netroute.NewServer")
					}
				}
			case *ast.Ident:
				if name := guardMember(x, info, "net/http"); slices.Contains([]string{"ListenAndServe", "ListenAndServeTLS", "Serve", "ServeTLS"}, name) {
					add(x.Pos(), fmt.Sprintf("package-level http.%s has no ReadHeaderTimeout; construct via netroute.NewServer", name))
				}
			}
		}
	}
	return findings
}

func assertServerLitSetsTimeout(t *testing.T, root, relPath, fnName string) {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, relPath), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && (fnName == "" || fn.Name.Name == fnName) && fn.Body != nil {
			for n := range ast.Preorder(fn.Body) {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || litField(lit, "ReadHeaderTimeout") == nil {
					continue
				}
				if sel, ok := lit.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Server" {
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == "http" {
						return
					}
				}
			}
		}
	}
	t.Fatalf("%s (%s) does not set ReadHeaderTimeout on an http.Server literal", relPath, fnName)
}

func TestHTTPServersSetReadHeaderTimeout(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanHTTPServersReadHeaderTimeout)
	root := repoRoot(t)
	assertServerLitSetsTimeout(t, root, "netroute/netroute.go", "NewServer")
	assertServerLitSetsTimeout(t, root, "acpbridge/serve.go", "")
}

func TestNoLibraryOsExit(t *testing.T) {
	t.Parallel()
	checkOwner(t, "cmd", func(p typedBuildPkg, n ast.Node, _ []ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return false
		}
		return isExitPrimitive(p.info.Uses[id])
	})
}

var blockingOpenFuncs = map[string][]string{"os": {"ReadFile", "Open", "OpenFile", "WriteFile", "Create", "DirFS", "OpenRoot", "OpenInRoot"}, "syscall": {"Open"}, "io/fs": {"ReadFile"}, "io/ioutil": {"ReadFile", "WriteFile"}}

func blockingOpenTarget(id *ast.Ident, info *types.Info) (string, string) {
	for pkg, names := range blockingOpenFuncs {
		if n := guardMember(id, info, pkg); slices.Contains(names, n) {
			return pkg, n
		}
	}
	if fn, ok := info.Uses[id].(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == "os" && fn.Signature().Recv() != nil && strings.HasSuffix(fn.Signature().Recv().Type().String(), "os.Root") && slices.Contains([]string{"Open", "OpenFile", "ReadFile", "WriteFile", "Create"}, fn.Name()) {
		return "os.Root", fn.Name()
	}
	return "", ""
}

func isAllowedBlockingFileOpen(file, pkg, fn string, call *ast.CallExpr, info *types.Info) bool {
	if strings.HasPrefix(file, "cmd/testdata/") {
		return true
	}
	if call == nil || pkg == "io/fs" || pkg == "io/ioutil" || pkg == "os.Root" {
		return false
	}
	if pkg == "syscall" && fn == "Open" {
		return len(call.Args) >= 2 && (guardMember(guardIdent(call.Args[0]), info, "os") == "DevNull" || exprHasMember(call.Args[1], info, "syscall", "O_NONBLOCK"))
	}
	if fn == "ReadFile" {
		return file == "util/proc/start_linux.go" || file == "util/proc_table_other.go"
	}
	if fn == "Open" {
		return len(call.Args) == 1 && guardMember(guardIdent(call.Args[0]), info, "os") == "DevNull"
	}
	if fn == "OpenFile" && len(call.Args) >= 2 {
		lit, ok := call.Args[0].(*ast.BasicLit)
		return guardMember(guardIdent(call.Args[0]), info, "os") == "DevNull" || (ok && lit.Value == `"/dev/tty"`) || exprHasMember(call.Args[1], info, "syscall", "O_NONBLOCK") || (exprHasMember(call.Args[1], info, "os", "O_CREATE") && exprHasMember(call.Args[1], info, "os", "O_EXCL"))
	}
	return false
}

func scanBlockingStateFileOpens(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	var findings []string
	for _, f := range files {
		file, calls := fset.PositionFor(f.Pos(), false).Filename, map[*ast.Ident]*ast.CallExpr{}
		for n := range ast.Preorder(f) {
			if call, ok := n.(*ast.CallExpr); ok && guardIdent(call.Fun) != nil {
				calls[guardIdent(call.Fun)] = call
			}
		}
		for n := range ast.Preorder(f) {
			id, ok := n.(*ast.Ident)
			if !ok {
				continue
			}
			pkg, fn := blockingOpenTarget(id, info)
			call, pos := calls[id], id.Pos()
			if call != nil {
				pos = call.Pos()
			}
			if pkg != "" && !isAllowedBlockingFileOpen(file, pkg, fn, call, info) {
				findings = append(findings, fmt.Sprintf("%s: blocking %s.%s on state file; use util/paths.ReadRegularFile, OpenRegular, OpenRegularFile, OpenDir, or AtomicWrite", fset.PositionFor(pos, false), pkg, fn))
			}
		}
	}
	return findings
}

func TestNoBlockingStateFileOpens(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanBlockingStateFileOpens)
}

func isUnboundedCtx(expr ast.Expr, info *types.Info, unbounded map[types.Object]bool) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return e.Name == "nil" || (info.Uses[e] != nil && unbounded[info.Uses[e]])
	case *ast.CallExpr:
		n := guardMember(guardIdent(e.Fun), info, "context")
		return n == "Background" || n == "TODO" || n == "WithCancel" || guardMember(guardIdent(e.Fun), info, "os/signal") == "NotifyContext"
	}
	return false
}

func scanUnboundedLaunchLocks(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	type rule struct {
		pkg, name, msg  string
		args, flag, ctx int
	}
	const p = "github.com/akleizor/ccmorph/util/paths"
	rules := []rule{{"syscall", "Flock", "unbounded blocking syscall.Flock", 2, 1, -1}, {p, "FlockFile", "unbounded blocking paths.FlockFile", 2, 1, -1}, {p, "OpenLockedFile", "unbounded blocking paths.OpenLockedFile", 3, 2, -1}, {p, "OpenLockedFileContext", "paths.OpenLockedFileContext with unbounded context", 4, 3, 0}, {p, "FlockContext", "paths.FlockContext with unbounded context", 3, 2, 0}}
	var findings []string
	for _, f := range files {
		file := fset.PositionFor(f.Pos(), false).Filename
		if slices.Contains([]string{"util/paths/flock.go", "util/paths/livelock.go", "util/paths/usagestore.go"}, file) || strings.HasPrefix(file, "cmd/testdata/") {
			continue
		}
		unbounded := map[types.Object]bool{}
		rec := func(id *ast.Ident, rhs ast.Expr) {
			if obj := info.ObjectOf(id); obj != nil && isUnboundedCtx(rhs, info, unbounded) {
				unbounded[obj] = true
			}
		}
		for n := range ast.Preorder(f) {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && i < len(x.Rhs) {
						rec(id, x.Rhs[i])
					}
				}
			case *ast.ValueSpec:
				for i, id := range x.Names {
					if i < len(x.Values) {
						rec(id, x.Values[i])
					}
				}
			case *ast.CallExpr:
				for _, r := range rules {
					if guardMember(guardIdent(x.Fun), info, r.pkg) == r.name && len(x.Args) >= r.args && !exprHasMember(x.Args[r.flag], info, "syscall", "LOCK_NB", "LOCK_UN") && (r.ctx < 0 || isUnboundedCtx(x.Args[r.ctx], info, unbounded)) {
						findings = append(findings, fmt.Sprintf("%s: %s; pass a deadline context or LOCK_NB/LOCK_UN", fset.PositionFor(x.Pos(), false), r.msg))
					}
				}
			}
		}
	}
	return findings
}

func TestNoUnboundedLaunchLocks(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanUnboundedLaunchLocks)
	lockPath := filepath.Join(t.TempDir(), "held.lock")
	holder, err := paths.OpenLockedFile(lockPath, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { holder.Close() })
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT)
	t.Cleanup(stop)
	if _, err = paths.OpenLockedFileContext(sigCtx, lockPath, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), lockPath) {
		t.Fatalf("OpenLockedFileContext(signal.NotifyContext) = %v, want DeadlineExceeded naming %s", err, lockPath)
	}
}
