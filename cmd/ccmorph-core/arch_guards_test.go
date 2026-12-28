package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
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
// settingscompose/. agyadapter/auth.go is exempt for antigravity-cli's own settings.json.
func scanSettingsFileNames(tree fs.FS) ([]token.Position, error) {
	var findings []token.Position
	files, err := walkNonTestGo(tree, func(path string, f *ast.File, fset *token.FileSet) {
		if strings.HasPrefix(path, "settingscompose/") || path == "agyadapter/auth.go" {
			return
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err == nil && ownedSettingsFiles[s] {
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
	if len(got) != 1 || got[0].Filename != "pkg/bad.go" {
		t.Fatalf("self-test findings = %v, want [pkg/bad.go]", got)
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
