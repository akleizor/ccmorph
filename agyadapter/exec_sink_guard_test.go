package agyadapter

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// Kind (REVIEW.md): a reader that races os/exec for a child's output.
// exec.Cmd.Stdout and Stderr accept any io.Writer; when that writer is a local
// buffer (bytes.Buffer, strings.Builder), os/exec copies the child's output
// into it from a goroutine that ends only when Wait returns. Reading the buffer
// before that is a data race, and the text can be torn. This guard type-checks
// nothing and runs no child: it reads every non-test .go file of the module and
// fails, by file and line, when a shipped function reads a buffer it assigned
// to a command's Stdout or Stderr before calling Wait (or Run, which waits) in
// that function.
//
// A read is a call of String, Bytes or Len on the buffer's name. A Wait (or
// Run) counts only when it can have run first: one under a defer statement — a
// direct `defer cmd.Wait()` as much as the body of `defer func(){...}()` — runs
// at return, after the body, so it never covers a body read, but a wait inside
// the same deferred function does cover a read there after the call. A Wait
// inside a goroutine is accepted as covering a later read; the copies in this
// tree pair it with a channel receive, which the syntax alone cannot prove.

const execSinkMsg = "reads a buffer before %s.Wait() returns. Cause: %s.%s = &%s at %s hands the buffer to os/exec, which copies the child's output into it until Wait returns; bytes.Buffer and strings.Builder are not safe for concurrent use, so this read can see torn text and go test -race reports a data race. Fix: call %s.Wait() (or %s.Run(), which waits) first and read the buffer only after it returns, in the same function; or guard the buffer with a mutex."

// execSinkFinding is one buffer read that races os/exec's copy.
type execSinkFinding struct {
	Pos    token.Position // the read
	Assign token.Position // where the buffer was handed to the child
	Cmd    string
	Field  string // Stdout or Stderr
	Buffer string
}

func (f execSinkFinding) String() string { return f.Pos.String() }

func (f execSinkFinding) message() string {
	return fmt.Sprintf(execSinkMsg, f.Cmd, f.Cmd, f.Field, f.Buffer, f.Assign, f.Cmd, f.Cmd)
}

// TestExecSinkGuard keeps the stderr/stdout read-after-Wait rule the ACP fix
// depends on: the layer that makes the race unwritable without new gate
// machinery.
func TestExecSinkGuard(t *testing.T) {
	root := ".." // go test starts in the agyadapter package
	if _, err := os.Stat("go.mod"); err == nil {
		root = "."
	}
	findings, err := scanExecSinks(os.DirFS(root))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Errorf("%s: %s", f, f.message())
	}
}

func scanExecSinks(tree fs.FS) ([]execSinkFinding, error) {
	fset := token.NewFileSet()
	var findings []execSinkFinding
	files := 0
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
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				findings = append(findings, execSinkFindings(fset, fn.Body)...)
			}
		}
		return nil
	})
	switch {
	case err != nil:
		return nil, fmt.Errorf("exec sink guard could not scan Go sources: %w", err)
	case files == 0:
		return nil, fmt.Errorf("exec sink guard read no non-test Go source files")
	}
	return findings, nil
}

type execSinkUse struct {
	pos   token.Pos
	cmd   string
	field string
	buf   string
}

type execSinkWait struct {
	pos      token.Pos
	cmd      string
	deferred bool         // the call runs at return (defer cmd.Wait()), not in the body
	deferLit *ast.FuncLit // the deferred function the call sits in, nil for a direct defer or the body
}

type execSinkRead struct {
	pos      token.Pos
	buf      string
	deferLit *ast.FuncLit
}

func execSinkFindings(fset *token.FileSet, body *ast.BlockStmt) (findings []execSinkFinding) {
	var assigns []execSinkUse
	var waits []execSinkWait
	var reads []execSinkRead
	var deferred []*ast.FuncLit
	deferredCalls := map[*ast.CallExpr]bool{}

	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.DeferStmt:
			// Every call under the defer statement runs at return: a direct
			// `defer cmd.Wait()` as much as the body of `defer func(){...}()`.
			ast.Inspect(x.Call, func(m ast.Node) bool {
				if call, ok := m.(*ast.CallExpr); ok {
					deferredCalls[call] = true
				}
				return true
			})
			// Only `defer func(){...}()` makes its body run at return; a
			// literal passed as an argument is not deferred with it.
			if lit, ok := x.Call.Fun.(*ast.FuncLit); ok {
				deferred = append(deferred, lit)
			}
		case *ast.AssignStmt:
			if len(x.Lhs) != len(x.Rhs) {
				return true
			}
			for i := range x.Lhs {
				sel, ok := x.Lhs[i].(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "Stdout" && sel.Sel.Name != "Stderr") {
					continue
				}
				cmd, ok := sel.X.(*ast.Ident)
				if !ok {
					continue
				}
				if buf := execSinkBuffer(x.Rhs[i]); buf != "" {
					assigns = append(assigns, execSinkUse{pos: sel.Pos(), cmd: cmd.Name, field: sel.Sel.Name, buf: buf})
				}
			}
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			name, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			lit := innermostDeferred(deferred, x.Pos(), x.End())
			switch sel.Sel.Name {
			case "Wait", "Run":
				waits = append(waits, execSinkWait{pos: x.Pos(), cmd: name.Name, deferred: deferredCalls[x], deferLit: lit})
			case "String", "Bytes", "Len":
				reads = append(reads, execSinkRead{pos: x.Pos(), buf: name.Name, deferLit: lit})
			}
		}
		return true
	})

	for _, a := range assigns {
		for _, r := range reads {
			if r.buf != a.buf || r.pos <= a.pos || execSinkWaited(waits, a, r) {
				continue
			}
			findings = append(findings, execSinkFinding{
				Pos:    fset.PositionFor(r.pos, false),
				Assign: fset.PositionFor(a.pos, false),
				Cmd:    a.cmd,
				Field:  a.field,
				Buffer: a.buf,
			})
		}
	}
	return findings
}

// execSinkBuffer names the local buffer an assignment hands to the child:
// `&stderr` or `stderr`. Any other writer (a file, a pipe, a custom type) is
// not a buffer this guard can judge.
func execSinkBuffer(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.UnaryExpr:
		if x.Op != token.AND {
			return ""
		}
		if id, ok := x.X.(*ast.Ident); ok {
			return id.Name
		}
	case *ast.Ident:
		return x.Name
	}
	return ""
}

// innermostDeferred is the deferred function literal containing [start, end),
// or nil in the body.
func innermostDeferred(deferred []*ast.FuncLit, start, end token.Pos) *ast.FuncLit {
	var best *ast.FuncLit
	for _, lit := range deferred {
		if lit.Pos() <= start && end <= lit.End() && (best == nil || (lit.Pos() >= best.Pos() && lit.End() <= best.End())) {
			best = lit
		}
	}
	return best
}

// execSinkWaited reports whether a Wait (or Run) on the same command can have
// returned before r. A body read runs before any deferred call, so only a wait
// that runs in the body before it covers it — `defer cmd.Wait()` does not, even
// when written first. A read inside a deferred function runs at return, so every
// body wait has run by then, and a wait in that same deferred function counts
// only before the read. A direct deferred wait is never trusted to cover a
// deferred read: the two deferred calls' LIFO order is not judged here.
func execSinkWaited(waits []execSinkWait, a execSinkUse, r execSinkRead) bool {
	for _, w := range waits {
		if w.cmd != a.cmd {
			continue
		}
		if r.deferLit == nil {
			if !w.deferred && w.pos < r.pos {
				return true
			}
			continue
		}
		if !w.deferred {
			return true
		}
		if w.deferLit != nil && w.deferLit.Pos() <= r.deferLit.Pos() && r.deferLit.End() <= w.deferLit.End() && w.pos < r.pos {
			return true
		}
	}
	return false
}

func TestExecSinkGuardSeesEveryShape(t *testing.T) {
	const header = `package p
import "os/exec"
import "bytes"
import "strings"
`
	for _, tc := range []struct {
		name, src string
	}{
		{"read before wait", header + `func f() {
	cmd := exec.Command("x")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = stderr.String() // want
	_ = cmd.Wait()
}
`},
		{"stdout bytes and len", header + `func f() {
	cmd := exec.Command("x")
	var out strings.Builder
	cmd.Stdout = &out
	_ = out.Bytes() // want
	_ = out.Len() // want
	_ = cmd.Wait()
}
`},
		{"wait first", header + `func f() {
	cmd := exec.Command("x")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = cmd.Wait()
	_ = stderr.String()
}
`},
		{"run first", header + `func f() {
	cmd := exec.Command("x")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = cmd.Run()
	_ = stderr.String()
}
`},
		{"wait in a deferred function before a read there", header + `func f() {
	cmd := exec.Command("x")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	defer func() {
		_ = cmd.Wait()
		_ = stderr.String()
	}()
}
`},
		{"body wait covers a deferred read", header + `func f() {
	cmd := exec.Command("x")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	defer func() { _ = stderr.String() }()
	_ = cmd.Wait()
}
`},
		{"deferred wait does not cover a body read", header + `func f() {
	cmd := exec.Command("x")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	defer func() { _ = cmd.Wait() }()
	_ = stderr.String() // want
}
`},
		{"direct deferred wait does not cover a body read", header + `func f() {
	cmd := exec.Command("x")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	defer cmd.Wait()
	_ = stderr.String() // want
}
`},
		{"direct deferred run does not cover a body read", header + `func f() {
	cmd := exec.Command("x")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	defer cmd.Run()
	_ = stderr.String() // want
}
`},
		{"wait on another command does not cover", header + `func f() {
	cmd := exec.Command("x")
	other := exec.Command("y")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = other.Wait()
	_ = stderr.String() // want
}
`},
		{"multi assignment", header + `func f() {
	cmd := exec.Command("x")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	_ = out.String() // want
	_ = errb.String() // want
	_ = cmd.Run()
}
`},
		{"write is not a read", header + `func f() {
	cmd := exec.Command("x")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_, _ = stderr.WriteString("not a read")
	_ = cmd.Wait()
}
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "p.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			var lines []int
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				for _, finding := range execSinkFindings(fset, fn.Body) {
					lines = append(lines, finding.Pos.Line)
				}
			}
			if want := markedLines(tc.src, "// want"); !slices.Equal(uniqueLines(lines), want) {
				t.Errorf("flagged lines %v, want %v", lines, want)
			}
		})
	}
}

func TestExecSinkGuardScanScope(t *testing.T) {
	const bad = `package p
import "os/exec"
import "bytes"
func f() {
	cmd := exec.Command("x")
	var b bytes.Buffer
	cmd.Stderr = &b
	_ = b.String() // want
	_ = cmd.Wait()
}
`
	tree := fstest.MapFS{
		"p/bad.go":        {Data: []byte(bad)},
		"p/bad_test.go":   {Data: []byte(bad)},
		".scratch/bad.go": {Data: []byte(bad)},
	}
	got, err := scanExecSinks(tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Pos.Filename != "p/bad.go" || got[0].Pos.Line != 8 {
		t.Fatalf("want only p/bad.go:8 flagged, got %v", got)
	}
	delete(tree, "p/bad.go")
	if _, err := scanExecSinks(tree); err == nil || !strings.Contains(err.Error(), "read no non-test Go source files") {
		t.Fatalf("want empty-scan error, got %v", err)
	}
}

func TestExecSinkGuardNamesCauseAndFix(t *testing.T) {
	msg := execSinkFinding{
		Pos: token.Position{Filename: "p.go", Line: 9}, Assign: token.Position{Filename: "p.go", Line: 4},
		Cmd: "cmd", Field: "Stderr", Buffer: "stderr",
	}.message()
	for _, want := range []string{"p.go:4", "os/exec", "race", "Fix: call cmd.Wait()", "mutex"} {
		if !strings.Contains(msg, want) {
			t.Errorf("guard message does not name %q: %s", want, msg)
		}
	}
}

func markedLines(src, marker string) []int {
	var lines []int
	for i, line := range strings.Split(src, "\n") {
		if strings.Contains(line, marker) {
			lines = append(lines, i+1)
		}
	}
	return lines
}

func uniqueLines(lines []int) []int {
	slices.Sort(lines)
	return slices.Compact(lines)
}
