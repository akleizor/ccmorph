package util

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

const psGraceHelperFile = "util/hop.go"
const psGraceMsg = "This decides the ps pipe grace (ErrWaitDelay) or names the ps binary outside psOutput in util/hop.go. A consumer that re-reads the split can discard a flushed process table (#1072) or reap live state on an uncertain scan (#1064). Fix: call psOutput and use its graced result to make only the consumer's own decision."

func TestPsGraceIsDecidedOnlyInPsOutput(t *testing.T) {
	t.Parallel()
	root := ".." // go test starts in the util package
	if _, err := os.Stat("go.mod"); err == nil {
		root = "."
	}
	findings, err := scanPsGrace(os.DirFS(root))
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range findings {
		t.Errorf("%s: %s", pos, psGraceMsg)
	}
}

func scanPsGrace(tree fs.FS) ([]token.Position, error) {
	fset := token.NewFileSet()
	var findings []token.Position
	files, helperFound := 0, false
	err := fs.WalkDir(tree, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != "." && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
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
		positions, trusted := psGraceFindings(path, f)
		helperFound = helperFound || trusted
		for _, pos := range positions {
			findings = append(findings, fset.PositionFor(pos, false))
		}
		return nil
	})
	switch {
	case err != nil:
		return nil, fmt.Errorf("ps grace guard could not scan Go sources: %w", err)
	case files == 0:
		return nil, fmt.Errorf("ps grace guard read no non-test Go source files")
	case !helperFound:
		return nil, fmt.Errorf("%s declares no plain func psOutput with a body. Fix: keep the shared ps read and grace decision there (#1064/#1072)", psGraceHelperFile)
	}
	return findings, nil
}

func psGraceFindings(rel string, f *ast.File) (findings []token.Pos, helperFound bool) {
	var body *ast.BlockStmt
	if rel == psGraceHelperFile {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "psOutput" && fn.Body != nil {
				body = fn.Body
				break
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if block, ok := n.(*ast.BlockStmt); ok && block == body {
			return false // only this subtree, never the declaration or the whole file
		}
		switch x := n.(type) {
		case *ast.Ident:
			// The selector name is itself an Ident, so this catches default,
			// aliased, and dot imports alike, without duplicate findings.
			if x.Name == "ErrWaitDelay" {
				findings = append(findings, x.Pos())
			}
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if s, err := strconv.Unquote(x.Value); err == nil && (s == "ps" || strings.HasSuffix(s, "/ps")) {
					findings = append(findings, x.Pos())
				}
			}
		}
		return true
	})
	return findings, body != nil
}

func TestPsGraceGuardSeesEveryShape(t *testing.T) {
	const header = `package util
import "os/exec"
import "errors"
`
	const helper = `func psOutput() {
	_ = exec.Command("ps")
	_ = errors.Is(nil, exec.ErrWaitDelay)
}
`
	for _, tc := range []struct {
		name, path, src string
		helperFound     bool
	}{
		{"trusted body", psGraceHelperFile, header + helper, true},
		{"same file caller", psGraceHelperFile, header + helper + `func psProcessTable() {
	_ = errors.Is(nil, exec.ErrWaitDelay) // want
	_ = exec.Command("ps") // want
	_ = exec.Command("/bin/ps") // want
	_ = exec.Command(` + "`/bin/ps`" + `) // want
	_ = exec.Command("\x70s") // want
}`, true},
		{"other file helper and caller", "util/stale_gc.go", header + `func psOutput() {
	_ = exec.Command("ps") // want
	_ = errors.Is(nil, exec.ErrWaitDelay) // want
}
func alive() { _ = exec.ErrWaitDelay } // want
`, false},
		{"method", psGraceHelperFile, header + `type T struct{}
func (T) psOutput() { _ = exec.ErrWaitDelay } // want
`, false},
		{"aliased import", "util/stale_gc.go", `package util
import osexec "os/exec"
var _ = osexec.ErrWaitDelay // want
`, false},
		{"dot import", "util/stale_gc.go", `package util
import . "os/exec"
var _ = ErrWaitDelay // want
`, false},
		{"only body exempt", psGraceHelperFile, `package util
func psOutput(_ [len("ps")]byte) {} // want
`, true},
		{"comment only", "util/reach.go", `package util
// ErrWaitDelay and "ps" in a comment are not Go code.
`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, tc.path, tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			positions, helperFound := psGraceFindings(tc.path, f)
			var lines []int
			for _, pos := range positions {
				lines = append(lines, fset.Position(pos).Line)
			}
			if want := markedLines(tc.src, "// want"); !slices.Equal(uniqueLines(lines), want) {
				t.Errorf("flagged lines %v, want %v", lines, want)
			}
			if helperFound != tc.helperFound {
				t.Errorf("helper found = %v, want %v", helperFound, tc.helperFound)
			}
		})
	}
}

func TestPsGraceGuardScanScope(t *testing.T) {
	t.Parallel()
	const forbidden = `package util; var _ = ErrWaitDelay`
	tree := fstest.MapFS{
		psGraceHelperFile:     {Data: []byte(`package util; func psOutput() { _ = ErrWaitDelay }`)},
		"util/hop_test.go":    {Data: []byte(forbidden)},
		".scratch/ignored.go": {Data: []byte(forbidden)},
		"cli/other.go":        {Data: []byte(forbidden)},
	}
	got, err := scanPsGrace(tree)
	if err != nil || len(got) != 1 || got[0].Filename != "cli/other.go" || got[0].Line != 1 {
		t.Fatalf("want only cli/other.go:1 flagged, got %v (error: %v)", got, err)
	}
	delete(tree, psGraceHelperFile)
	if _, err := scanPsGrace(tree); err == nil || !strings.Contains(err.Error(), "declares no plain func psOutput") {
		t.Fatalf("want missing-helper error, got %v", err)
	}
	delete(tree, "cli/other.go")
	if _, err := scanPsGrace(tree); err == nil || !strings.Contains(err.Error(), "read no non-test Go source files") {
		t.Fatalf("want empty-scan error, got %v", err)
	}
}

func TestPsGraceMessageNamesCauseAndFix(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"#1072", "#1064", "Fix: call psOutput"} {
		if !strings.Contains(psGraceMsg, want) {
			t.Errorf("guard message does not name %q: %s", want, psGraceMsg)
		}
	}
}
