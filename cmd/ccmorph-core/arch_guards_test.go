package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"unicode"
	"unicode/utf8"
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

func scanDirectFlock(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(path string, f *ast.File, fset *token.FileSet) {
		if strings.HasPrefix(path, "util/paths/") {
			return
		}
		sysNames, sysDot := importNames(f, "syscall")
		ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
			expr, ok := n.(ast.Expr)
			if !ok || !isPkgCall(expr, sysNames, sysDot, "Flock") {
				return true
			}
			// A selector's member is not an unqualified dot-import reference.
			if parent, ok := stack[len(stack)-1].(*ast.SelectorExpr); ok && parent.Sel == n {
				return true
			}
			findings = append(findings, fset.PositionFor(n.Pos(), false))
			return true
		})
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, fmt.Errorf("flock single-owner guard scanned zero Go files")
	}
	return findings, nil
}

func TestFlockSingleOwner(t *testing.T) {
	t.Parallel()
	findings, err := scanDirectFlock(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: direct syscall.Flock outside util/paths; use paths.FlockFile / paths.FlockContext", pos)
	}

	syn := fstest.MapFS{
		"util/paths/ok.go": {Data: []byte("package paths\nimport \"syscall\"\nfunc f(fd int) { _ = syscall.Flock(fd, 0) }\n")},
		"other/bad.go": {Data: []byte(`package other
import "syscall"
var negFlock = syscall.Flock
func f(fd int) { _ = syscall.Flock(fd, 0) }
`)},
		"other/alias.go": {Data: []byte(`package other
import s "syscall"
var aliasFlock = s.Flock
`)},
		"other/dot.go": {Data: []byte(`package other
import . "syscall"
import example "example.org/other"
var dotFlock = Flock
var unrelated = example.Flock
`)},
		"other/ok_test.go": {Data: []byte("package other\nimport \"syscall\"\nfunc f(fd int) { _ = syscall.Flock(fd, 0) }\n")},
	}
	got, err := scanDirectFlock(syn)
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	want := []string{"other/alias.go:3", "other/bad.go:3", "other/bad.go:4", "other/dot.go:4"}
	var locations []string
	for _, pos := range got {
		locations = append(locations, fmt.Sprintf("%s:%d", pos.Filename, pos.Line))
	}
	if !slices.Equal(locations, want) {
		t.Fatalf("self-test findings = %v, want %v", locations, want)
	}
}

func scanShellQuote(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(path string, f *ast.File, fset *token.FileSet) {
		if strings.HasPrefix(path, "util/paths/") {
			return
		}
		names, dot := importNames(f, "strings")
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 3 || !isPkgCall(ast.Unparen(call.Fun), names, dot, "ReplaceAll") ||
				!isStringLit(ast.Unparen(call.Args[1]), "'") {
				return true
			}
			lit, ok := ast.Unparen(call.Args[2]).(*ast.BasicLit)
			if ok && lit.Kind == token.STRING {
				replacement, err := strconv.Unquote(lit.Value)
				if err == nil && (strings.Contains(replacement, `'\''`) || strings.Contains(replacement, `'"'"'`)) {
					findings = append(findings, fset.PositionFor(call.Pos(), false))
				}
			}
			return true
		})
	})
	if err == nil && files == 0 {
		err = fmt.Errorf("shell quote single-owner guard scanned zero Go files")
	}
	return findings, err
}

func TestShellQuoteSingleOwner(t *testing.T) {
	t.Parallel()
	findings, err := scanShellQuote(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: shell single-quote escaping outside util/paths; use paths.ShellQuote", pos)
	}

	quote := []byte(`package sample
import "strings"
func quote(s string) string { return strings.ReplaceAll(s, "'", "'\\''") }
func shlex(s string) string { return strings.ReplaceAll(s, "'", "'\"'\"'") }
func strip(s string) string { return strings.ReplaceAll(s, "'", "") }
`)
	got, err := scanShellQuote(fstest.MapFS{
		"util/paths/quote.go": {Data: quote},
		"other/quote.go":      {Data: quote},
		"other/quote_test.go": {Data: quote},
	})
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	if len(got) != 2 || got[0].Filename != "other/quote.go" || got[0].Line != 3 || got[1].Line != 4 {
		t.Fatalf("self-test findings = %v, want [other/quote.go:3 other/quote.go:4]", got)
	}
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
// (e.g. in cmd/ccmorph-core/main.go), never via hidden init side effects.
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

func scanEmptyProductionHookVars(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(_ string, f *ast.File, fset *token.FileSet) {
		for _, decl := range f.Decls {
			vars, ok := decl.(*ast.GenDecl)
			if !ok || vars.Tok != token.VAR {
				continue
			}
			for _, spec := range vars.Specs {
				for _, value := range spec.(*ast.ValueSpec).Values {
					if lit, ok := ast.Unparen(value).(*ast.FuncLit); ok && len(lit.Body.List) == 0 {
						findings = append(findings, fset.PositionFor(lit.Pos(), false))
					}
				}
			}
		}
	})
	if err == nil && files == 0 {
		err = fmt.Errorf("empty production hook guard scanned zero Go files")
	}
	return findings, err
}

func TestNoEmptyProductionHookVars(t *testing.T) {
	t.Parallel()
	findings, err := scanEmptyProductionHookVars(os.DirFS(repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: package-level variable initialized to an empty function in production Go code", pos)
	}

	fixture := []byte(`package sample
var hook = func(string) {}
var defaultHook = func(s string) int { return len(s) }
func localOnly() { var hook = func(string) {}; hook("") }
`)
	got, err := scanEmptyProductionHookVars(fstest.MapFS{
		"pkg/hooks.go":      {Data: fixture},
		"pkg/hooks_test.go": {Data: fixture},
	})
	if err != nil {
		t.Fatalf("self-test failed: %v", err)
	}
	if len(got) != 1 || got[0].Filename != "pkg/hooks.go" || got[0].Line != 2 {
		t.Fatalf("self-test findings = %v, want [pkg/hooks.go:2]", got)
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

// walkTypedPackages uses the Go tool's build selection and export data rather
// than reimplementing module resolution, build tags, or the standard importer.
type typedGuardScan func(*token.FileSet, []*ast.File, *types.Package, *types.Info) []string

type typedBuildPkg struct {
	fset  *token.FileSet
	files []*ast.File
	pkg   *types.Package
	info  *types.Info
}

type typedBuild struct {
	targetOS, arch string
	pkgs           []typedBuildPkg
}

var (
	typedBuildsOnce sync.Once
	typedBuildsData []typedBuild
	typedBuildsErr  error
)

func loadTypedBuilds(root string) ([]typedBuild, error) {
	typedBuildsOnce.Do(func() {
		platforms := []string{"darwin/arm64", "linux/arm64", "linux/amd64", "freebsd/arm64"}
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && runtime.GOOS != "freebsd" {
			platforms = append(platforms, runtime.GOOS+"/"+runtime.GOARCH)
		}
		for _, platform := range platforms {
			targetOS, arch, _ := strings.Cut(platform, "/")
			pkgs, err := loadTypedBuild(root, targetOS, arch)
			if err != nil {
				typedBuildsErr = err
				return
			}
			typedBuildsData = append(typedBuildsData, typedBuild{targetOS: targetOS, arch: arch, pkgs: pkgs})
		}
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
				t.Errorf("%s/%s: %s", b.targetOS, b.arch, finding)
			}
		}
	}
}

func loadTypedBuild(root, targetOS, arch string) ([]typedBuildPkg, error) {
	cmd := exec.Command("go", "list", "-deps", "-export", "-json=ImportPath,Dir,GoFiles,Export,DepOnly", "./...")
	cmd.Dir = root
	cmd.Env = append(cmd.Environ(), "GOOS="+targetOS, "GOARCH="+arch, "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("load Go packages for %s/%s: %v\n%s", targetOS, arch, err, stderr.String())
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
			return nil, err
		}
		exports[pkg.ImportPath] = pkg.Export
		if !pkg.DepOnly {
			packages = append(packages, pkg)
		}
	}
	if len(packages) == 0 {
		return nil, fmt.Errorf("typed guards scanned zero Go packages")
	}
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(name string) (io.ReadCloser, error) {
		return os.Open(exports[name])
	})
	out := make([]typedBuildPkg, 0, len(packages))
	for _, listed := range packages {
		dir, err := filepath.Rel(root, listed.Dir)
		if err != nil {
			return nil, err
		}
		var files []*ast.File
		for _, name := range listed.GoFiles {
			name := filepath.Join(dir, name)
			src, err := os.ReadFile(filepath.Join(root, name))
			if err != nil {
				return nil, err
			}
			f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			files = append(files, f)
		}
		info := &types.Info{
			Types:      map[ast.Expr]types.TypeAndValue{},
			Defs:       map[*ast.Ident]types.Object{},
			Uses:       map[*ast.Ident]types.Object{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
		}
		cfg := types.Config{Importer: imp, Sizes: types.SizesFor("gc", arch)}
		pkg, err := cfg.Check(listed.ImportPath, fset, files, info)
		if err != nil {
			return nil, err
		}
		out = append(out, typedBuildPkg{fset: fset, files: files, pkg: pkg, info: info})
	}
	return out, nil
}

func guardTypeCheck(t *testing.T, fset *token.FileSet, cfg types.Config, importPath string, files []*ast.File) (*types.Package, *types.Info) {
	t.Helper()
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	pkg, err := cfg.Check(importPath, fset, files, info)
	if err != nil {
		t.Fatal(err)
	}
	return pkg, info
}

func globalRoot(expr ast.Expr, info *types.Info) *types.Var {
	switch target := ast.Unparen(expr).(type) {
	case *ast.Ident:
		v, ok := info.Uses[target].(*types.Var)
		if ok && v.Pkg() != nil && v.Parent() == v.Pkg().Scope() {
			return v
		}
	case *ast.SelectorExpr:
		if info.Selections[target] == nil {
			return globalRoot(target.Sel, info)
		}
		return globalRoot(target.X, info)
	case *ast.IndexExpr:
		return globalRoot(target.X, info)
	case *ast.StarExpr:
		return globalRoot(target.X, info)
	}
	return nil
}

func writesFunctionField(target ast.Expr, values []ast.Expr, index int, info *types.Info) bool {
	sel, ok := ast.Unparen(target).(*ast.SelectorExpr)
	if !ok || info.Selections[sel] == nil || info.Selections[sel].Kind() != types.FieldVal {
		return false
	}
	if _, ok := info.TypeOf(sel).Underlying().(*types.Signature); ok {
		return true
	}
	if len(values) == 1 {
		if tuple, ok := info.TypeOf(values[0]).(*types.Tuple); ok {
			_, ok := tuple.At(index).Type().Underlying().(*types.Signature)
			return ok
		}
	}
	if index < len(values) {
		_, ok := info.TypeOf(values[index]).Underlying().(*types.Signature)
		return ok
	}
	return false
}

func scanExportedMutableHooks(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	var findings []string
	errType := types.Universe.Lookup("error").Type()
	for _, name := range pkg.Scope().Names() {
		v, ok := pkg.Scope().Lookup(name).(*types.Var)
		if !ok || !v.Exported() || types.Identical(v.Type(), errType) {
			continue
		}
		findings = append(findings, fmt.Sprintf("%s: exported mutable hook var %s (%s)", fset.PositionFor(v.Pos(), false), v.Name(), v.Type()))
	}
	type effects struct {
		writes bool
		calls  []*types.Func
	}
	byFunc := map[*types.Func]effects{}
	var exported []*ast.FuncDecl
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			obj := info.Defs[fn.Name].(*types.Func)
			if obj.Exported() {
				exported = append(exported, fn)
			}
			var e effects
			for node := range ast.Preorder(fn.Body) {
				e.writes = e.writes || mutatesGlobalOrHook(node, obj, info)
				if call, ok := node.(*ast.CallExpr); ok {
					if callee := calleeFunc(call, info); callee != nil && callee.Pkg() == pkg {
						e.calls = append(e.calls, callee.Origin())
					}
				}
			}
			byFunc[obj] = e
		}
	}
	var writes func(*types.Func, map[*types.Func]bool) bool
	writes = func(fn *types.Func, seen map[*types.Func]bool) bool {
		if seen[fn] {
			return false
		}
		seen[fn] = true
		e := byFunc[fn]
		if e.writes {
			return true
		}
		for _, callee := range e.calls {
			if writes(callee, seen) {
				return true
			}
		}
		return false
	}
	for _, fn := range exported {
		if writes(info.Defs[fn.Name].(*types.Func), map[*types.Func]bool{}) {
			pos := fset.PositionFor(fn.Pos(), false)
			findings = append(findings, fmt.Sprintf("%s: exported mutable hook setter %s", pos, fn.Name.Name))
		}
	}
	return findings
}

func isExportedSetter(name string) bool {
	suffix, ok := strings.CutPrefix(name, "Set")
	first, _ := utf8.DecodeRuneInString(suffix)
	return ok && unicode.IsUpper(first)
}

// The guard follows statically resolved same-package calls (including methods,
// generic functions and closures in their bodies). From any exported entry
// point it rejects assignment, increment/decrement, range assignment, the
// named mutator calls, built-in delete/clear, explicit address-taking on
// package variables, and same-package pointer-receiver method calls or method
// values on package variables (including implicit &v), except the specific
// internal writes below. Taking the address of a pure sync primitive and using
// its synchronization methods is not a hook. This is a syntactic guard, not
// alias analysis or dynamic dispatch analysis. Exported variables other than
// error sentinels and SetX methods assigning function-valued fields are also
// rejected.
func mutatesGlobalOrHook(node ast.Node, fn *types.Func, info *types.Info) bool {
	writesGlobal := func(expr ast.Expr) bool {
		v := globalRoot(expr, info)
		return v != nil && !internalStateWrite(fn, v)
	}
	switch stmt := node.(type) {
	case *ast.AssignStmt:
		methodSetter := fn.Signature().Recv() != nil && isExportedSetter(fn.Name())
		for i, target := range stmt.Lhs {
			if writesGlobal(target) || (methodSetter && writesFunctionField(target, stmt.Rhs, i, info)) {
				return true
			}
		}
	case *ast.IncDecStmt:
		return writesGlobal(stmt.X)
	case *ast.RangeStmt:
		return stmt.Tok == token.ASSIGN && (writesGlobal(stmt.Key) || writesGlobal(stmt.Value))
	case *ast.UnaryExpr:
		return stmt.Op == token.AND && globalRoot(stmt.X, info) != nil && !pureSyncPrimitive(info.TypeOf(stmt.X))
	case *ast.SelectorExpr:
		return takesGlobalPointerMethod(stmt, fn, info)
	case *ast.CallExpr:
		return writesGlobal(mutatorTarget(stmt, info)) || callsGlobalPointerMethodExpr(stmt, fn, info)
	}
	return false
}

func isSamePkgPtrMethod(sel *types.Selection, fn *types.Func) bool {
	m, ok := sel.Obj().(*types.Func)
	if !ok || m.Pkg() != fn.Pkg() {
		return false
	}
	recv := m.Signature().Recv()
	if recv == nil {
		return false
	}
	_, isPtr := recv.Type().(*types.Pointer)
	return isPtr
}

func takesGlobalPointerMethod(expr *ast.SelectorExpr, fn *types.Func, info *types.Info) bool {
	sel := info.Selections[expr]
	if sel == nil || sel.Kind() != types.MethodVal || !isSamePkgPtrMethod(sel, fn) {
		return false
	}
	return globalRoot(expr.X, info) != nil && !pureSyncPrimitive(info.TypeOf(expr.X))
}

func callsGlobalPointerMethodExpr(call *ast.CallExpr, fn *types.Func, info *types.Info) bool {
	selExpr, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	sel := info.Selections[selExpr]
	if sel == nil || sel.Kind() != types.MethodExpr || !isSamePkgPtrMethod(sel, fn) {
		return false
	}
	return globalRoot(call.Args[0], info) != nil && !pureSyncPrimitive(info.TypeOf(call.Args[0]))
}

// Reviewed live write exceptions never permit address-taking (explicit or
// implicit via pointer-receiver methods). They are keyed by both writer and
// storage, not by mutator name or type. They cannot suppress a new hook in the
// same function or a write to the same storage from a new function.
func internalStateWrite(fn *types.Func, v *types.Var) bool {
	if fn.Pkg() != v.Pkg() || v.Exported() {
		return false
	}
	pkg, ok := strings.CutPrefix(v.Pkg().Path(), "github.com/akleizor/ccmorph/")
	if !ok {
		return false
	}
	writer := fn.Name()
	if recv := fn.Signature().Recv(); recv != nil {
		writer = types.TypeString(recv.Type(), func(*types.Package) string { return "" }) + "." + writer
	}
	switch pkg + "." + v.Name() {
	// Memos derived from file contents or the current executable.
	case "profile.loginKeychainPaths":
		return writer == "cachedLoginKeychainPath"
	case "util/paths.archiveMemos":
		return writer == "archiveMemoPut"
	case "ctxwindow.catalogueMemo":
		return writer == "readCatalogueModels"
	case "quota.tallyMemo":
		return writer == "archiveObserver.monthTallies" || writer == "rememberMonth"
	case "shim.priceMemo":
		return writer == "*priceBook.readCacheDoc"
	case "shim.dirNames":
		return writer == "refreshNames"
	case "util/bridge.currentCoreFP":
		return writer == "currentCoreFingerprint"
	case "util/bridge.antigravityRewriteREs":
		return writer == "compiledAntigravityRewrites"
	// Process-owned child FD, lock ownership, unique IDs and a signal checkpoint.
	case "adapter.tetherIn":
		return writer == "watchChild"
	case "cli/store.liveFDs":
		return writer == "holdLive" || writer == "ReleaseLive"
	case "cli/store.liveEx":
		return writer == "liveExclusiveLock" || writer == "setupUpgradeLive" || writer == "ReleaseLive"
	case "agentproxy.agentLocks":
		return writer == "lockAgent"
	case "cli/install.installStagingSeq":
		return writer == "installStagingPath"
	case "shim.idCounter":
		return writer == "*Server.uniqueID"
	case "shim.progress":
		return writer == "flushTranscriptResponses"
	}
	return false
}

func pureSyncPrimitive(typ types.Type) bool {
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "sync" {
		return false
	}
	switch named.Obj().Name() {
	case "Mutex", "RWMutex", "Once", "WaitGroup", "Cond":
		return true
	}
	return false
}

func mutatorTarget(call *ast.CallExpr, info *types.Info) ast.Expr {
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		if b, ok := info.Uses[fun].(*types.Builtin); ok && (b.Name() == "delete" || b.Name() == "clear") {
			return call.Args[0]
		}
	case *ast.SelectorExpr:
		sel := info.Selections[fun]
		if sel == nil || sel.Kind() == types.FieldVal {
			return nil
		}
		var recv ast.Expr = fun.X
		if sel.Kind() == types.MethodExpr {
			recv = call.Args[0]
		}
		switch sel.Obj().Name() {
		case "Store", "Swap", "CompareAndSwap", "Delete", "Clear", "Add", "Set", "Reset", "Put", "LoadOrStore", "LoadAndDelete", "CompareAndDelete":
			if !pureSyncPrimitive(info.TypeOf(recv)) {
				return recv
			}
		}
	}
	return nil
}

func typedGuardFixture(t *testing.T, tree fs.FS, imp types.Importer, scan typedGuardScan) []string {
	t.Helper()
	var files []*ast.File
	var fset *token.FileSet
	_, err := walkNonTestGo(tree, func(_ string, f *ast.File, set *token.FileSet) {
		files = append(files, f)
		fset = set
	})
	if err != nil {
		t.Fatal(err)
	}
	pkg, info := guardTypeCheck(t, fset, types.Config{Importer: imp}, "example.com/fixture", files)
	return scan(fset, files, pkg, info)
}

func TestNoExportedMutableHooks(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanExportedMutableHooks)

	synthetic := fstest.MapFS{
		"pkg/bad.go": {Data: []byte(`package pkg
import "time"
var Now = time.Now
type Hook func()
var H Hook
var Hooks = map[string]func(){}
var Label = "x"
var Keys = []string{"a"}
var probeTimeout time.Duration
var globalV int
var pkgHook func()
func SetProbeTimeout(d time.Duration) { probeTimeout = d }
func RegisterHook(fn func()) { pkgHook = fn }
type S struct { fn func(); value any }
func (s *S) SetGlobal(v int) { globalV = v }
func (s *S) SetStartInst(fn func()) { s.fn = fn }
func (s *S) SetGatewayHooks(fn Hook) { s.value = fn }
`)},
		"pkg/mutators.go": {Data: []byte(`package pkg
import ("sync"; "sync/atomic")
var hook atomic.Pointer[func()]
func SetAtomic(f func()) { hook.Store(&f) }
var m sync.Map
func SetMap(k, v any) { m.Store(k, v) }
var tbl = map[string]func(){}
func DropHook(k string) { delete(tbl, k) }
func WipeHooks() { clear(tbl) }
var aliasHook func()
func AliasHook(f func()) { p := &aliasHook; *p = f }
var privateHook func()
func setHook(f func()) { privateHook = f }
func PublicSet(f func()) { setHook(f) }
func (s *S) PublicMethod(f func()) { s.privateMethod(f) }
func (s *S) privateMethod(f func()) { setHook(f) }
type reg struct { fn func() }
func (r *reg) add(f func()) { r.fn = f }
var g reg
var gp = &reg{}
func RegisterImplicitAddr(f func()) { g.add(f) }
func RegisterPtrGlobal(f func()) { gp.add(f) }
func RegisterMethodVal(f func()) { fn := g.add; fn(f) }
func RegisterMethodExpr(f func()) { (*reg).add(gp, f) }
var once sync.Once
var workers sync.WaitGroup
func SyncOnly() { (&once).Do(func() {}); workers.Add(1); workers.Done() }
`)},
		"pkg/ok.go": {Data: []byte(`package pkg
var Err error
const ConstLabel = "x"
func KeysCopy() []string { return []string{"a"} }
func SetNothing() { probeTimeout := 1; _ = probeTimeout }
func (s *S) SetValue(v string) { s.value = v }
`)},
		"pkg/ok_test.go": {Data: []byte(`package pkg
var TestHook func()
`)},
	}
	got := typedGuardFixture(t, synthetic, importer.ForCompiler(token.NewFileSet(), "source", nil), scanExportedMutableHooks)
	want := []string{
		"pkg/bad.go:5:5: exported mutable hook var H (example.com/fixture.Hook)",
		"pkg/bad.go:6:5: exported mutable hook var Hooks (map[string]func())",
		"pkg/bad.go:8:5: exported mutable hook var Keys ([]string)",
		"pkg/bad.go:7:5: exported mutable hook var Label (string)",
		"pkg/bad.go:3:5: exported mutable hook var Now (func() time.Time)",
		"pkg/bad.go:12:1: exported mutable hook setter SetProbeTimeout",
		"pkg/bad.go:13:1: exported mutable hook setter RegisterHook",
		"pkg/bad.go:15:1: exported mutable hook setter SetGlobal",
		"pkg/bad.go:16:1: exported mutable hook setter SetStartInst",
		"pkg/bad.go:17:1: exported mutable hook setter SetGatewayHooks",
		"pkg/mutators.go:4:1: exported mutable hook setter SetAtomic",
		"pkg/mutators.go:6:1: exported mutable hook setter SetMap",
		"pkg/mutators.go:8:1: exported mutable hook setter DropHook",
		"pkg/mutators.go:9:1: exported mutable hook setter WipeHooks",
		"pkg/mutators.go:11:1: exported mutable hook setter AliasHook",
		"pkg/mutators.go:14:1: exported mutable hook setter PublicSet",
		"pkg/mutators.go:15:1: exported mutable hook setter PublicMethod",
		"pkg/mutators.go:21:1: exported mutable hook setter RegisterImplicitAddr",
		"pkg/mutators.go:22:1: exported mutable hook setter RegisterPtrGlobal",
		"pkg/mutators.go:23:1: exported mutable hook setter RegisterMethodVal",
		"pkg/mutators.go:24:1: exported mutable hook setter RegisterMethodExpr",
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

type httpFlowNode struct {
	pos token.Pos
	obj types.Object
}

func (n httpFlowNode) valid() bool { return n.pos != 0 || n.obj != nil }

var httpShutdownSink = httpFlowNode{pos: -1}

type httpServerOrigin struct {
	pos  token.Pos
	node httpFlowNode
}

type httpServerShutdownCall struct {
	pos  token.Pos
	fn   ast.Node
	recv httpFlowNode
	ctx  ast.Expr
}

type httpServerCloseCall struct {
	pos      token.Pos
	recv     httpFlowNode
	deferred bool
}

type httpServerFlow struct {
	fset       *token.FileSet
	pkg        *types.Package
	info       *types.Info
	edges      map[httpFlowNode][]httpFlowNode
	params     map[*types.Func][]*types.Var
	literals   []httpServerOrigin
	serveSites []httpServerOrigin
	shutdowns  []httpServerShutdownCall
	closes     map[ast.Node][]httpServerCloseCall
	ctxSources map[*types.Var][]ast.Expr
	ctxReturns map[*types.Func][]ast.Expr
	findings   []string
}

func (g *httpServerFlow) addEdge(src, dst httpFlowNode) {
	if !src.valid() || !dst.valid() || src == dst {
		return
	}
	g.edges[src] = append(g.edges[src], dst)
}

func (g *httpServerFlow) nodeOf(expr ast.Expr) httpFlowNode {
	for {
		expr = ast.Unparen(expr)
		u, ok := expr.(*ast.UnaryExpr)
		if !ok || (u.Op != token.AND && u.Op != token.ARROW) {
			break
		}
		expr = u.X
	}
	switch e := expr.(type) {
	case *ast.CompositeLit:
		if isHTTPServer(g.info.TypeOf(e)) {
			return httpFlowNode{pos: e.Pos()}
		}
	case *ast.Ident:
		if e.Name != "_" {
			if obj := g.info.ObjectOf(e); obj != nil {
				return httpFlowNode{obj: obj}
			}
		}
	case *ast.SelectorExpr:
		if sel := g.info.Selections[e]; sel != nil {
			return httpFlowNode{obj: sel.Obj()}
		}
		if obj := g.info.Uses[e.Sel]; obj != nil {
			return httpFlowNode{obj: obj}
		}
	case *ast.IndexExpr:
		return g.nodeOf(e.X)
	case *ast.CallExpr:
		if isHTTPServerNew(e, g.info) {
			return httpFlowNode{pos: e.Pos()}
		}
		if fn := calleeFunc(e, g.info); fn != nil && fn.Pkg() == g.pkg {
			return httpFlowNode{obj: fn}
		}
	}
	return httpFlowNode{}
}

func calleeFunc(call *ast.CallExpr, info *types.Info) *types.Func {
	funExpr := ast.Unparen(call.Fun)
	switch e := funExpr.(type) {
	case *ast.IndexExpr:
		funExpr = ast.Unparen(e.X)
	case *ast.IndexListExpr:
		funExpr = ast.Unparen(e.X)
	}
	switch fun := funExpr.(type) {
	case *ast.Ident:
		fn, _ := info.Uses[fun].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		if sel := info.Selections[fun]; sel != nil {
			fn, _ := sel.Obj().(*types.Func)
			return fn
		}
		fn, _ := info.Uses[fun.Sel].(*types.Func)
		return fn
	}
	return nil
}

func isHTTPServer(typ types.Type) bool {
	if typ == nil {
		return false
	}
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Name() == "Server" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "net/http"
}

func containsHTTPServer(typ types.Type) bool {
	if typ == nil {
		return false
	}
	if isHTTPServer(typ) {
		return true
	}
	switch t := types.Unalias(typ).(type) {
	case *types.Pointer:
		return containsHTTPServer(t.Elem())
	case *types.Slice:
		return containsHTTPServer(t.Elem())
	case *types.Array:
		return containsHTTPServer(t.Elem())
	case *types.Chan:
		return containsHTTPServer(t.Elem())
	case *types.Map:
		return containsHTTPServer(t.Key()) || containsHTTPServer(t.Elem())
	case *types.Tuple:
		for i := range t.Len() {
			if containsHTTPServer(t.At(i).Type()) {
				return true
			}
		}
	case *types.Named:
		if _, isStruct := t.Underlying().(*types.Struct); !isStruct {
			return containsHTTPServer(t.Underlying())
		}
	}
	return false
}

func isContextType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Name() == "Context" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context"
}

func (g *httpServerFlow) collectFuncDecls(files []*ast.File) {
	for _, f := range files {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			fnObj, ok := g.info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			var params []*types.Var
			if fd.Type.Params != nil {
				for _, field := range fd.Type.Params.List {
					if len(field.Names) == 0 {
						params = append(params, nil)
						continue
					}
					for _, name := range field.Names {
						v, _ := g.info.Defs[name].(*types.Var)
						params = append(params, v)
					}
				}
			}
			g.params[fnObj] = params
		}
	}
}

func (g *httpServerFlow) recordAssign(lhs, rhs ast.Expr) {
	if idx, ok := ast.Unparen(lhs).(*ast.IndexExpr); ok {
		if containsHTTPServer(g.info.TypeOf(idx.Index)) {
			g.addEdge(g.nodeOf(idx.Index), g.nodeOf(idx.X))
		}
		if containsHTTPServer(g.info.TypeOf(rhs)) {
			g.addEdge(g.nodeOf(rhs), g.nodeOf(idx.X))
		}
		return
	}
	if isContextType(g.info.TypeOf(lhs)) {
		if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && id.Name != "_" {
			if v, ok := g.info.ObjectOf(id).(*types.Var); ok {
				g.ctxSources[v] = append(g.ctxSources[v], rhs)
			}
		}
	}
	if containsHTTPServer(g.info.TypeOf(lhs)) {
		dst := g.nodeOf(lhs)
		if call, ok := ast.Unparen(rhs).(*ast.CallExpr); ok && isBuiltinAppend(call, g.info) {
			for _, arg := range call.Args {
				if containsHTTPServer(g.info.TypeOf(arg)) {
					g.addEdge(g.nodeOf(arg), dst)
				}
			}
			return
		}
		g.addEdge(g.nodeOf(rhs), dst)
	}
}

func isBuiltinAppend(call *ast.CallExpr, info *types.Info) bool {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return false
	}
	b, ok := info.Uses[id].(*types.Builtin)
	return ok && b.Name() == "append"
}

func servesHTTP(name string) bool {
	switch name {
	case "ListenAndServe", "ListenAndServeTLS", "Serve", "ServeTLS":
		return true
	}
	return false
}

func (g *httpServerFlow) recordHTTPUse(id *ast.Ident, parent ast.Node) {
	fn, ok := g.info.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "net/http" || fn.Signature().Recv() != nil || !servesHTTP(fn.Name()) {
		return
	}
	pos := id.Pos()
	if sel, ok := parent.(*ast.SelectorExpr); ok && sel.Sel == id {
		pos = sel.Pos()
	}
	g.findings = append(g.findings, fmt.Sprintf("%s: package-level http.%s has no bounded Shutdown; construct an http.Server and call Shutdown with a deadline", g.fset.PositionFor(pos, false), fn.Name()))
}

func (g *httpServerFlow) recordServeSelection(sel *ast.SelectorExpr, parent ast.Node) {
	selection := g.info.Selections[sel]
	if selection == nil || !servesHTTP(sel.Sel.Name) {
		return
	}
	fn, ok := selection.Obj().(*types.Func)
	if !ok || !isHTTPServer(fn.Signature().Recv().Type()) {
		return
	}
	var recv httpFlowNode
	if selection.Kind() == types.MethodVal {
		recv = g.nodeOf(sel.X)
	} else if call, ok := parent.(*ast.CallExpr); ok && ast.Unparen(call.Fun) == sel {
		recv = g.nodeOf(call.Args[0])
	}
	g.serveSites = append(g.serveSites, httpServerOrigin{pos: sel.Pos(), node: recv})
}

func isHTTPServerNew(call *ast.CallExpr, info *types.Info) bool {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	return ok && info.Uses[id] == types.Universe.Lookup("new") && isHTTPServer(info.TypeOf(call))
}

func (g *httpServerFlow) recordCall(call *ast.CallExpr, scope, parent ast.Node) {
	if isHTTPServerNew(call, g.info) {
		node := g.nodeOf(call)
		g.literals = append(g.literals, httpServerOrigin{pos: call.Pos(), node: node})
		g.addEdge(g.nodeOf(call.Args[0]), node)
		return
	}
	fn := calleeFunc(call, g.info)
	if fn == nil {
		return
	}
	if fn.Signature().Recv() != nil && isHTTPServer(fn.Signature().Recv().Type()) {
		g.recordServerCall(call, fn.Name(), scope, parent)
		return
	}
	params, ok := g.params[fn]
	if !ok {
		return
	}
	variadic := fn.Signature().Variadic()
	for i, arg := range call.Args {
		pIdx := i
		if pIdx >= len(params) {
			if variadic && len(params) > 0 {
				pIdx = len(params) - 1
			} else {
				break
			}
		}
		p := params[pIdx]
		if p == nil {
			continue
		}
		if containsHTTPServer(g.info.TypeOf(arg)) {
			g.addEdge(g.nodeOf(arg), httpFlowNode{obj: p})
		}
		if isContextType(p.Type()) {
			g.ctxSources[p] = append(g.ctxSources[p], arg)
		}
	}
}

func (g *httpServerFlow) recordServerCall(call *ast.CallExpr, method string, scope, parent ast.Node) {
	sel := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	recv, args := g.nodeOf(sel.X), call.Args
	if g.info.Selections[sel].Kind() == types.MethodExpr {
		recv, args = g.nodeOf(args[0]), args[1:]
	}
	switch method {
	case "Shutdown":
		g.addEdge(recv, httpShutdownSink)
		g.shutdowns = append(g.shutdowns, httpServerShutdownCall{pos: call.Pos(), fn: scope, recv: recv, ctx: args[0]})
	case "Close":
		if scope != nil {
			deferStmt, ok := parent.(*ast.DeferStmt)
			g.closes[scope] = append(g.closes[scope], httpServerCloseCall{
				pos: call.Pos(), recv: recv, deferred: ok && deferStmt.Call == call,
			})
		}
	}
}

func (g *httpServerFlow) recordCompositeLit(lit *ast.CompositeLit) {
	typ := g.info.TypeOf(lit)
	if isHTTPServer(typ) {
		g.literals = append(g.literals, httpServerOrigin{
			pos:  lit.Pos(),
			node: httpFlowNode{pos: lit.Pos()},
		})
		return
	}
	if typ == nil {
		return
	}
	st, ok := types.Unalias(typ).Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok {
				if fieldObj := g.info.Uses[id]; fieldObj != nil && containsHTTPServer(g.info.TypeOf(kv.Value)) {
					g.addEdge(g.nodeOf(kv.Value), httpFlowNode{obj: fieldObj})
				}
			}
			continue
		}
		if i < st.NumFields() && containsHTTPServer(g.info.TypeOf(elt)) {
			g.addEdge(g.nodeOf(elt), httpFlowNode{obj: st.Field(i)})
		}
	}
}

func (g *httpServerFlow) walkNode(node ast.Node, curFn *ast.FuncDecl, curFnObj *types.Func) {
	ast.PreorderStack(node, nil, func(n ast.Node, stack []ast.Node) bool {
		var parent ast.Node
		for i := len(stack) - 1; i >= 0; i-- {
			if _, paren := stack[i].(*ast.ParenExpr); !paren {
				parent = stack[i]
				break
			}
		}
		switch s := n.(type) {
		case *ast.Ident:
			g.recordHTTPUse(s, parent)
		case *ast.SelectorExpr:
			g.recordServeSelection(s, parent)
		case *ast.CompositeLit:
			g.recordCompositeLit(s)
		case *ast.AssignStmt:
			if len(s.Rhs) == 1 && len(s.Lhs) > 1 {
				for _, l := range s.Lhs {
					g.recordAssign(l, s.Rhs[0])
				}
			} else {
				for i := 0; i < len(s.Lhs) && i < len(s.Rhs); i++ {
					g.recordAssign(s.Lhs[i], s.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			if len(s.Values) == 1 && len(s.Names) > 1 {
				for _, name := range s.Names {
					g.recordAssign(name, s.Values[0])
				}
			} else {
				for i := 0; i < len(s.Names) && i < len(s.Values); i++ {
					g.recordAssign(s.Names[i], s.Values[i])
				}
			}
		case *ast.RangeStmt:
			if containsHTTPServer(g.info.TypeOf(s.X)) {
				src := g.nodeOf(s.X)
				if s.Key != nil && containsHTTPServer(g.info.TypeOf(s.Key)) {
					g.addEdge(src, g.nodeOf(s.Key))
				}
				if s.Value != nil && containsHTTPServer(g.info.TypeOf(s.Value)) {
					g.addEdge(src, g.nodeOf(s.Value))
				}
			}
		case *ast.SendStmt:
			if containsHTTPServer(g.info.TypeOf(s.Value)) {
				g.addEdge(g.nodeOf(s.Value), g.nodeOf(s.Chan))
			}
		case *ast.ReturnStmt:
			if curFnObj != nil {
				for _, res := range s.Results {
					if containsHTTPServer(g.info.TypeOf(res)) {
						g.addEdge(g.nodeOf(res), httpFlowNode{obj: curFnObj})
					}
					if isContextType(g.info.TypeOf(res)) {
						g.ctxReturns[curFnObj] = append(g.ctxReturns[curFnObj], res)
					}
				}
			}
		case *ast.CallExpr:
			var scope ast.Node
			if curFn != nil {
				scope = curFn
			}
			for i := len(stack) - 1; i >= 0; i-- {
				if fn, ok := stack[i].(*ast.FuncLit); ok {
					scope = fn
					break
				}
			}
			g.recordCall(s, scope, parent)
		}
		return true
	})
}

func (g *httpServerFlow) reachableFrom(start httpFlowNode) map[httpFlowNode]bool {
	seen := map[httpFlowNode]bool{}
	if !start.valid() {
		return seen
	}
	queue := []httpFlowNode{start}
	seen[start] = true
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range g.edges[cur] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return seen
}

func (g *httpServerFlow) isBoundedCtx(expr ast.Expr, visiting map[types.Object]bool) bool {
	if expr == nil {
		return false
	}
	expr = ast.Unparen(expr)
	switch e := expr.(type) {
	case *ast.CallExpr:
		fn := calleeFunc(e, g.info)
		if fn == nil {
			return false
		}
		if fn.Pkg() != nil && fn.Pkg().Path() == "context" {
			switch fn.Name() {
			case "WithTimeout", "WithDeadline", "WithTimeoutCause", "WithDeadlineCause":
				return true
			case "WithCancel", "WithCancelCause", "WithValue":
				return len(e.Args) > 0 && g.isBoundedCtx(e.Args[0], visiting)
			default:
				return false
			}
		}
		if fn.Pkg() == g.pkg {
			if visiting[fn] {
				return false
			}
			rets := g.ctxReturns[fn]
			if len(rets) == 0 {
				return false
			}
			visiting[fn] = true
			defer delete(visiting, fn)
			for _, r := range rets {
				if !g.isBoundedCtx(r, visiting) {
					return false
				}
			}
			return true
		}
		return false
	case *ast.Ident:
		v, ok := g.info.ObjectOf(e).(*types.Var)
		if !ok || visiting[v] {
			return false
		}
		sources := g.ctxSources[v]
		if len(sources) == 0 {
			return false
		}
		visiting[v] = true
		defer delete(visiting, v)
		for _, src := range sources {
			if !g.isBoundedCtx(src, visiting) {
				return false
			}
		}
		return true
	}
	return false
}

func (g *httpServerFlow) hasCloseFallback(sd httpServerShutdownCall) bool {
	reachable := g.reachableFrom(sd.recv)
	for _, close := range g.closes[sd.fn] {
		if (close.deferred || close.pos > sd.pos) && reachable[close.recv] {
			return true
		}
	}
	return false
}

// scanMissingHTTPShutdown rejects all references to net/http's package-level
// serving functions. Each Server allocation and serving method selection must
// reach Shutdown along its receiver's value flow. Shutdown must use a timeout
// or deadline and share a function body with a later or deferred Close on the
// same server. This is a source-order check, not a control-flow proof.
func scanMissingHTTPShutdown(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	g := &httpServerFlow{
		fset:       fset,
		pkg:        pkg,
		info:       info,
		edges:      map[httpFlowNode][]httpFlowNode{},
		params:     map[*types.Func][]*types.Var{},
		closes:     map[ast.Node][]httpServerCloseCall{},
		ctxSources: map[*types.Var][]ast.Expr{},
		ctxReturns: map[*types.Func][]ast.Expr{},
	}
	g.collectFuncDecls(files)
	for _, f := range files {
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok {
				fnObj, _ := info.Defs[fd.Name].(*types.Func)
				g.walkNode(fd, fd, fnObj)
				continue
			}
			g.walkNode(decl, nil, nil)
		}
	}

	coveredByLiteral := map[httpFlowNode]bool{}
	for _, lit := range g.literals {
		reach := g.reachableFrom(lit.node)
		for n := range reach {
			coveredByLiteral[n] = true
		}
		if !reach[httpShutdownSink] {
			g.findings = append(g.findings, fmt.Sprintf("%s: http.Server never reaches Shutdown", fset.PositionFor(lit.pos, false)))
		}
	}
	for _, site := range g.serveSites {
		if coveredByLiteral[site.node] {
			continue
		}
		if !g.reachableFrom(site.node)[httpShutdownSink] {
			g.findings = append(g.findings, fmt.Sprintf("%s: served http.Server never reaches Shutdown", fset.PositionFor(site.pos, false)))
		}
	}
	for _, sd := range g.shutdowns {
		if !g.isBoundedCtx(sd.ctx, map[types.Object]bool{}) {
			g.findings = append(g.findings, fmt.Sprintf("%s: http.Server.Shutdown context is not bounded by context.WithTimeout or context.WithDeadline", fset.PositionFor(sd.pos, false)))
		}
		if !g.hasCloseFallback(sd) {
			g.findings = append(g.findings, fmt.Sprintf("%s: http.Server.Shutdown missing Close() fallback in same function", fset.PositionFor(sd.pos, false)))
		}
	}
	return g.findings
}

func TestHTTPServersUseBoundedShutdown(t *testing.T) {
	t.Parallel()
	walkTypedPackages(t, scanMissingHTTPShutdown)

	const cleanServer = `package sample
import ("context"; "net/http"; "time")
func run() {
	s := &http.Server{}
	_ = s.Serve(nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}
}
`
	const testOnlyShutdown = `package sample
import ("context"; "net/http"; "time")
func stop(s *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}
}
`
	imp := importer.ForCompiler(token.NewFileSet(), "source", nil)
	for _, tc := range []struct {
		name, server, extra string
		want                []string
	}{
		{
			name: "bare http.ListenAndServe rejected",
			server: `package sample
import "net/http"
func run() error { return http.ListenAndServe(":8080", nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:27: package-level http.ListenAndServe has no bounded Shutdown; construct an http.Server and call Shutdown with a deadline"},
		},
		{
			name: "indirect package-level Serve rejected",
			server: `package sample
import "net/http"
func run() { f := http.ListenAndServe; _ = f(":0", nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:19: package-level http.ListenAndServe has no bounded Shutdown; construct an http.Server and call Shutdown with a deadline"},
		},
		{
			name: "new server with Serve method value rejected",
			server: `package sample
import "net/http"
func run() { s := new(http.Server); f := s.Serve; _ = f(nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:19: http.Server never reaches Shutdown"},
		},
		{
			name: "Serve method value on a supplied server rejected",
			server: `package sample
import "net/http"
func run(s *http.Server) { f := s.Serve; _ = f(nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:33: served http.Server never reaches Shutdown"},
		},
		{
			name: "close only server rejected",
			server: `package sample
import httpalias "net/http"
func run() {
	s := &httpalias.Server{}
	_ = s.Serve(nil)
	_ = s.Close()
}
`,
			extra: "package sample",
			want:  []string{"sample/server.go:4:8: http.Server never reaches Shutdown"},
		},
		{
			name:   "second http.Server without Shutdown rejected",
			server: cleanServer,
			extra: `package sample
import "net/http"
func runSecond() {
	s2 := &http.Server{}
	_ = s2.Serve(nil)
	_ = s2.Close()
}
`,
			want: []string{"sample/extra.go:4:9: http.Server never reaches Shutdown"},
		},
		{
			name: "unbounded context.Background in Shutdown rejected",
			server: `package sample
import ("context"; "net/http")
func run() {
	s := &http.Server{}
	_ = s.Serve(nil)
	if err := s.Shutdown(context.Background()); err != nil {
		_ = s.Close()
	}
}
`,
			extra: "package sample",
			want:  []string{"sample/server.go:6:12: http.Server.Shutdown context is not bounded by context.WithTimeout or context.WithDeadline"},
		},
		{
			name: "bounded Shutdown without Close fallback rejected",
			server: `package sample
import ("context"; "net/http"; "time")
func run() {
	s := &http.Server{}
	_ = s.Serve(nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = s.Shutdown(ctx)
}
`,
			extra: "package sample",
			want:  []string{"sample/server.go:8:6: http.Server.Shutdown missing Close() fallback in same function"},
		},
		{
			name: "Close before Shutdown rejected",
			server: strings.Replace(cleanServer, `if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}`, `s.Close(); _ = s.Shutdown(ctx)`, 1),
			extra: "package sample",
			want:  []string{"sample/server.go:8:17: http.Server.Shutdown missing Close() fallback in same function"},
		},
		{
			name: "new server with method value and deferred Close passes",
			server: strings.NewReplacer("&http.Server{}", "new(http.Server)", "_ = s.Serve(nil)", "f := s.Serve; _ = f(nil)", `if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}`, `defer s.Close(); _ = s.Shutdown(ctx)`).Replace(cleanServer),
			extra: "package sample",
		},
		{
			name: "imported server with no literal rejected",
			server: `package sample
import "net/http"
func run(s *http.Server) error { return s.Serve(nil) }
`,
			extra: "package sample",
			want:  []string{"sample/server.go:3:41: served http.Server never reaches Shutdown"},
		},
		{
			name: "unrelated shutdown does not count",
			server: `package sample
import httpalias "net/http"
func run() {
	s := &httpalias.Server{}
	_ = s.Serve(nil)
	_ = s.Close()
}
`,
			extra: `package sample
type other struct{}
func (other) Shutdown() {}
func stop() { other{}.Shutdown() }
`,
			want: []string{"sample/server.go:4:8: http.Server never reaches Shutdown"},
		},
		{
			name:   "clean bounded Shutdown with Close fallback passes",
			server: cleanServer,
			extra:  "package sample",
			want:   nil,
		},
		{
			name: "bounded helper Shutdown across files passes",
			server: `package sample
import "net/http"
func run() {
	s := &http.Server{}
	_ = s.Serve(nil)
	stopHelper(s)
}
`,
			extra: `package sample
import ("context"; "net/http"; "time")
func stopHelper(s *http.Server) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Second))
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}
}
`,
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := fstest.MapFS{
				"sample/server.go":        {Data: []byte(tc.server)},
				"sample/extra.go":         {Data: []byte(tc.extra)},
				"sample/shutdown_test.go": {Data: []byte(testOnlyShutdown)},
			}
			if got := typedGuardFixture(t, tree, imp, scanMissingHTTPShutdown); !slices.Equal(got, tc.want) {
				t.Errorf("findings = %q, want %q", got, tc.want)
			}
		})
	}
}
