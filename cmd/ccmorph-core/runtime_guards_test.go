package main

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
