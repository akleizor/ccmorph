package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func walkNonTestGo(tree fs.FS, visit func(path string, f *ast.File, fset *token.FileSet)) (int, error) {
	fset := token.NewFileSet()
	files := 0
	err := fs.WalkDir(tree, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if skipGuardDir(path, d) {
			return fs.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(tree, path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return err
		}
		files++
		visit(path, f, fset)
		return nil
	})
	return files, err
}

// scanGuardNodes applies the same check to typed builds and fixture files.
func scanGuardNodes(fset *token.FileSet, files []*ast.File, owner string, match func(ast.Node, []ast.Node) bool) []string {
	var findings []string
	for _, f := range files {
		if strings.HasPrefix(fset.PositionFor(f.Pos(), false).Filename, owner+"/") {
			continue
		}
		ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
			if match(n, stack) {
				findings = append(findings, fset.PositionFor(n.Pos(), false).String())
			}
			return true
		})
	}
	return findings
}

func guardMember(id *ast.Ident, info *types.Info, pkg string) string {
	obj := info.Uses[id]
	if obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == pkg && obj.Parent() == obj.Pkg().Scope() {
		return obj.Name()
	}
	return ""
}

func guardIdent(e ast.Expr) *ast.Ident {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return x
	case *ast.SelectorExpr:
		return x.Sel
	}
	return nil
}

func directCallOperand(n ast.Node, stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		switch p := stack[i].(type) {
		case *ast.SelectorExpr:
			if p.Sel != n {
				return false
			}
		case *ast.ParenExpr:
		case *ast.CallExpr:
			return p.Fun == n
		default:
			return false
		}
		n = stack[i]
	}
	return false
}

func guardVar(e ast.Expr, info *types.Info) *types.Var {
	if id := guardIdent(e); id != nil {
		if v, ok := info.ObjectOf(id).(*types.Var); ok && v.Name() != "_" {
			return v.Origin()
		}
	}
	return nil
}

func visitStructLiteral(lit *ast.CompositeLit, info *types.Info, visit func(*types.Var, ast.Expr)) {
	typ := info.TypeOf(lit)
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	if st, ok := typ.Underlying().(*types.Struct); ok {
		for i, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				visit(guardVar(kv.Key, info), kv.Value)
			} else {
				visit(st.Field(i).Origin(), elt)
			}
		}
	}
}

func syscallTrap(pkg *types.Package, name string) (int64, bool) {
	for _, imp := range pkg.Imports() {
		if imp.Path() == "syscall" {
			if trap, ok := imp.Scope().Lookup(name).(*types.Const); ok {
				return constant.Int64Val(trap.Val())
			}
		}
	}
	return 0, false
}

func guardString(e ast.Expr, info *types.Info) string {
	v := info.Types[e].Value
	if v != nil && v.Kind() == constant.String {
		return constant.StringVal(v)
	}
	return ""
}

func shellQuotePair(old, replacement ast.Expr, info *types.Info) bool {
	s := guardString(replacement, info)
	return guardString(old, info) == "'" && (strings.Contains(s, `'\''`) || strings.Contains(s, `'"'"'`))
}

func shellQuoteCall(call *ast.CallExpr, info *types.Info) bool {
	switch guardMember(guardIdent(call.Fun), info, "strings") {
	case "ReplaceAll", "Replace":
		return shellQuotePair(call.Args[1], call.Args[2], info)
	case "NewReplacer":
		for i := 0; i+1 < len(call.Args); i += 2 {
			if shellQuotePair(call.Args[i], call.Args[i+1], info) {
				return true
			}
		}
	}
	return false
}

func scanShellQuote(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "util/paths", func(n ast.Node, _ []ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		return ok && shellQuoteCall(call, info)
	})
}

const guardModulePrefix = "github.com/akleizor/ccmorph/"

func forwardingCall(body *ast.BlockStmt) *ast.CallExpr {
	if body == nil || len(body.List) != 1 {
		return nil
	}
	var e ast.Expr
	switch stmt := body.List[0].(type) {
	case *ast.ExprStmt:
		e = stmt.X
	case *ast.ReturnStmt:
		if len(stmt.Results) == 1 {
			e = stmt.Results[0]
		}
	}
	c, _ := ast.Unparen(e).(*ast.CallExpr)
	return c
}

var ownedSettingsFiles = []string{
	"settings.json", "settings.local.json", "settings.profile.json", "settings.policy.json", "settings.base.json",
}

func isPathText(s string) bool {
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~/") || !strings.ContainsAny(s, " \t\r\n")
}

func containsClaudeDir(s string) bool {
	return strings.Contains(s, "/") && isPathText(s) && slices.Contains(strings.Split(s, "/"), ".claude")
}

func isOwnedSettingsPath(s string) bool {
	if !isPathText(s) {
		return false
	}
	for _, name := range ownedSettingsFiles {
		if strings.Contains("/"+s+"/", "/"+name+"/") {
			return true
		}
	}
	return false
}

func scanSettingsFileNames(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "settingscompose", func(n ast.Node, _ []ast.Node) bool {
		e, ok := n.(ast.Expr)
		if !ok {
			return false
		}
		s := guardString(e, info)
		// Imported constants belong to settingscompose, not the using package.
		if id := guardIdent(e); id != nil {
			if obj := info.Uses[id]; obj != nil && obj.Pkg() != nil && strings.HasSuffix(obj.Pkg().Path(), "/settingscompose") {
				return false
			}
		}
		// Antigravity's upstream CLI file does not belong to settingscompose.
		return isOwnedSettingsPath(s) && !(s == "settings.json" && fset.PositionFor(e.Pos(), false).Filename == "agyadapter/auth.go")
	})
}

func markerAppended(e ast.Expr, stack []ast.Node) bool {
	switch parent := stack[len(stack)-1].(type) {
	case *ast.BinaryExpr:
		if parent.Op != token.ADD || parent.Y != e {
			return false
		}
	case *ast.AssignStmt:
		if parent.Tok != token.ADD_ASSIGN || len(parent.Rhs) != 1 || parent.Rhs[0] != e {
			return false
		}
	default:
		return false
	}
	return !slices.ContainsFunc(stack, func(n ast.Node) bool {
		decl, ok := n.(*ast.GenDecl)
		return ok && decl.Tok == token.CONST
	})
}

func scanWindowMarker(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "util/modelid", func(n ast.Node, s []ast.Node) bool {
		e, ok := n.(ast.Expr)
		if !ok {
			return false
		}
		if guardMember(guardIdent(e), info, guardModulePrefix+"util/modelid") == "WindowMarker" {
			if sel, ok := s[len(s)-1].(*ast.SelectorExpr); ok && sel.Sel == e {
				return false
			}
			return !markerAppended(e, s)
		}
		text := guardString(e, info)
		if fset.PositionFor(e.Pos(), false).Filename == "profile/profile.go" && strings.HasPrefix(text, "model_map must be a JSON object") {
			return false
		}
		return strings.Contains(strings.ReplaceAll(strings.ToLower(text), `\`, ""), "[1m]")
	})
}

type typedGuardScan func(*token.FileSet, []*ast.File, *types.Package, *types.Info) []string

type typedBuildPkg struct {
	fset  *token.FileSet
	files []*ast.File
	pkg   *types.Package
	info  *types.Info
}

const testHarnessBuildTag = "ccmorph_test_harness"

type typedBuild struct {
	targetOS, arch string
	tags           []string
	pkgs           []typedBuildPkg
}

func (b typedBuild) label() string {
	label := b.targetOS + "/" + b.arch
	if len(b.tags) > 0 {
		label += " -tags=" + strings.Join(b.tags, ",")
	}
	return label
}

var (
	typedBuildsOnce sync.Once
	typedBuildsData []typedBuild
	typedBuildsErr  error
)

func parseMakefilePlatforms(src string) ([]string, error) {
	for line := range strings.Lines(src) {
		line, _, _ = strings.Cut(line, "#")
		name, value, ok := strings.Cut(line, ":=")
		if ok && strings.TrimSpace(name) == "PLATFORMS" {
			platforms := strings.Fields(value)
			if len(platforms) == 0 {
				return nil, fmt.Errorf("Makefile: PLATFORMS is empty")
			}
			return platforms, nil
		}
	}
	return nil, fmt.Errorf("Makefile: missing PLATFORMS := assignment")
}

func loadTypedBuilds(root string) ([]typedBuild, error) {
	typedBuildsOnce.Do(func() {
		src, err := os.ReadFile(filepath.Join(root, "Makefile"))
		if err != nil {
			typedBuildsErr = err
			return
		}
		platforms, err := parseMakefilePlatforms(string(src))
		if err != nil {
			typedBuildsErr = err
			return
		}
		platforms = append(platforms, "freebsd/arm64")
		host := runtime.GOOS + "/" + runtime.GOARCH
		if !slices.Contains(platforms, host) {
			platforms = append(slices.Clone(platforms), host)
		}
		var builds []typedBuild
		for _, platform := range platforms {
			targetOS, arch, _ := strings.Cut(platform, "/")
			builds = append(builds, typedBuild{targetOS: targetOS, arch: arch})
		}
		builds = append(builds, typedBuild{targetOS: runtime.GOOS, arch: runtime.GOARCH, tags: []string{testHarnessBuildTag}})
		errs := make([]error, len(builds))
		workers := max(1, min(len(builds), runtime.GOMAXPROCS(0)))
		perBuildP := max(1, runtime.GOMAXPROCS(0)/workers)
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		for i := range builds {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if err := loadTypedBuild(root, &builds[idx], perBuildP); err != nil {
					errs[idx] = fmt.Errorf("typed guard build %s: %w", builds[idx].label(), err)
				}
			}(i)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				typedBuildsErr = err
				return
			}
		}
		typedBuildsData = builds
	})
	return typedBuildsData, typedBuildsErr
}

func walkTypedPackages(t *testing.T, visit typedGuardScan) {
	t.Helper()
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range builds {
		for _, p := range b.pkgs {
			for _, finding := range visit(p.fset, p.files, p.pkg, p.info) {
				t.Errorf("%s: %s", b.label(), finding)
			}
		}
	}
}

type guardBuildImporter struct {
	external types.Importer
	checked  map[string]*types.Package
}

func (i guardBuildImporter) Import(path string) (*types.Package, error) {
	if pkg := i.checked[path]; pkg != nil {
		return pkg, nil
	}
	return i.external.Import(path)
}

func loadTypedBuild(root string, b *typedBuild, p int) error {
	cmd := exec.Command("go", "list", fmt.Sprintf("-p=%d", p), "-deps", "-export", "-json=ImportPath,Dir,GoFiles,Export,DepOnly",
		"-tags="+strings.Join(b.tags, ","), "./...")
	cmd.Dir = root
	cmd.Env = append(cmd.Environ(), "GOOS="+b.targetOS, "GOARCH="+b.arch, "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go list: %w\n%s", err, stderr.String())
	}
	type listedPackage struct {
		ImportPath, Dir, Export string
		GoFiles                 []string
		DepOnly                 bool
	}
	var packages []listedPackage
	exports := map[string]string{}
	dec := json.NewDecoder(bytes.NewReader(output))
	for dec.More() {
		var pkg listedPackage
		if err := dec.Decode(&pkg); err != nil {
			return err
		}
		exports[pkg.ImportPath] = pkg.Export
		if !pkg.DepOnly {
			packages = append(packages, pkg)
		}
	}
	if len(packages) == 0 {
		return fmt.Errorf("typed guards scanned zero Go packages")
	}
	fset := token.NewFileSet()
	imp := guardBuildImporter{
		external: importer.ForCompiler(fset, "gc", func(name string) (io.ReadCloser, error) {
			return os.Open(exports[name])
		}),
		checked: make(map[string]*types.Package),
	}
	out := make([]typedBuildPkg, 0, len(packages))
	for _, listed := range packages {
		dir, err := filepath.Rel(root, listed.Dir)
		if err != nil {
			return err
		}
		var files []*ast.File
		for _, name := range listed.GoFiles {
			name := filepath.Join(dir, name)
			src, err := os.ReadFile(filepath.Join(root, name))
			if err != nil {
				return err
			}
			f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution|parser.ParseComments)
			if err != nil {
				return err
			}
			files = append(files, f)
		}
		info := &types.Info{
			Types:      map[ast.Expr]types.TypeAndValue{},
			Defs:       map[*ast.Ident]types.Object{},
			Uses:       map[*ast.Ident]types.Object{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
		}
		cfg := types.Config{Importer: imp, Sizes: types.SizesFor("gc", b.arch)}
		pkg, err := cfg.Check(listed.ImportPath, fset, files, info)
		if err != nil {
			return err
		}
		imp.checked[listed.ImportPath] = pkg
		out = append(out, typedBuildPkg{fset: fset, files: files, pkg: pkg, info: info})
	}
	b.pkgs = out
	return nil
}

func scanDiscardedServeErrors(fset *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(fset, files, "", func(n ast.Node, s []ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || len(s) == 0 {
			return false
		}
		if _, ok := httpServeCallName(c, info); !ok {
			return false
		}
		for i := len(s) - 1; i >= 0; i-- {
			switch x := s[i].(type) {
			case *ast.ParenExpr:
				continue
			case *ast.GoStmt, *ast.DeferStmt, *ast.ExprStmt:
				return true
			case *ast.AssignStmt:
				for j, e := range x.Rhs {
					if ast.Unparen(e) == c && j < len(x.Lhs) {
						id := guardIdent(x.Lhs[j])
						return id != nil && id.Name == "_"
					}
				}
			case *ast.ValueSpec:
				for j, e := range x.Values {
					if ast.Unparen(e) == c && j < len(x.Names) {
						return x.Names[j].Name == "_"
					}
				}
			}
			return false
		}
		return false
	})
}

func calleeFunc(call *ast.CallExpr, info *types.Info) *types.Func {
	e := ast.Unparen(call.Fun)
	switch x := e.(type) {
	case *ast.IndexExpr:
		e = x.X
	case *ast.IndexListExpr:
		e = x.X
	}
	fn, _ := info.Uses[guardIdent(e)].(*types.Func)
	return fn
}

func isHTTPServer(typ types.Type) bool {
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	return isNamedType(typ, "net/http", "Server")
}

func servesHTTP(name string) bool {
	switch name {
	case "Serve", "ServeTLS", "ListenAndServe", "ListenAndServeTLS":
		return true
	}
	return false
}

// rawHTTPValue recognizes literals (including elided pointer elements), new(T),
// and zero-value declarations. Type identity also handles import and type aliases.
func rawHTTPValue(n ast.Node, info *types.Info) types.Type {
	switch x := n.(type) {
	case *ast.CompositeLit:
		typ, _ := unwrapPtr(info.TypeOf(x))
		return typ
	case *ast.ValueSpec:
		if len(x.Values) == 0 {
			return info.TypeOf(x.Type)
		}
	case *ast.CallExpr:
		if b, ok := info.Uses[guardIdent(x.Fun)].(*types.Builtin); ok && b.Name() == "new" && len(x.Args) == 1 {
			return info.TypeOf(x.Args[0])
		}
	}
	return nil
}

var localTransportOwners = []string{"translator/bridge.go:newBridge", "util/bridge/bridge.go:probeHealthPath", "util/bridge/bridge.go:modelListingClient", "shim/server.go:Server.setClients", "adapter/probe.go:loopback"}

func scanHTTPTransportConstruction(f *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(f, files, "netroute", func(n ast.Node, s []ast.Node) bool {
		file := f.PositionFor(n.Pos(), false).Filename
		if id, ok := n.(*ast.Ident); ok {
			if guardMember(id, info, guardModulePrefix+"netroute") == "LocalTransport" {
				return !slices.Contains(localTransportOwners, guardOwner(file, s, info))
			}
			return slices.Contains([]string{"Get", "Post", "PostForm", "Head", "DefaultClient", "DefaultTransport"}, guardMember(id, info, "net/http")) || guardMember(id, info, "net/http/httputil") == "NewSingleHostReverseProxy"
		}
		typ := rawHTTPValue(n, info)
		if isNamedType(typ, "net/http", "Transport") {
			return file != "util/daemonclient/daemonclient.go"
		}
		if !isNamedType(typ, "net/http", "Client") && !isNamedType(typ, "net/http/httputil", "ReverseProxy") {
			return false
		}
		lit, _ := n.(*ast.CompositeLit)
		return lit == nil || litField(lit, "Transport") == nil || info.Types[litField(lit, "Transport")].IsNil()
	})
}

func scanRawHTTPServers(f *token.FileSet, files []*ast.File, _ *types.Package, info *types.Info) []string {
	return scanGuardNodes(f, files, "netroute", func(n ast.Node, _ []ast.Node) bool {
		file := f.PositionFor(n.Pos(), false).Filename
		if id, ok := n.(*ast.Ident); ok {
			fn, _ := info.Uses[id].(*types.Func)
			return servesHTTP(guardMember(id, info, "net/http")) || httpServerMethod(fn, "Shutdown") && !rawShutdownOwner(file)
		}
		return file != "acpbridge/serve.go" && isNamedType(rawHTTPValue(n, info), "net/http", "Server")
	})
}

func rawShutdownOwner(file string) bool {
	return file == "netroute/netroute.go" || file == "acpbridge/serve.go" || file == "agentproxy/proxy.go"
}

func httpServerMethod(fn *types.Func, name string) bool {
	return fn != nil && fn.Name() == name && fn.Signature().Recv() != nil && isHTTPServer(fn.Signature().Recv().Type())
}

func hasHTTPShutdownFallback(call *ast.CallExpr, stack []ast.Node, info *types.Info) bool {
	shutdown, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || len(stack) < 2 {
		return false
	}
	srv := guardVar(shutdown.X, info)
	assign, ok := stack[len(stack)-1].(*ast.AssignStmt)
	branch, inIf := stack[len(stack)-2].(*ast.IfStmt)
	if !ok || !inIf || assign != branch.Init || srv == nil {
		return false
	}
	for n := range ast.Preorder(branch.Body) {
		if close, ok := n.(*ast.CallExpr); ok && httpServerMethod(calleeFunc(close, info), "Close") {
			if sel, ok := ast.Unparen(close.Fun).(*ast.SelectorExpr); ok && guardVar(sel.X, info) == srv {
				return true
			}
		}
	}
	return false
}

var rootEnvVarNames = map[string]bool{
	"CCMORPH_HOME": true, "CCMORPH_STATE_DIR": true, "CCMORPH_LIB_DIR": true,
	"XDG_CONFIG_HOME": true, "XDG_STATE_HOME": true,
}

func isBridgeSegment(pkg, seg string) bool {
	switch seg {
	case ".rc-bridge", "hosted.json", "account-tiers.json", "edge-ca", "edges", "inference", "switch-":
		return true
	case "held", "served", "taken", "route-key", "proxy-ready", "sessions":
		return pkg == guardModulePrefix+"rc"
	}
	return slices.ContainsFunc([]string{"held.", "served.", "taken.", "route-key.", "proxy-ready."}, func(s string) bool { return strings.HasPrefix(seg, s) }) || strings.HasPrefix(seg, "switch-") && strings.HasSuffix(seg, ".json")
}

var runtimeLayoutTokens = []string{
	".reswitch.",
	"ccmorph-private.",
	"ccmorph-session-env.",
	"ccmorph-session-end.",
	"agent-proxy.",
	"ccmorph-refresh-",
	".move.lock",
}

func exprUsesOwnerConst(expr ast.Expr, info *types.Info, ownerPkg string) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if c, ok := info.Uses[id].(*types.Const); ok && c.Pkg() != nil && c.Pkg().Path() == ownerPkg {
				found = true
			}
		}
		return !found
	})
	return found
}

func cliStubIsInert(fn *ast.FuncDecl) bool {
	if fn.Body == nil || len(fn.Body.List) != 1 {
		return false
	}
	r, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(r.Results) != 2 {
		return false
	}
	zero, _ := ast.Unparen(r.Results[0]).(*ast.BasicLit)
	no := guardIdent(r.Results[1])
	return zero != nil && zero.Kind == token.INT && zero.Value == "0" && no != nil && no.Name == "false"
}

var productionCoreCommands = []string{
	"translator", "adapter", "daemon", "rc", "rc-hosts", "edge-proxy", "tether", "settings-compose",
	"launch", "ccmorph", "cli", "util", "usage-row", "usage-compact", "shim", "quota", "usage-export",
}

var internalStateWrites = map[string]string{
	"profile.loginKeychainPaths": "cachedLoginKeychainPath", "util/paths.archiveMemos": "archiveMemoPut", "ctxwindow.catalogueMemo": "readCatalogueModels",
	"quota.tallyMemo": "spendReader.monthTallies rememberMonth", "shim.priceMemo": "*priceBook.readCacheDoc", "shim.dirNames": "refreshNames",
	"util/bridge.currentCoreFP": "currentCoreFingerprint", "util/bridge.antigravityRewriteREs": "compiledAntigravityRewrites",
	"adapter.tetherIn": "watchChild", "cli/store.liveFDs": "holdLive ReleaseLive", "cli/store.liveEx": "liveExclusiveLock setupUpgradeLive ReleaseLive",
	"agentproxy.agentLocks": "lockAgent", "shim.idCounter": "uniqueID", "shim.progress": "flushTranscriptResponses",
}

func internalStateWrite(fn *types.Func, v *types.Var) bool {
	if fn.Pkg() != v.Pkg() || v.Exported() {
		return false
	}
	writer := fn.Name()
	if recv := fn.Signature().Recv(); recv != nil {
		writer = types.TypeString(recv.Type(), func(*types.Package) string { return "" }) + "." + writer
	}
	return slices.Contains(strings.Fields(internalStateWrites[strings.TrimPrefix(v.Pkg().Path(), guardModulePrefix)+"."+v.Name()]), writer)
}

// checkOwner reports a typed AST match outside its owning directory.
func checkOwner(t *testing.T, owner string, match func(typedBuildPkg, ast.Node, []ast.Node) bool) {
	t.Helper()
	walkTypedPackages(t, func(f *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		p := typedBuildPkg{f, files, pkg, info}
		return scanGuardNodes(f, files, owner, func(n ast.Node, s []ast.Node) bool { return match(p, n, s) })
	})
}

func TestLivenessProbeSingleOwner(t *testing.T) {
	t.Parallel()
	checkOwner(t, "util/proc", func(p typedBuildPkg, n ast.Node, stack []ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			return guardMember(x, p.info, "syscall") == "Kill" && !directCallOperand(x, stack)
		case *ast.CallExpr:
			fn := calleeFunc(x, p.info)
			if fn != nil && fn.Name() == "Signal" && fn.Signature().Recv() != nil && isPtrTo(fn.Signature().Recv().Type(), "os", "Process") {
				return len(x.Args) > 0 && zeroSignal(x.Args[len(x.Args)-1], p.info)
			}
			if guardMember(guardIdent(x.Fun), p.info, "syscall") == "Kill" {
				return zeroSignal(x.Args[1], p.info)
			}
			if rawSyscall(guardIdent(x.Fun), p.info) != "" && len(x.Args) >= 3 && zeroSignal(x.Args[2], p.info) {
				trap, ok := int64Val(p.info.Types[x.Args[0]].Value)
				want, exists := syscallTrap(p.pkg, "SYS_KILL")
				return ok && exists && trap == want
			}
		}
		return false
	})
}

func zeroSignal(e ast.Expr, info *types.Info) bool {
	if n, ok := int64Val(info.Types[e].Value); ok {
		return n == 0
	}
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	return ok && len(call.Args) == 1 && info.Types[call.Fun].IsType() && zeroSignal(call.Args[0], info)
}

func TestFlockSingleOwner(t *testing.T) {
	t.Parallel()
	checkOwner(t, "util/paths", func(p typedBuildPkg, n ast.Node, _ []ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			for _, pkg := range []string{"syscall", "golang.org/x/sys/unix"} {
				if slices.Contains([]string{"Flock", "FcntlFlock", "SYS_FLOCK"}, guardMember(x, p.info, pkg)) {
					return true
				}
			}
		case *ast.CallExpr:
			if rawSyscall(guardIdent(x.Fun), p.info) != "" && len(x.Args) > 0 {
				v, ok := int64Val(p.info.Types[x.Args[0]].Value)
				return ok && trapSet(p.pkg, "SYS_FLOCK", "SYS_FCNTL")[v] != ""
			}
		}
		return false
	})
}

func TestConfParsingSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, func(f *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		if pkg.Path() == guardModulePrefix+"profile" {
			return nil
		}
		var reads bool
		var splits []string
		for _, file := range files {
			for n := range ast.Preorder(file) {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					continue
				}
				switch guardMember(guardIdent(call.Fun), info, "strings") {
				case "Cut", "Split", "SplitN", "Index":
					id := guardIdent(call.Args[0])
					if guardString(call.Args[1], info) == "=" && (id == nil || slices.Contains([]string{"line", "raw", "text", "data", "b", "content"}, id.Name)) {
						splits = append(splits, f.PositionFor(call.Pos(), false).String())
					}
				}
				fn := calleeFunc(call, info)
				if fn == nil || !slices.Contains([]string{"ReadFile", "ReadRegularFile", "ReadStateFile", "Open", "OpenFile"}, fn.Name()) {
					continue
				}
				for a := range ast.Preorder(call.Args[0]) {
					if e, ok := a.(ast.Expr); ok && strings.HasSuffix(guardString(e, info), ".conf") {
						reads = true
					}
				}
			}
		}
		if reads {
			return splits
		}
		return nil
	})
}

func TestClaudeHomeSingleOwner(t *testing.T) {
	t.Parallel()
	checkOwner(t, "util/paths", func(p typedBuildPkg, n ast.Node, stack []ast.Node) bool {
		e, ok := n.(ast.Expr)
		if !ok {
			return false
		}
		if containsClaudeDir(guardString(e, p.info)) {
			return true
		}
		if c, ok := e.(*ast.CallExpr); ok && guardMember(guardIdent(c.Fun), p.info, "path/filepath") == "Join" {
			owner := guardOwner(p.fset.PositionFor(c.Pos(), false).Filename, stack, p.info)
			if owner == "router/hook.go:frontmatter" && len(c.Args) == 2 && guardString(c.Args[1], p.info) == ".claude" {
				return false
			}
			if owner == "rc/pointer.go:SavedHostPath" && len(c.Args) == 3 && guardString(c.Args[2], p.info) == "rc-host.json" {
				return false
			}
			return slices.ContainsFunc(c.Args, func(a ast.Expr) bool { return guardString(a, p.info) == ".claude" })
		}
		return false
	})
}

func TestProtocolLiteralsSingleOwner(t *testing.T) {
	t.Parallel()
	checkOwner(t, "util/wire", func(p typedBuildPkg, n ast.Node, stack []ast.Node) bool {
		e, ok := n.(ast.Expr)
		if !ok {
			return false
		}
		switch e.(type) {
		case *ast.BasicLit, *ast.BinaryExpr, *ast.CallExpr:
		default:
			return false
		}
		s := guardString(e, p.info)
		if s == "" || exprUsesOwnerConst(e, p.info, guardModulePrefix+"util/wire") || exprUsesOwnerConst(e, p.info, guardModulePrefix+"netroute") {
			return false
		}
		if strings.Contains(s, "2023-06-01") || strings.Contains(s, "oauth-2025-04-20") || strings.Contains(s, "https://api.anthropic.com") {
			return true
		}
		if p.pkg.Path() == guardModulePrefix+"netroute" {
			return false
		}
		if len(stack) > 0 {
			if x, ok := stack[len(stack)-1].(ast.Expr); ok && guardString(x, p.info) != "" {
				return false
			}
		}
		host, _, _ := strings.Cut(s, ":")
		return host == "api.anthropic.com"
	})
}

func TestRootEnvVarsOwnedByPaths(t *testing.T) {
	t.Parallel()
	checkOwner(t, "util/paths", func(p typedBuildPkg, n ast.Node, stack []ast.Node) bool {
		e, ok := n.(ast.Expr)
		if !ok || len(stack) == 0 {
			return false
		}
		s := guardString(e, p.info)
		if s == "" {
			return false
		}
		name, _, assignment := strings.Cut(s, "=")
		parent := stack[len(stack)-1]
		file := p.fset.PositionFor(e.Pos(), false).Filename
		if x, ok := parent.(ast.Expr); ok && guardString(x, p.info) != "" {
			return false
		}
		if !rootEnvVarNames[name] {
			expandsRoot := false
			os.Expand(s, func(k string) string { expandsRoot = expandsRoot || rootEnvVarNames[k]; return "" })
			return expandsRoot
		}
		switch x := parent.(type) {
		case *ast.CallExpr:
			fn := guardMember(guardIdent(x.Fun), p.info, "os")
			return !(len(x.Args) > 0 && x.Args[0] == e && (fn == "Setenv" || fn == "Unsetenv"))
		case *ast.BinaryExpr:
			return !(assignment && x.Op == token.ADD && x.X == e) && !(x.Op == token.EQL && (file == "util/localsh.go" || file == "cli/sessions.go"))
		}
		return true
	})
}

func checkLayout(t *testing.T, owner string, literal func(string, string) bool, join func(string, string, []ast.Expr) bool) {
	t.Helper()
	checkOwner(t, owner, func(p typedBuildPkg, n ast.Node, _ []ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if guardMember(guardIdent(x.Fun), p.info, "path/filepath") == "Join" && slices.ContainsFunc(x.Args, func(a ast.Expr) bool { return join(p.pkg.Path(), guardString(a, p.info), x.Args) }) {
				return true
			}
		case *ast.BinaryExpr:
			if owner == "agentproxy" && x.Op == token.ADD && namesBridge(x.X) && strings.Trim(guardString(x.Y, p.info), "/") == "sessions" {
				return true
			}
		}
		e, ok := n.(ast.Expr)
		return ok && literal(p.pkg.Path(), guardString(e, p.info)) && !exprUsesOwnerConst(e, p.info, guardModulePrefix+owner)
	})
}

func namesBridge(e ast.Expr) bool {
	if c, ok := ast.Unparen(e).(*ast.CallExpr); ok {
		e = c.Fun
	}
	id := guardIdent(e)
	return id != nil && strings.Contains(strings.ToLower(id.Name), "bridge")
}

func TestBridgeLayoutSingleOwner(t *testing.T) {
	t.Parallel()
	checkLayout(t, "agentproxy", func(pkg, s string) bool {
		return strings.Contains(s, ".rc-bridge") || slices.ContainsFunc(strings.Split(s, "/"), func(seg string) bool { return isBridgeSegment(pkg, seg) })
	}, func(pkg, s string, args []ast.Expr) bool {
		return s == "edges" || s == "inference" || s == "sessions" && (pkg == guardModulePrefix+"rc" || slices.ContainsFunc(args, namesBridge))
	})
}

func TestRuntimeLayoutSingleOwner(t *testing.T) {
	t.Parallel()
	checkLayout(t, "util/paths", func(_, s string) bool {
		return slices.ContainsFunc(runtimeLayoutTokens, func(tok string) bool { return strings.Contains(s, tok) })
	}, func(_, s string, _ []ast.Expr) bool { return s == "run" })
}

func TestShellQuoteSingleOwner(t *testing.T) { t.Parallel(); walkTypedPackages(t, scanShellQuote) }
func TestSettingsFileNamesSingleOwner(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanSettingsFileNames)
}
func TestWindowMarkerSingleOwner(t *testing.T) { t.Parallel(); walkTypedPackages(t, scanWindowMarker) }
func TestHTTPTransportsUseExtraCAs(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanHTTPTransportConstruction)
}
func TestHTTPServersHandleServeErrors(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanDiscardedServeErrors)
}

func httpServeCallName(e ast.Expr, info *types.Info) (string, bool) {
	c, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return "", false
	}
	fn := calleeFunc(c, info)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "net/http" || !servesHTTP(fn.Name()) {
		return "", false
	}
	r := fn.Signature().Recv()
	return fn.Name(), r == nil || isHTTPServer(r.Type())
}

func TestHTTPServersUseBoundedShutdown(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanRawHTTPServers)
	walkTypedPackages(t, func(f *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		bounds := map[*types.Var]bool{}
		var serving, draining bool
		var proxy []*ast.CallExpr
		for _, file := range files {
			for n := range ast.Preorder(file) {
				switch x := n.(type) {
				case *ast.AssignStmt:
					if len(x.Lhs) == 2 && len(x.Rhs) == 1 {
						if c, ok := x.Rhs[0].(*ast.CallExpr); ok && slices.Contains([]string{"WithTimeout", "WithDeadline"}, guardMember(guardIdent(c.Fun), info, "context")) {
							bounds[guardVar(x.Lhs[0], info)] = true
						}
					}
				case *ast.CallExpr:
					_, ok := httpServeCallName(x, info)
					serving = serving || ok
					draining = draining || httpServerMethod(calleeFunc(x, info), "Shutdown") || guardMember(guardIdent(x.Fun), info, guardModulePrefix+"netroute") == "Shutdown"
					if guardMember(guardIdent(x.Fun), info, guardModulePrefix+"agentproxy") == "shutdownProxyHTTP" {
						proxy = append(proxy, x)
					}
				}
			}
		}
		if serving && !draining {
			return []string{pkg.Path() + ": serving package has no bounded shutdown"}
		}
		return scanGuardNodes(f, files, "", func(n ast.Node, s []ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok || !httpServerMethod(calleeFunc(c, info), "Shutdown") {
				return false
			}
			bounded := bounds[guardVar(c.Args[len(c.Args)-1], info)]
			if f.PositionFor(c.Pos(), false).Filename == "agentproxy/proxy.go" {
				bounded = len(proxy) > 0 && !slices.ContainsFunc(proxy, func(c *ast.CallExpr) bool { return !bounds[guardVar(c.Args[0], info)] })
			}
			return !bounded || !hasHTTPShutdownFallback(c, s, info)
		})
	})
}

func TestNoNonTestInit(t *testing.T) {
	t.Parallel()
	walkGuardSource(t, func(_ string, f *ast.File, fs *token.FileSet) {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "init" {
				t.Errorf("%s: package init hides runtime setup", fs.PositionFor(fn.Pos(), false))
			}
		}
	})
}

func walkGuardSource(t *testing.T, fn func(string, *ast.File, *token.FileSet)) {
	t.Helper()
	n, err := walkNonTestGo(os.DirFS(repoRoot(t)), fn)
	if err != nil || n == 0 {
		t.Fatalf("source walk: %d Go files: %v", n, err)
	}
}

func TestNoTestOnly(t *testing.T) {
	t.Parallel()
	walkGuardSource(t, func(file string, f *ast.File, fs *token.FileSet) {
		core := file == "cmd/ccmorph/main.go"
		if !core && (!strings.HasPrefix(file, "cli/") || slices.ContainsFunc(f.Comments, func(g *ast.CommentGroup) bool {
			return slices.ContainsFunc(g.List, func(c *ast.Comment) bool { return c.Text == "//go:build ccmorph_test_harness" })
		})) {
			return
		}
		for n := range ast.Preorder(f) {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if file == "cli/stages_prod.go" && x.Name.Name == "dispatchLaunchStage" && !cliStubIsInert(x) {
					t.Error("production stage dispatch must be inert")
				}
			case *ast.BasicLit:
				if word := literalText(x); strings.HasPrefix(word, "CCMORPH_TEST_") {
					t.Errorf("%s: production references %s", fs.PositionFor(x.Pos(), false), word)
				}
			case *ast.CaseClause:
				if core {
					for _, e := range x.List {
						checkCoreVerb(t, fs, e)
					}
				}
			case *ast.ValueSpec:
				if core && len(x.Names) == 1 && x.Names[0].Name == "commands" {
					for _, e := range x.Values {
						if lit, ok := e.(*ast.CompositeLit); ok {
							for _, entry := range lit.Elts {
								checkCoreVerb(t, fs, entry.(*ast.KeyValueExpr).Key)
							}
						}
					}
				}
			}
		}
	})
}

func literalText(e ast.Expr) string {
	if lit, ok := ast.Unparen(e).(*ast.BasicLit); ok && lit.Kind == token.STRING {
		s, _ := strconv.Unquote(lit.Value)
		return s
	}
	return ""
}

func checkCoreVerb(t *testing.T, fs *token.FileSet, e ast.Expr) {
	t.Helper()
	word := literalText(e)
	if !slices.Contains(productionCoreCommands, word) && !slices.Contains([]string{"ccmorph-rc", "ccmorph-rc-hosts", "--version", "-v", "-V", "version"}, word) {
		t.Errorf("%s: unlisted core command %q", fs.PositionFor(e.Pos(), false), word)
	}
}

func TestNoPureForwardingWrappers(t *testing.T) {
	t.Parallel()
	checkOwner(t, "", func(p typedBuildPkg, n ast.Node, _ []ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			return false
		}
		c := forwardingCall(fn.Body)
		if c == nil {
			return false
		}
		target := calleeFunc(c, p.info)
		params := p.info.Defs[fn.Name].Type().(*types.Signature).Params()
		if target == nil || target.Pkg() == nil || target.Pkg() == p.pkg || !strings.HasPrefix(target.Pkg().Path(), guardModulePrefix) || target.Signature().Recv() != nil || len(c.Args) != params.Len() {
			return false
		}
		for i, arg := range c.Args {
			if p.info.Uses[guardIdent(arg)] != params.At(i) {
				return false
			}
		}
		return true
	})
}

func TestNoExportedMutableHooks(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, func(f *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
		var out []string
		for _, v := range pkg.Scope().Names() {
			if x, ok := pkg.Scope().Lookup(v).(*types.Var); ok && x.Exported() && !types.Identical(x.Type(), types.Universe.Lookup("error").Type()) {
				out = append(out, fmt.Sprintf("%s: exported mutable variable %s", f.Position(x.Pos()), v))
			}
		}
		return append(out, scanGuardNodes(f, files, "", func(n ast.Node, stack []ast.Node) bool {
			a, ok := n.(*ast.AssignStmt)
			if !ok || a.Tok == token.DEFINE {
				return false
			}
			var fn *types.Func
			for _, x := range stack {
				if d, ok := x.(*ast.FuncDecl); ok {
					fn, _ = info.Defs[d.Name].(*types.Func)
					break
				}
			}
			if fn == nil || !fn.Exported() {
				return false
			}
			for _, e := range a.Lhs {
				if v := guardVar(e, info); v != nil && v.Pkg() != nil && v.Parent() == v.Pkg().Scope() && !internalStateWrite(fn, v) {
					return true
				}
			}
			return false
		})...)
	})
}

// Read the deliberately narrow YAML subset used by the locked policy once.
func archPolicy(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".go-arch-lint.yml"))
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]string{}
	var parents []string
	key := regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]*$`)
	for i, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		depth := indent / 2
		if indent%2 != 0 || depth > len(parents) || strings.ContainsAny(line, "\t\r\u0085\u2028\u2029") {
			t.Fatalf("arch policy line %d: invalid indentation or whitespace", i+1)
		}
		parents = parents[:depth]
		parent := strings.Join(parents, ".")
		if item, ok := strings.CutPrefix(text, "- "); ok {
			if _, ok := fields[parent]; !ok || !(parent == "exclude" || parent == "excludeFiles" || depth == 3 && parents[0] == "components" && parents[2] == "in") {
				t.Fatalf("arch policy line %d: invalid list", i+1)
			}
			fields[parent+"[]"] += item + ","
			continue
		}
		if depth > 0 && fields[parent] != "" {
			t.Fatalf("arch policy line %d: scalar has children", i+1)
		}
		k, v, ok := strings.Cut(text, ":")
		if !ok || !key.MatchString(k) || v != "" && !strings.HasPrefix(v, " ") {
			t.Fatalf("arch policy line %d: invalid key", i+1)
		}
		parents = append(parents, k)
		field := strings.Join(parents, ".")
		if _, duplicate := fields[field]; duplicate {
			t.Fatalf("arch policy: duplicate %s", field)
		}
		fields[field] = strings.TrimSpace(v)
	}
	return fields
}

func TestArchLintPolicyIsLocked(t *testing.T) {
	t.Parallel()
	fields := archPolicy(t)
	locked := map[string]string{"version": "3", "workdir": ".", "allow": "", "allow.depOnAnyVendor": "false", "exclude": "", "exclude[]": ".claude,", "excludeFiles": "", "excludeFiles[]": `'^.*_test\.go$',`, "components": "", "deps": "", "vendors": "", "vendors.httpproxy": "", "vendors.httpproxy.in": "golang.org/x/net/http/httpproxy", "deps.netroute": "", "deps.netroute.canUse": "[httpproxy]"}
	component := regexp.MustCompile(`^components\.[\w-]+\.in(?:\[\])?$`)
	paths := regexp.MustCompile(`^(?:[A-Za-z0-9_][A-Za-z0-9_./*-]*(?:, *[A-Za-z0-9_][A-Za-z0-9_./*-]*)*,?)?$`)
	deps := regexp.MustCompile(`^deps\.[\w-]+\.mayDependOn$`)
	names := regexp.MustCompile(`^\[([A-Za-z][A-Za-z0-9-]*(, *[A-Za-z][A-Za-z0-9-]*)*)?\]$`)
	for k, want := range locked {
		if got, ok := fields[k]; !ok || got != want {
			t.Errorf("arch policy: %s = %q, want %q", k, got, want)
		}
	}
	for k, v := range fields {
		_, ok := locked[k]
		if ok {
			continue
		}
		if v == "" && strings.Count(k, ".") == 1 && (strings.HasPrefix(k, "components.") || strings.HasPrefix(k, "deps.")) {
			continue
		}
		if !(component.MatchString(k) && paths.MatchString(strings.Trim(v, "[]")) || deps.MatchString(k) && names.MatchString(v)) {
			t.Errorf("arch policy: unexpected %s: %s", k, v)
		}
	}
}

func TestArchLintGrantsAreMinimal(t *testing.T) {
	t.Parallel()
	fields := archPolicy(t)
	components := map[string][]string{}
	grants := map[[2]string]bool{}
	for k, v := range fields {
		bits := strings.Split(k, ".")
		if len(bits) != 3 {
			continue
		}
		for _, item := range strings.Split(strings.Trim(v, "[]"), ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			switch {
			case bits[0] == "components" && strings.HasPrefix(bits[2], "in"):
				components[bits[1]] = append(components[bits[1]], item)
			case bits[0] == "deps" && bits[2] == "mayDependOn":
				grants[[2]string{bits[1], item}] = true
			}
		}
	}
	component := func(dir string) string {
		for name, patterns := range components {
			for _, p := range patterns {
				root, wild := strings.CutSuffix(p, "/**")
				if dir == root || wild && strings.HasPrefix(dir, root+"/") {
					return name
				}
			}
		}
		t.Errorf("arch policy: no component for %s", dir)
		return ""
	}
	walkGuardSource(t, func(file string, f *ast.File, _ *token.FileSet) {
		from := component(path.Dir(file))
		for _, imp := range f.Imports {
			name, _ := strconv.Unquote(imp.Path.Value)
			if dir, ok := strings.CutPrefix(name, guardModulePrefix); ok {
				delete(grants, [2]string{from, component(dir)})
			}
		}
	})
	for edge := range grants {
		t.Errorf("arch policy: unused grant %s -> %s", edge[0], edge[1])
	}
}
