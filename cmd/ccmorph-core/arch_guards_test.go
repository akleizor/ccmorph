package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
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
		f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		visit(path, f, fset)
		return nil
	})
	return files, err
}

// scanLivenessProbes flags syscall.Kill(..., 0), syscall.Kill(..., syscall.Signal(0)),
// and (*os.Process).Signal(syscall.Signal(0)) outside util/proc/.
func scanLivenessProbes(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(path string, f *ast.File, fset *token.FileSet) {
		if strings.HasPrefix(path, "util/proc/") {
			return
		}
		sysNames, sysDot := importNames(f, "syscall")
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			// syscall.Kill(pid, 0) or syscall.Kill(pid, syscall.Signal(0))
			if isPkgCall(call.Fun, sysNames, sysDot, "Kill") && len(call.Args) == 2 && isZeroSignal(call.Args[1], sysNames, sysDot) {
				findings = append(findings, fset.PositionFor(call.Pos(), false))
				return true
			}
			// proc.Signal(syscall.Signal(0)) — skip the inner syscall.Signal(0) conversion itself.
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Signal" && !isPkgCall(call.Fun, sysNames, sysDot, "Signal") && len(call.Args) == 1 && isZeroSignal(call.Args[0], sysNames, sysDot) {
				findings = append(findings, fset.PositionFor(call.Pos(), false))
			}
			return true
		})
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("liveness probe guard scanned zero Go files")
	}
	return findings, nil
}

func isPkgCall(fun ast.Expr, names map[string]bool, dot bool, target string) bool {
	switch x := fun.(type) {
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		return ok && names[id.Name] && x.Sel.Name == target
	case *ast.Ident:
		return dot && x.Name == target
	default:
		return false
	}
}

func isZeroIntLit(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "0"
}

func isZeroSignal(e ast.Expr, sysNames map[string]bool, sysDot bool) bool {
	if isZeroIntLit(e) {
		return true
	}
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	return isPkgCall(call.Fun, sysNames, sysDot, "Signal") && isZeroIntLit(call.Args[0])
}

func TestLivenessProbeSingleOwner(t *testing.T) {
	t.Parallel()
	findings, err := scanLivenessProbes(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: direct signal-0 liveness probe outside util/proc/; call util/proc.Probe or ProbeGroup instead", pos)
	}

	synthetic := fstest.MapFS{
		"util/proc/proc.go": {Data: []byte(`package proc
import "syscall"
func Probe(pid int) error { return syscall.Kill(pid, 0) }
`)},
		"pkg/bad_kill.go": {Data: []byte(`package pkg
import "syscall"
func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }
`)},
		"pkg/bad_sig.go": {Data: []byte(`package pkg
import ("os"; sys "syscall")
func alive(p *os.Process) bool { return p.Signal(sys.Signal(0)) == nil }
`)},
		"pkg/ok_term.go": {Data: []byte(`package pkg
import "syscall"
func stop(pid int) { _ = syscall.Kill(pid, syscall.SIGTERM) }
`)},
	}
	got, err := scanLivenessProbes(synthetic)
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	if len(got) != 2 || got[0].Filename != "pkg/bad_kill.go" || got[1].Filename != "pkg/bad_sig.go" {
		t.Fatalf("self-test findings = %v, want [pkg/bad_kill.go, pkg/bad_sig.go]", got)
	}
}

// scanClaudeHomeBuild flags constructing ~/.claude via filepath.Join / installJoin
// with a home variable (not project-local cwd/folder) outside util/paths/.
func scanClaudeHomeBuild(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(path string, f *ast.File, fset *token.FileSet) {
		if strings.HasPrefix(path, "util/paths/") {
			return
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 2 {
				return true
			}
			// Check for ".claude" as the second argument of a path join whose first
			// argument looks like a home directory (not project folder/cwd).
			if !isStringLit(call.Args[1], ".claude") {
				return true
			}
			if isProjectLocalBase(call.Args[0]) {
				return true
			}
			findings = append(findings, fset.PositionFor(call.Pos(), false))
			return true
		})
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("ClaudeHome guard scanned zero Go files")
	}
	return findings, nil
}

func isStringLit(e ast.Expr, want string) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	s, err := strconv.Unquote(lit.Value)
	return err == nil && s == want
}

func isProjectLocalBase(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	if !ok {
		return false
	}
	name := strings.ToLower(id.Name)
	return name == "cwd" || name == "folder" || name == "workdir" || name == "projectdir"
}

func TestClaudeHomeSingleOwner(t *testing.T) {
	t.Parallel()
	findings, err := scanClaudeHomeBuild(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: builds ~/.claude directly outside util/paths/; call paths.ClaudeHome() or paths.ClaudeHomeFor(home) instead", pos)
	}

	synthetic := fstest.MapFS{
		"util/paths/paths.go": {Data: []byte(`package paths
import "path/filepath"
func ClaudeHomeFor(home string) string { return filepath.Join(home, ".claude") }
`)},
		"pkg/bad.go": {Data: []byte(`package pkg
import "path/filepath"
func f(home string) string { return filepath.Join(home, ".claude", "plugins") }
`)},
		"pkg/ok_project.go": {Data: []byte(`package pkg
import "path/filepath"
func f(cwd string) string { return filepath.Join(cwd, ".claude") }
`)},
	}
	got, err := scanClaudeHomeBuild(synthetic)
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	if len(got) != 1 || got[0].Filename != "pkg/bad.go" {
		t.Fatalf("self-test findings = %v, want [pkg/bad.go]", got)
	}
}

var ownedSettingsFiles = map[string]bool{
	"settings.json":            true,
	"settings.local.json":      true,
	"settings.profile.json":    true,
	"settings.policy.json":     true,
	"cache/settings.base.json": true,
}

// scanSettingsFileNames flags raw Claude settings filename literals outside
// settingscompose/. Only antigravity-cli's own settings.json literal is exempt
// in agyadapter/auth.go; ccmorph-owned filenames there are still rejected.
func scanSettingsFileNames(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(path string, f *ast.File, fset *token.FileSet) {
		if strings.HasPrefix(path, "settingscompose/") {
			return
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err == nil && ownedSettingsFiles[s] && !(path == "agyadapter/auth.go" && s == "settings.json") {
				findings = append(findings, fset.PositionFor(lit.Pos(), false))
			}
			return true
		})
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("settings filename guard scanned zero Go files")
	}
	return findings, nil
}

func TestSettingsFileNamesSingleOwner(t *testing.T) {
	t.Parallel()
	findings, err := scanSettingsFileNames(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: Claude settings filename spelled outside settingscompose/; use settingscompose.*File constants", pos)
	}

	synthetic := fstest.MapFS{
		"settingscompose/rules.go": {Data: []byte(`package settingscompose
const GeneratedFile = "settings.json"
const LocalFile = "settings.local.json"
`)},
		"agyadapter/auth.go": {Data: []byte(`package agyadapter
var external = "settings.json"
var owned = "settings.local.json"
`)},
		"pkg/bad.go": {Data: []byte(`package pkg
var p = "settings.local.json"
`)},
		"pkg/ok.go": {Data: []byte(`package pkg
var p = "other.json"
`)},
	}
	got, err := scanSettingsFileNames(synthetic)
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	if len(got) != 2 || got[0].Filename != "agyadapter/auth.go" || got[0].Line != 3 || got[1].Filename != "pkg/bad.go" {
		t.Fatalf("self-test findings = %v, want [agyadapter/auth.go:3 pkg/bad.go]", got)
	}
}

// scanWindowMarker flags the literal "[1m]" token outside util/modelid/.
// Human-readable error prose containing "[1m]" as part of a longer sentence is
// allowed; exact "[1m]" / "[1M]" string literals used in parsing or formatting
// must go through modelid.WindowMarker / modelid.TrimWindowMarker.
func scanWindowMarker(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(path string, f *ast.File, fset *token.FileSet) {
		if strings.HasPrefix(path, "util/modelid/") {
			return
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if strings.EqualFold(s, "[1m]") {
				findings = append(findings, fset.PositionFor(lit.Pos(), false))
			}
			return true
		})
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("window marker guard scanned zero Go files")
	}
	return findings, nil
}

func TestWindowMarkerSingleOwner(t *testing.T) {
	t.Parallel()
	findings, err := scanWindowMarker(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: literal \"[1m]\" spelled outside util/modelid/; use modelid.WindowMarker or modelid.TrimWindowMarker", pos)
	}

	synthetic := fstest.MapFS{
		"util/modelid/modelid.go": {Data: []byte(`package modelid
const WindowMarker = "[1m]"
`)},
		"pkg/bad.go": {Data: []byte(`package pkg
import "strings"
func strip(s string) string { return strings.TrimSuffix(s, "[1m]") }
`)},
		"pkg/ok_prose.go": {Data: []byte(`package pkg
const msg = "no key may carry the [1m] suffix"
`)},
	}
	got, err := scanWindowMarker(synthetic)
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	if len(got) != 1 || got[0].Filename != "pkg/bad.go" {
		t.Fatalf("self-test findings = %v, want [pkg/bad.go]", got)
	}
}

// scanNonTestInit flags any package-level `func init()` in non-test Go files.
// Cross-layer hooks and verbs must be wired explicitly at process entrypoints
// (e.g. wireRuntime in cmd/ccmorph-core/main.go), never via hidden init side effects.
func scanNonTestInit(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(_ string, f *ast.File, fset *token.FileSet) {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && fn.Name.Name == "init" {
				findings = append(findings, fset.PositionFor(fn.Pos(), false))
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("non-test init guard scanned zero Go files")
	}
	return findings, nil
}

func TestNoNonTestInit(t *testing.T) {
	t.Parallel()
	findings, err := scanNonTestInit(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: package-level func init() in non-test Go file; wire runtime hooks explicitly instead", pos)
	}

	synthetic := fstest.MapFS{
		"pkg/bad.go": {Data: []byte(`package pkg
func init() {}
`)},
		"pkg/ok_method.go": {Data: []byte(`package pkg
type S struct{}
func (S) init() {}
`)},
		"pkg/ok_test.go": {Data: []byte(`package pkg
func init() {}
`)},
	}
	got, err := scanNonTestInit(synthetic)
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	if len(got) != 1 || got[0].Filename != "pkg/bad.go" {
		t.Fatalf("self-test findings = %v, want [pkg/bad.go]", got)
	}
}

type archLintSpec struct {
	components map[string][]string
	deps       map[string][]string
}

func parseArchLintSpec(src string) (archLintSpec, error) {
	spec := archLintSpec{
		components: map[string][]string{},
		deps:       map[string][]string{},
	}
	section, cur := "", ""
	for _, raw := range strings.Split(src, "\n") {
		line := strings.TrimRight(raw, " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			switch {
			case strings.HasPrefix(line, "components:"):
				section, cur = "components", ""
			case strings.HasPrefix(line, "deps:"):
				section, cur = "deps", ""
			default:
				section, cur = "", ""
			}
			continue
		}
		if section == "components" {
			switch {
			case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") && strings.HasSuffix(trimmed, ":"):
				cur = strings.TrimSuffix(trimmed, ":")
				if _, ok := spec.components[cur]; !ok {
					spec.components[cur] = nil
				}
			case strings.HasPrefix(line, "    ") && strings.HasPrefix(trimmed, "in:"):
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "in:"))
				if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
					for _, part := range strings.Split(val[1:len(val)-1], ",") {
						if p := strings.TrimSpace(part); p != "" {
							spec.components[cur] = append(spec.components[cur], p)
						}
					}
				} else if val != "" {
					spec.components[cur] = append(spec.components[cur], val)
				}
			case strings.HasPrefix(line, "      - "):
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
				if val != "" {
					spec.components[cur] = append(spec.components[cur], val)
				}
			}
			continue
		}
		if section == "deps" {
			switch {
			case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") && strings.HasSuffix(trimmed, ":"):
				cur = strings.TrimSuffix(trimmed, ":")
			case strings.HasPrefix(line, "    ") && strings.HasPrefix(trimmed, "mayDependOn:"):
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "mayDependOn:"))
				if !strings.HasPrefix(val, "[") || !strings.HasSuffix(val, "]") {
					return spec, fmt.Errorf("deps.%s.mayDependOn is not a flow list: %q", cur, val)
				}
				inner := strings.TrimSpace(val[1 : len(val)-1])
				if inner == "" {
					spec.deps[cur] = []string{}
					continue
				}
				for _, part := range strings.Split(inner, ",") {
					if p := strings.TrimSpace(part); p != "" {
						spec.deps[cur] = append(spec.deps[cur], p)
					}
				}
			}
		}
	}
	return spec, nil
}

func matchArchComponent(pkgDir string, components map[string][]string) (string, bool) {
	for comp, patterns := range components {
		for _, pat := range patterns {
			if prefix, ok := strings.CutSuffix(pat, "/**"); ok {
				if pkgDir == prefix || strings.HasPrefix(pkgDir, prefix+"/") {
					return comp, true
				}
			} else if pkgDir == pat {
				return comp, true
			}
		}
	}
	return "", false
}

// scanUnusedArchLintGrants checks that every mayDependOn grant in
// .go-arch-lint.yml is backed by at least one real non-test Go import in tree.
func scanUnusedArchLintGrants(tree fs.FS, modulePrefix, archLintSrc string) ([]string, error) {
	spec, err := parseArchLintSpec(archLintSrc)
	if err != nil {
		return nil, err
	}
	used := map[string]map[string]bool{}
	fset := token.NewFileSet()
	files := 0
	err = fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p != "." && strings.HasPrefix(d.Name(), ".") {
			return fs.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(tree, p)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, p, src, parser.ImportsOnly)
		if err != nil {
			return err
		}
		files++
		srcDir := path.Dir(p)
		srcComp, ok := matchArchComponent(srcDir, spec.components)
		if !ok {
			return fmt.Errorf("%s: package %q is not covered by any .go-arch-lint.yml component", p, srcDir)
		}
		for _, imp := range f.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil || !strings.HasPrefix(impPath, modulePrefix) {
				continue
			}
			dstDir := strings.TrimPrefix(impPath, modulePrefix)
			dstComp, ok := matchArchComponent(dstDir, spec.components)
			if !ok {
				return fmt.Errorf("%s: imported package %q is not covered by any .go-arch-lint.yml component", p, dstDir)
			}
			if used[srcComp] == nil {
				used[srcComp] = map[string]bool{}
			}
			used[srcComp][dstComp] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("arch-lint minimality guard scanned zero Go files")
	}

	var unused []string
	compNames := make([]string, 0, len(spec.deps))
	for comp := range spec.deps {
		compNames = append(compNames, comp)
	}
	slices.Sort(compNames)
	for _, comp := range compNames {
		for _, dep := range spec.deps[comp] {
			if !used[comp][dep] {
				unused = append(unused, fmt.Sprintf("%s -> %s", comp, dep))
			}
		}
	}
	return unused, nil
}

func TestArchLintGrantsAreMinimal(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, ".go-arch-lint.yml"))
	if err != nil {
		t.Fatal(err)
	}
	unused, err := scanUnusedArchLintGrants(os.DirFS(root), "github.com/akleizor/ccmorph/", string(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range unused {
		t.Errorf("unused .go-arch-lint.yml grant %s; remove it to keep dependency rules minimal", edge)
	}

	// Self-test: a minimal spec passes, and adding one unused grant is caught.
	synthetic := fstest.MapFS{
		"leaf/a.go": {Data: []byte("package leaf\n")},
		"util/u.go": {Data: []byte("package util\nimport _ \"example.com/m/leaf\"\n")},
		"shim/s.go": {Data: []byte("package shim\nimport _ \"example.com/m/leaf\"\n")},
	}
	minimalSpec := `version: 3
components:
  leaf:
    in: leaf
  util:
    in: util
  shim:
    in: shim
deps:
  leaf:
    mayDependOn: []
  util:
    mayDependOn: [leaf]
  shim:
    mayDependOn: [leaf]
`
	if got, err := scanUnusedArchLintGrants(synthetic, "example.com/m/", minimalSpec); err != nil || len(got) != 0 {
		t.Fatalf("minimal self-test = (%v, %v), want empty", got, err)
	}
	bloatedSpec := strings.Replace(minimalSpec, "  shim:\n    mayDependOn: [leaf]", "  shim:\n    mayDependOn: [leaf, util]", 1)
	got, err := scanUnusedArchLintGrants(synthetic, "example.com/m/", bloatedSpec)
	if err != nil {
		t.Fatalf("bloated self-test err: %v", err)
	}
	if !slices.Equal(got, []string{"shim -> util"}) {
		t.Fatalf("bloated self-test = %v, want [shim -> util]", got)
	}
}

// scanExportedMutableHooks flags (a) any exported package-level var with a
// func(...) type or initialized to a func literal, and (b) any exported
// package-level func Set*Hooks(...) global hook mutator.
func scanExportedMutableHooks(tree fs.FS) ([]string, error) {
	var findings []string
	files, err := walkNonTestGo(tree, func(_ string, f *ast.File, fset *token.FileSet) {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					isFuncType := false
					if vs.Type != nil {
						_, isFuncType = ast.Unparen(vs.Type).(*ast.FuncType)
					}
					for i, name := range vs.Names {
						if !name.IsExported() {
							continue
						}
						if isFuncType {
							findings = append(findings, fmt.Sprintf("%s: exported mutable hook var %s", fset.PositionFor(name.Pos(), false), name.Name))
							continue
						}
						if i < len(vs.Values) {
							if _, isFuncLit := ast.Unparen(vs.Values[i]).(*ast.FuncLit); isFuncLit {
								findings = append(findings, fmt.Sprintf("%s: exported mutable hook var %s", fset.PositionFor(name.Pos(), false), name.Name))
							}
						}
					}
				}
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.IsExported() && strings.HasPrefix(d.Name.Name, "Set") && strings.HasSuffix(d.Name.Name, "Hooks") {
					findings = append(findings, fmt.Sprintf("%s: exported global hook mutator %s", fset.PositionFor(d.Pos(), false), d.Name.Name))
				}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("exported mutable hooks guard scanned zero Go files")
	}
	return findings, nil
}

func TestNoExportedMutableHooks(t *testing.T) {
	t.Parallel()
	findings, err := scanExportedMutableHooks(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range findings {
		t.Error(msg)
	}

	synthetic := fstest.MapFS{
		"pkg/bad.go": {Data: []byte(`package pkg
var HookA func(int) error
var HookB = func() {}
func SetFooHooks() {}
func SetHooks() {}
`)},
		"pkg/ok.go": {Data: []byte(`package pkg
var internalA func()
var internalB = func() {}
var ExportedVal = "ok"
type S struct{}
func (*S) SetFooHooks() {}
func setFooHooks() {}
`)},
		"pkg/ok_test.go": {Data: []byte(`package pkg
var TestHook func()
func SetTestHooks() {}
`)},
	}
	got, err := scanExportedMutableHooks(synthetic)
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	want := []string{
		"pkg/bad.go:2:5: exported mutable hook var HookA",
		"pkg/bad.go:3:5: exported mutable hook var HookB",
		"pkg/bad.go:4:1: exported global hook mutator SetFooHooks",
		"pkg/bad.go:5:1: exported global hook mutator SetHooks",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("self-test findings = %q, want %q", got, want)
	}
}

func serveMethodCall(expr ast.Expr) (string, bool) {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return "", false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	if sel.Sel.Name == "Serve" || sel.Sel.Name == "ListenAndServe" {
		return sel.Sel.Name, true
	}
	return "", false
}

func isBlankIdent(expr ast.Expr) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && id.Name == "_"
}

// scanDiscardedServeErrors flags any discarded .Serve(...) or .ListenAndServe(...)
// call: bare expression statement, go statement, or assignment to _.
func scanDiscardedServeErrors(tree fs.FS) ([]string, error) {
	var findings []string
	files, err := walkNonTestGo(tree, func(_ string, f *ast.File, fset *token.FileSet) {
		ast.Inspect(f, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.ExprStmt:
				if name, ok := serveMethodCall(stmt.X); ok {
					findings = append(findings, fmt.Sprintf("%s: discarded %s error (bare call)", fset.PositionFor(stmt.Pos(), false), name))
				}
			case *ast.GoStmt:
				if name, ok := serveMethodCall(stmt.Call); ok {
					findings = append(findings, fmt.Sprintf("%s: discarded %s error (bare go statement)", fset.PositionFor(stmt.Pos(), false), name))
				}
			case *ast.AssignStmt:
				for i, rhs := range stmt.Rhs {
					name, ok := serveMethodCall(rhs)
					if !ok {
						continue
					}
					if i < len(stmt.Lhs) && isBlankIdent(stmt.Lhs[i]) {
						findings = append(findings, fmt.Sprintf("%s: discarded %s error (assigned to _)", fset.PositionFor(stmt.Pos(), false), name))
					}
				}
			}
			return true
		})
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("serve error guard scanned zero Go files")
	}
	return findings, nil
}

func TestHTTPServersHandleServeErrors(t *testing.T) {
	t.Parallel()
	findings, err := scanDiscardedServeErrors(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range findings {
		t.Error(msg)
	}

	synthetic := fstest.MapFS{
		"pkg/bad.go": {Data: []byte(`package pkg
import "net/http"
func bad(srv *http.Server) {
	_ = srv.Serve(nil)
	srv.Serve(nil)
	go srv.Serve(nil)
	_ = srv.ListenAndServe()
	srv.ListenAndServe()
	go srv.ListenAndServe()
}
`)},
		"pkg/ok.go": {Data: []byte(`package pkg
import "net/http"
func ok(srv *http.Server, errCh chan error) error {
	go func() { errCh <- srv.Serve(nil) }()
	if err := srv.Serve(nil); err != nil {
		return err
	}
	return srv.ListenAndServe()
}
`)},
		"pkg/ok_test.go": {Data: []byte(`package pkg
import "net/http"
func testBad(srv *http.Server) {
	go srv.Serve(nil)
	_ = srv.ListenAndServe()
}
`)},
	}
	got, err := scanDiscardedServeErrors(synthetic)
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	want := []string{
		"pkg/bad.go:4:2: discarded Serve error (assigned to _)",
		"pkg/bad.go:5:2: discarded Serve error (bare call)",
		"pkg/bad.go:6:2: discarded Serve error (bare go statement)",
		"pkg/bad.go:7:2: discarded ListenAndServe error (assigned to _)",
		"pkg/bad.go:8:2: discarded ListenAndServe error (bare call)",
		"pkg/bad.go:9:2: discarded ListenAndServe error (bare go statement)",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("self-test findings = %q, want %q", got, want)
	}
}
