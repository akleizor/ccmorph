package main

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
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
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate go.mod above " + dir)
		}
		dir = parent
	}
}

func skipGuardDir(path string, d fs.DirEntry) bool {
	if !d.IsDir() || path == "." {
		return false
	}
	name := d.Name()
	return strings.HasPrefix(name, ".") || name == "testdata"
}

type httpTimeoutEvent struct {
	recv     httpFlowNode
	pos      token.Pos
	scopes   []ast.Node
	positive bool
}

func isNonPositiveTimeoutConst(expr ast.Expr, info *types.Info) bool {
	tv, ok := info.Types[expr]
	return ok && tv.Value != nil && constant.Sign(tv.Value) <= 0
}

func isHTTPServerValue(typ types.Type) bool {
	named, ok := types.Unalias(typ).(*types.Named)
	return typ != nil && ok && named.Obj().Name() == "Server" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "net/http"
}

func isHTTPServerTimeoutField(sel *ast.SelectorExpr, info *types.Info) bool {
	selection := info.Selections[sel]
	if selection == nil || selection.Kind() != types.FieldVal || sel.Sel.Name != "ReadHeaderTimeout" {
		return false
	}
	if isHTTPServer(selection.Recv()) {
		return true
	}
	v, ok := selection.Obj().(*types.Var)
	return ok && v.Pkg() != nil && v.Pkg().Path() == "net/http"
}

func isAddrOf(expr ast.Expr) bool {
	u, ok := ast.Unparen(expr).(*ast.UnaryExpr)
	return ok && u.Op == token.AND
}

func scopeEncloses(outer, inner []ast.Node) bool {
	if len(outer) == 0 || len(outer) > len(inner) {
		return false
	}
	for i, n := range outer {
		if inner[i] != n {
			return false
		}
	}
	return true
}

func (g *httpServerFlow) checkCompositeLitTimeout(lit *ast.CompositeLit) {
	hasTimeout := false
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "ReadHeaderTimeout" {
			continue
		}
		hasTimeout = true
		if isNonPositiveTimeoutConst(kv.Value, g.info) {
			g.timeoutFindings = append(g.timeoutFindings, fmt.Sprintf("%s: http.Server ReadHeaderTimeout must be positive", g.fset.PositionFor(kv.Value.Pos(), false)))
		}
	}
	if !hasTimeout {
		g.timeoutFindings = append(g.timeoutFindings, fmt.Sprintf("%s: http.Server literal lacks ReadHeaderTimeout; set a positive ReadHeaderTimeout", g.fset.PositionFor(lit.Pos(), false)))
	}
}

func (g *httpServerFlow) recordTimeoutAssign(lhs, rhs ast.Expr, tok token.Token, stmtPos token.Pos, scopes []ast.Node) bool {
	sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
	if !ok || !isHTTPServerTimeoutField(sel, g.info) {
		return false
	}
	nonPos := isNonPositiveTimeoutConst(rhs, g.info)
	if tok == token.ASSIGN || tok == token.ADD_ASSIGN || (tok == token.MUL_ASSIGN && nonPos) {
		if nonPos {
			g.timeoutFindings = append(g.timeoutFindings, fmt.Sprintf("%s: http.Server ReadHeaderTimeout must be positive", g.fset.PositionFor(rhs.Pos(), false)))
		}
		g.timeoutEvents = append(g.timeoutEvents, httpTimeoutEvent{
			recv: g.nodeOf(sel.X), pos: stmtPos, scopes: slices.Clone(scopes), positive: !nonPos && tok != token.MUL_ASSIGN,
		})
	}
	return true
}

func (g *httpServerFlow) ptrAliasReach(start httpFlowNode) map[httpFlowNode]bool {
	seen := map[httpFlowNode]bool{}
	if !start.valid() {
		return seen
	}
	queue := []httpFlowNode{start}
	seen[start] = true
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range g.ptrAliases[cur] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return seen
}

func (g *httpServerFlow) latestPositiveTimeout(nodes map[httpFlowNode]bool, scopes []ast.Node, deadline token.Pos) bool {
	var bestPos token.Pos
	found, positive := false, false
	for _, ev := range g.timeoutEvents {
		if !nodes[ev.recv] || ev.pos >= deadline || !scopeEncloses(ev.scopes, scopes) {
			continue
		}
		if !found || ev.pos > bestPos {
			found, bestPos, positive = true, ev.pos, ev.positive
		}
	}
	return found && positive
}

func (g *httpServerFlow) zeroReachable(start httpFlowNode) map[httpFlowNode]bool {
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
			if seen[edge.dst] || g.latestPositiveTimeout(g.ptrAliasReach(cur), edge.scopes, edge.pos) {
				continue
			}
			seen[edge.dst] = true
			queue = append(queue, edge.dst)
		}
	}
	return seen
}

// scanHTTPServersReadHeaderTimeout rejects package-level net/http serving
// functions, http.Server literals missing ReadHeaderTimeout, explicit <= 0
// ReadHeaderTimeout constants, and zero-value declarations, struct fields, or
// new(http.Server) allocations served via Serve, ServeTLS, ListenAndServe, or
// ListenAndServeTLS without a positive ReadHeaderTimeout assignment beforehand.
// This is a source-order check, not a control-flow proof.
func scanHTTPServersReadHeaderTimeout(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	g := buildHTTPServerFlow(fset, files, pkg, info)
	var findings []string
	for _, use := range g.pkgUses {
		findings = append(findings, fmt.Sprintf("%s: package-level http.%s has no ReadHeaderTimeout; construct an http.Server with a positive ReadHeaderTimeout", fset.PositionFor(use.pos, false), use.name))
	}
	findings = append(findings, g.timeoutFindings...)

	flaggedSites := map[token.Pos]bool{}
	flagUnset := func(site httpServerOrigin) {
		if flaggedSites[site.pos] || g.latestPositiveTimeout(g.ptrAliasReach(site.node), site.scopes, site.pos) {
			return
		}
		flaggedSites[site.pos] = true
		findings = append(findings, fmt.Sprintf("%s: http.Server served without a positive ReadHeaderTimeout", fset.PositionFor(site.pos, false)))
	}
	for _, origin := range g.zeroOrigins {
		reach := g.zeroReachable(origin.node)
		for _, site := range g.serveSites {
			if reach[site.node] {
				flagUnset(site)
			}
		}
	}
	for _, site := range g.fieldServeSites {
		if !g.initializedFields[site.node.obj] {
			flagUnset(site)
		}
	}
	return findings
}

func scanLibraryOsExit(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "cmd", func(n ast.Node, _ []ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			method := info.Selections[sel]
			if method == nil || (method.Kind() != types.MethodVal && method.Kind() != types.MethodExpr) {
				return false
			}
			fn := method.Obj().(*types.Func)
			ptr, ok := types.Unalias(fn.Signature().Recv().Type()).(*types.Pointer)
			if !ok {
				return false
			}
			named, ok := types.Unalias(ptr.Elem()).(*types.Named)
			if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "log" || named.Obj().Name() != "Logger" {
				return false
			}
			return isFatalLogName(fn.Name())
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return false
		}
		if guardMember(id, info, "os") == "Exit" || guardMember(id, info, "syscall") == "Exit" {
			return true
		}
		return isFatalLogName(guardMember(id, info, "log"))
	})
}

func isFatalLogName(name string) bool {
	return name == "Fatal" || name == "Fatalf" || name == "Fatalln"
}

func TestHTTPServersSetReadHeaderTimeout(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanHTTPServersReadHeaderTimeout)

	imp := importer.ForCompiler(token.NewFileSet(), "source", nil)
	for _, tc := range []struct {
		name, src string
		want      []string
	}{
		{
			name: "composite literals missing ReadHeaderTimeout including alias and dot import",
			src: `package pkg
import (
	"net/http"
	nh "net/http"
)
type Alias = http.Server
func bad(h http.Handler) {
	_ = &http.Server{Handler: h}
	_ = nh.Server{Handler: h}
	_ = &Alias{Handler: h}
}
`,
			want: []string{
				"pkg/case.go:8:7: http.Server literal lacks ReadHeaderTimeout; set a positive ReadHeaderTimeout",
				"pkg/case.go:9:6: http.Server literal lacks ReadHeaderTimeout; set a positive ReadHeaderTimeout",
				"pkg/case.go:10:7: http.Server literal lacks ReadHeaderTimeout; set a positive ReadHeaderTimeout",
			},
		},
		{
			name: "explicit zero and negative constants in literals and assignments rejected",
			src: `package pkg
import (
	"net/http"
	"time"
)
const zero = 0
const neg = -5 * time.Second
func bad() {
	_ = &http.Server{ReadHeaderTimeout: 0}
	_ = &http.Server{ReadHeaderTimeout: -time.Second}
	_ = &http.Server{ReadHeaderTimeout: 0 * time.Second}
	_ = &http.Server{ReadHeaderTimeout: time.Duration(0)}
	_ = &http.Server{ReadHeaderTimeout: zero}
	_ = &http.Server{ReadHeaderTimeout: neg}
	s := &http.Server{ReadHeaderTimeout: time.Second}
	s.ReadHeaderTimeout = 0
	s.ReadHeaderTimeout = neg
	s.ReadHeaderTimeout += 0
	s.ReadHeaderTimeout *= 0
}
`,
			want: []string{
				"pkg/case.go:9:38: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:10:38: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:11:38: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:12:38: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:13:38: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:14:38: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:16:24: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:17:24: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:18:25: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:19:25: http.Server ReadHeaderTimeout must be positive",
			},
		},
		{
			name: "zero-value var and new without positive setting before serve or TLS serve rejected",
			src: `package pkg
import (
	"net/http"
	"time"
)
var pkgSrv http.Server
func badVar() {
	var s http.Server
	_ = s.Serve(nil)
}
func badTLS() {
	var s http.Server
	_ = s.ListenAndServeTLS("", "")
}
func badNew() {
	s := new(http.Server)
	_ = s.ServeTLS(nil, "", "")
}
func badAfter() {
	var s http.Server
	_ = s.ListenAndServe()
	s.ReadHeaderTimeout = time.Second
}
func badReset() {
	s := new(http.Server)
	s.ReadHeaderTimeout = time.Second
	s.ReadHeaderTimeout = 0
	_ = s.Serve(nil)
}
func badPkg() { _ = pkgSrv.Serve(nil) }
func badMethodExpr() {
	var s http.Server
	_ = (*http.Server).ServeTLS(&s, nil, "", "")
}
func badClosureAfter() {
	var s http.Server
	go func() { _ = s.Serve(nil) }()
	s.ReadHeaderTimeout = time.Second
}
func badSiblingClosure() {
	var s http.Server
	configure := func() { s.ReadHeaderTimeout = time.Second }
	_ = configure
	_ = s.Serve(nil)
}
`,
			want: []string{
				"pkg/case.go:27:24: http.Server ReadHeaderTimeout must be positive",
				"pkg/case.go:30:21: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:9:6: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:13:6: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:17:6: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:21:6: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:28:6: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:33:6: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:37:18: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:44:6: http.Server served without a positive ReadHeaderTimeout",
			},
		},
		{
			name: "zero-value value copy and cross-function flow rejected",
			src: `package pkg
import (
	"net/http"
	"time"
)
func serve(srv *http.Server) error     { return srv.Serve(nil) }
func serveLate(srv *http.Server) error { return srv.Serve(nil) }
func badCopy() {
	var s http.Server
	s2 := s
	s2.ReadHeaderTimeout = time.Second
	_ = s.Serve(nil)
}
func badCrossFn() error {
	s := new(http.Server)
	return serve(s)
}
func badCrossFnLate() error {
	s := new(http.Server)
	err := serveLate(s)
	s.ReadHeaderTimeout = time.Second
	return err
}
type holder struct{ srv http.Server }
func (h *holder) badField() error { return h.srv.ServeTLS(nil, "", "") }
`,
			want: []string{
				"pkg/case.go:12:6: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:6:49: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:7:49: http.Server served without a positive ReadHeaderTimeout",
				"pkg/case.go:25:44: http.Server served without a positive ReadHeaderTimeout",
			},
		},
		{
			name: "package-level HTTP and TLS serve functions rejected",
			src: `package pkg
import "net/http"
func bad() {
	_ = http.ListenAndServe(":0", nil)
	_ = http.ListenAndServeTLS(":0", "c", "k", nil)
	_ = http.Serve(nil, nil)
	_ = http.ServeTLS(nil, nil, "c", "k")
}
`,
			want: []string{
				"pkg/case.go:4:6: package-level http.ListenAndServe has no ReadHeaderTimeout; construct an http.Server with a positive ReadHeaderTimeout",
				"pkg/case.go:5:6: package-level http.ListenAndServeTLS has no ReadHeaderTimeout; construct an http.Server with a positive ReadHeaderTimeout",
				"pkg/case.go:6:6: package-level http.Serve has no ReadHeaderTimeout; construct an http.Server with a positive ReadHeaderTimeout",
				"pkg/case.go:7:6: package-level http.ServeTLS has no ReadHeaderTimeout; construct an http.Server with a positive ReadHeaderTimeout",
			},
		},
		{
			name: "positive settings before serve dynamic timeout param and non-HTTP Server pass",
			src: `package pkg
import (
	"net/http"
	"time"
)
type Server struct{ Handler http.Handler }
func dynamic(d time.Duration) time.Duration { return d }
func serveParam(srv *http.Server) error { return srv.ServeTLS(nil, "", "") }
func ok(h http.Handler, d time.Duration) (*http.Server, *Server) {
	var s1 http.Server
	s1.ReadHeaderTimeout = 10 * time.Second
	_ = s1.Serve(nil)

	s2 := new(http.Server)
	s2.ReadHeaderTimeout = dynamic(d)
	_ = s2.ListenAndServeTLS("", "")

	var s3 http.Server
	p := &s3
	p.ReadHeaderTimeout = time.Second
	_ = s3.Serve(nil)

	var s4 http.Server
	s4.ReadHeaderTimeout = time.Second
	go func() { _ = s4.Serve(nil) }()

	s5 := new(http.Server)
	s5.ReadHeaderTimeout = time.Second
	_ = serveParam(s5)

	type holder struct{ srv http.Server }
	hld := holder{srv: http.Server{ReadHeaderTimeout: time.Second}}
	_ = hld.srv.Serve(nil)

	var hld2 holder
	hld2.srv.ReadHeaderTimeout = time.Second
	_ = hld2.srv.Serve(nil)

	return &http.Server{Handler: h, ReadHeaderTimeout: dynamic(d)}, &Server{Handler: h}
}
`,
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := fstest.MapFS{
				"pkg/case.go":     {Data: []byte(tc.src)},
				"pkg/bad_test.go": {Data: []byte(`package pkg; import "net/http"; var _ = http.Server{}`)},
			}
			if got := typedGuardFixture(t, tree, imp, scanHTTPServersReadHeaderTimeout); !slices.Equal(got, tc.want) {
				t.Fatalf("findings = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNoLibraryOsExit(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanLibraryOsExit)
}

func TestNoLibraryOsExitFixture(t *testing.T) {
	t.Parallel()
	assertGuardFixture(t, "pkg/os.go", `package pkg
import "os"
var exit = os.Exit
func fail() { os.Exit(1) }
`, scanLibraryOsExit, 3, 4)
	assertGuardFixture(t, "pkg/os_dot.go", `package pkg; import . "os"; var f = Exit`, scanLibraryOsExit, 1)
	assertGuardFixture(t, "pkg/syscall.go", `package pkg
import sys "syscall"
var exit = sys.Exit
func fail() { sys.Exit(1) }
`, scanLibraryOsExit, 3, 4)
	assertGuardFixture(t, "pkg/syscall_dot.go", `package pkg; import . "syscall"; var f = Exit`, scanLibraryOsExit, 1)
	assertGuardFixture(t, "pkg/log.go", `package pkg
import logger "log"
var fatal = logger.Fatal
var fatalf = logger.Fatalf
var fatalln = logger.Fatalln
func fail() { logger.Fatal("stop") }
func methods(l *logger.Logger) {
 logger.Default().Fatal("x")
 l.Fatalf("x")
 f := l.Fatal
 _ = f
}
var methodExpr = (*logger.Logger).Fatalln
func ok(l *logger.Logger) { l.Printf("x") }
type local struct{}
func (local) Fatal(...any) {}
var unrelated = local.Fatal
`, scanLibraryOsExit, 3, 4, 5, 6, 8, 9, 10, 13)
	assertGuardFixture(t, "pkg/log_dot.go", `package pkg
import . "log"
var fatal = Fatal
func fail() { Fatalf("stop"); Fatalln("stop") }
func ok(Fatal func()) { Fatal() }
`, scanLibraryOsExit, 3, 4, 4)
	assertGuardFixture(t, "cmd/tool/main.go", `package main; import "os"; func main() { os.Exit(1) }`, scanLibraryOsExit)
}
