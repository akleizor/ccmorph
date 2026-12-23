package cli

// Focused unit tests for the session-transcript and foreign-thinking
// sanitization unit moved from run.go to run_session.go (GH-1691): the file
// placement of the moved unit, and direct verification of
// sanitizeForeignThinkingJSONL, stripForeignThinkingLine and underAny.

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// movedDecls are the declarations the GH-1691 extraction moved from run.go to
// run_session.go. Methods carry their receiver type as a prefix because
// run.go keeps many other launcher methods.
var movedDecls = []string{
	"readEndedSession", "readEndedTranscript", "transcriptStore", "resolveExisting",
	"underAny", "launcher.resumeHint", "launcher.sessionFile", "launcher.resumeModel",
	"launcher.resumePermissionMode", "launcher.carrySession",
	"launcher.sanitizeForeignThinkingFor", "launcher.carrySessionFor",
	"sanitizeForeignThinkingJSONL", "stripForeignThinkingLine",
}

// fileTopLevel parses one source file of this package and returns its top-level
// function/method names (methods keyed as "Recv.name"), or an error when the
// file cannot be parsed — before the move that is run_session.go not existing.
func fileTopLevel(path string) (funcs map[string]bool, exported []string, err error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, nil, err
	}
	funcs = map[string]bool{}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) == 1 {
				rt := d.Recv.List[0].Type
				if star, ok := rt.(*ast.StarExpr); ok {
					rt = star.X
				}
				if id, ok := rt.(*ast.Ident); ok {
					name = id.Name + "." + name
				}
			}
			funcs[name] = true
			if d.Name.IsExported() {
				exported = append(exported, name)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				var names []*ast.Ident
				switch s := spec.(type) {
				case *ast.ValueSpec:
					names = s.Names
				case *ast.TypeSpec:
					names = []*ast.Ident{s.Name}
				}
				for _, n := range names {
					if n.IsExported() {
						exported = append(exported, n.Name)
					}
				}
			}
		}
	}
	return funcs, exported, nil
}

// TestTranscriptHelpersLiveInRunSessionFile guards the GH-1691 move: every
// declaration of the session-transcript and foreign-thinking sanitization unit
// is declared in run_session.go and no longer in run.go. Before the move the
// parse of run_session.go fails, so this test fails on the pre-change tree.
func TestTranscriptHelpersLiveInRunSessionFile(t *testing.T) {
	run, _, err := fileTopLevel("run.go")
	if err != nil {
		t.Fatalf("parse run.go: %v", err)
	}
	sess, _, err := fileTopLevel("run_session.go")
	if err != nil {
		t.Fatalf("parse run_session.go: %v", err)
	}
	for _, name := range movedDecls {
		if !sess[name] {
			t.Errorf("%s is not declared in run_session.go", name)
		}
		if run[name] {
			t.Errorf("%s is still declared in run.go", name)
		}
	}
}

// TestRunSessionFileDeclaresNoExportedSymbols guards the GH-1691 promise that
// the extraction adds no exported API: every top-level declaration in
// run_session.go stays package-private.
func TestRunSessionFileDeclaresNoExportedSymbols(t *testing.T) {
	_, exported, err := fileTopLevel("run_session.go")
	if err != nil {
		t.Fatalf("parse run_session.go: %v", err)
	}
	for _, name := range exported {
		t.Errorf("run_session.go declares exported symbol %s", name)
	}
}

func TestUnderAny(t *testing.T) {
	roots := []string{"/home/u/.claude/projects", "/home/u/profiles/work/projects"}
	cases := []struct {
		name  string
		p     string
		roots []string
		want  bool
	}{
		{"strictly inside first root", "/home/u/.claude/projects/proj/s.jsonl", roots, true},
		{"strictly inside second root", "/home/u/profiles/work/projects/proj/s.jsonl", roots, true},
		{"deeply inside", "/home/u/.claude/projects/proj/a/b/s.jsonl", roots, true},
		{"equal to a root is not inside", "/home/u/.claude/projects", roots, false},
		{"above every root", "/home/u/.claude", roots, false},
		{"root's parent", "/", roots, false},
		{"sibling sharing the root's name prefix", "/home/u/.claude/projects-secret/s.jsonl", roots, false},
		{"sibling directory of a root", "/home/u/profiles/work/projectsX/s", roots, false},
		{"outside", "/etc/passwd", roots, false},
		{"no roots", "/home/u/.claude/projects/x", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := underAny(c.p, c.roots); got != c.want {
				t.Errorf("underAny(%q) = %v, want %v", c.p, got, c.want)
			}
		})
	}
}

// lineContent returns the content blocks of the message in a rewritten line,
// or ok=false when the line does not hold an object with message.content.
func lineContent(t *testing.T, line []byte) (content []any, ok bool) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(line, &doc); err != nil {
		t.Logf("line is not a JSON object: %s", line)
		return nil, false
	}
	msg, ok := doc["message"].(map[string]any)
	if !ok {
		return nil, false
	}
	content, ok = msg["content"].([]any)
	return content, ok
}

func TestStripForeignThinkingLine(t *testing.T) {
	const dirty = `{"type":"assistant","message":{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"hidden","signature":"agy-thought"},` +
		`{"type":"text","text":"kept answer"}]}}`
	t.Run("removes the agy-thought thinking block and keeps the rest", func(t *testing.T) {
		out, ok := stripForeignThinkingLine([]byte(dirty))
		if !ok {
			t.Fatalf("stripForeignThinkingLine declined a dirty assistant line")
		}
		if bytes.Contains(out, []byte("agy-thought")) || bytes.Contains(out, []byte("hidden")) {
			t.Fatalf("foreign thinking leaked into rewritten line: %s", out)
		}
		content, ok := lineContent(t, out)
		if !ok {
			t.Fatalf("rewritten line lost message.content: %s", out)
		}
		if len(content) != 1 {
			t.Fatalf("kept %d blocks, want 1: %s", len(content), out)
		}
		blk, _ := content[0].(map[string]any)
		if blk["type"] != "text" || blk["text"] != "kept answer" {
			t.Fatalf("kept blocks changed identity: %v", content[0])
		}
		if !bytes.Contains(out, []byte(`"role":"assistant"`)) {
			t.Fatalf("rewritten line dropped the role field: %s", out)
		}
	})
	t.Run("keeps kept blocks in order", func(t *testing.T) {
		line := `{"message":{"role":"assistant","content":[` +
			`{"type":"text","text":"first"},` +
			`{"type":"thinking","thinking":"hidden","signature":"agy-thought"},` +
			`{"type":"text","text":"second"}]}}`
		out, ok := stripForeignThinkingLine([]byte(line))
		if !ok {
			t.Fatalf("declined a dirty assistant line")
		}
		content, ok := lineContent(t, out)
		if !ok || len(content) != 2 {
			t.Fatalf("want 2 kept blocks: %s", out)
		}
		a, _ := content[0].(map[string]any)
		b, _ := content[1].(map[string]any)
		if a["text"] != "first" || b["text"] != "second" {
			t.Fatalf("kept blocks lost their order: %s", out)
		}
	})
	t.Run("all-thinking content becomes one text placeholder", func(t *testing.T) {
		line := `{"message":{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"hidden","signature":"agy-thought"}]}}`
		out, ok := stripForeignThinkingLine([]byte(line))
		if !ok {
			t.Fatalf("declined an all-dirty assistant line")
		}
		content, ok := lineContent(t, out)
		if !ok || len(content) != 1 {
			t.Fatalf("want one placeholder block: %s", out)
		}
		blk, _ := content[0].(map[string]any)
		if blk["type"] != "text" || blk["text"] != "." {
			t.Fatalf("placeholder block is not {type:text,text:.}: %v", content[0])
		}
	})
	cases := []struct {
		name string
		line string
	}{
		{"non-assistant role is refused", `{"message":{"role":"user","content":[{"type":"thinking","signature":"agy-thought"}]}}`},
		{"foreign signature is untouched", `{"message":{"role":"assistant","content":[{"type":"thinking","thinking":"real","signature":"real-sig"}]}}`},
		{"agy signature on a non-thinking block is untouched", `{"message":{"role":"assistant","content":[{"type":"text","text":"agy-thought","signature":"agy-thought"}]}}`},
		{"absent message returns not-rewritten", `{"type":"assistant"}`},
		{"message is not an object", `{"message":"agy-thought"}`},
		{"non-object line", `[{"message":{"role":"assistant","content":[{"type":"thinking","signature":"agy-thought"}]}}]`},
		{"non-array content", `{"message":{"role":"assistant","content":"agy-thought"}}`},
		{"not JSON", `not json at all "agy-thought"`},
		{"empty line", ``},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if out, ok := stripForeignThinkingLine([]byte(c.line)); ok {
				t.Fatalf("rewritten when the line must stay: %s", out)
			}
		})
	}
}

func TestSanitizeForeignThinkingJSONL(t *testing.T) {
	t.Run("clean bytes return nil and false", func(t *testing.T) {
		raw := []byte("{\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"plain\"}]}}\n")
		out, changed := sanitizeForeignThinkingJSONL(raw)
		if changed || out != nil {
			t.Fatalf("clean input rewrote: changed=%v out=%s", changed, out)
		}
	})
	t.Run("empty input returns nil and false", func(t *testing.T) {
		out, changed := sanitizeForeignThinkingJSONL(nil)
		if changed || out != nil {
			t.Fatalf("empty input rewrote: changed=%v out=%s", changed, out)
		}
	})
	t.Run("declined marker leaves the transcript alone", func(t *testing.T) {
		// The quoted signature is present, but on a user-role line the strip
		// refuses, so nothing is rewritten and the caller must keep the file.
		raw := []byte("{\"message\":{\"role\":\"user\",\"content\":[{\"type\":\"thinking\",\"signature\":\"agy-thought\"}]}}\n")
		out, changed := sanitizeForeignThinkingJSONL(raw)
		if changed || out != nil {
			t.Fatalf("declined marker reported a rewrite: changed=%v out=%s", changed, out)
		}
	})
	t.Run("rewrites dirty lines and keeps every other line byte-for-byte", func(t *testing.T) {
		dirty := "{\"type\":\"assistant\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"thinking\",\"thinking\":\"hidden\",\"signature\":\"agy-thought\"},{\"type\":\"text\",\"text\":\"kept answer\"}]}}"
		clean := "{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"follow up\"}}"
		// No trailing newline: the writer must not invent one.
		raw := []byte(dirty + "\n" + clean)
		out, changed := sanitizeForeignThinkingJSONL(raw)
		if !changed {
			t.Fatalf("dirty transcript reported unchanged")
		}
		if bytes.Contains(out, []byte("agy-thought")) || bytes.Contains(out, []byte("hidden")) {
			t.Fatalf("foreign thinking leaked: %s", out)
		}
		lines := strings.Split(string(out), "\n")
		if len(lines) != 2 {
			t.Fatalf("line count changed: %q", out)
		}
		if lines[1] != clean {
			t.Fatalf("untouched line was modified:\n got %q\nwant %q", lines[1], clean)
		}
		if strings.HasSuffix(string(out), "\n") {
			t.Fatalf("trailing newline was added to a final line that had none")
		}
		content, ok := lineContent(t, []byte(lines[0]))
		if !ok || len(content) != 1 {
			t.Fatalf("dirty line was not rewritten to one kept block: %s", lines[0])
		}
		blk, _ := content[0].(map[string]any)
		if blk["text"] != "kept answer" {
			t.Fatalf("kept block lost its payload: %v", content[0])
		}
	})
	t.Run("trailing newline is preserved", func(t *testing.T) {
		dirty := "{\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"thinking\",\"signature\":\"agy-thought\"}]}}"
		out, changed := sanitizeForeignThinkingJSONL([]byte(dirty + "\n"))
		if !changed {
			t.Fatalf("dirty transcript reported unchanged")
		}
		if !bytes.HasSuffix(out, []byte("\n")) {
			t.Fatalf("trailing newline was dropped: %s", out)
		}
	})
	t.Run("marker inside a word is not a signature", func(t *testing.T) {
		raw := []byte("{\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"say xagy-thoughty now\"}]}}\n")
		out, changed := sanitizeForeignThinkingJSONL(raw)
		if changed || out != nil {
			t.Fatalf("marker inside a word rewrote the transcript: changed=%v out=%s", changed, out)
		}
	})
}
