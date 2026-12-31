package cli

// Focused unit tests for the session-transcript and foreign-thinking
// sanitization unit moved from run.go to run_session.go (GH-1691): the file
// placement of the moved unit, and direct verification of
// sanitizeForeignThinkingJSONL, stripForeignThinkingLine and underAny.

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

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

func TestFileContainsBytesP02(t *testing.T) {
	const chunk = 64 << 10
	const marker = `"agy-thought"`
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"absent", strings.Repeat("x", 2*chunk), false},
		{"start", marker + "tail", true},
		{"middle", "head" + marker + "tail", true},
		{"end", strings.Repeat("x", chunk) + marker, true},
		{"split-chunk", strings.Repeat("x", chunk-5) + marker, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if got, err := fileContainsBytes(path, []byte(marker)); err != nil || got != tc.want {
				t.Fatalf("fileContainsBytes = %v, %v; want %v, nil", got, err, tc.want)
			}
		})
	}
}

func TestCarrySessionForP02(t *testing.T) {
	root := realTempDir(t)
	t.Setenv("HOME", filepath.Join(root, "home"))
	l := &launcher{profileDirs: filepath.Join(root, "profiles")}
	srcProjects := filepath.Join(l.profileDirs, "src", "projects")
	const start = `{"type":"assistant","message":{"role":"assistant","content":[`
	const kept = `{"type":"text","text":"kept answer"}]}}` + "\n"
	const thinking = `{"type":"thinking","thinking":"internal","signature":`
	// Pad a valid, unrelated JSONL record so the opening quote of the
	// signature lands five bytes before the 64 KiB boundary.
	const userPrefix = `{"type":"user","message":{"role":"user","content":"`
	const userSuffix = `"}}` + "\n"
	padding := (64 << 10) - 5 - len(userPrefix+userSuffix+start+thinking)
	userLine := userPrefix + strings.Repeat("x", padding) + userSuffix
	realThinking := start + `{"type":"thinking","thinking":"real","signature":"real-sig"},` + kept
	clean := userLine + start + kept + realThinking
	dirty := userLine + start + thinking + `"agy-thought"},` + kept + realThinking

	for _, tc := range []struct {
		name, input string
		prelinked   bool
		wantLink    bool
	}{
		{"clean-new", clean, false, true},
		{"clean-existing-link", clean, true, true},
		{"split-marker-new", dirty, false, false},
		{"split-marker-existing-link", dirty, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.name
			src := filepath.Join(srcProjects, "project", id+".jsonl")
			dstProjects := filepath.Join(t.TempDir(), "projects")
			dst := filepath.Join(dstProjects, "project", id+".jsonl")
			if err := os.MkdirAll(filepath.Dir(src), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, []byte(tc.input), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.prelinked {
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(src, dst); err != nil {
					t.Fatal(err)
				}
			}
			if err := l.runtimeEnv().history().carrySessionFor(id, dstProjects, true); err != nil {
				t.Fatal("transcript was not carried", err)
			}
			info, err := os.Lstat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if linked := info.Mode()&os.ModeSymlink != 0; linked != tc.wantLink {
				t.Errorf("destination symlink = %v, want %v", linked, tc.wantLink)
			}
			if got, err := os.ReadFile(dst); err != nil || string(got) != clean {
				t.Errorf("destination does not match clean transcript: %v", err)
			}
			if got, err := os.ReadFile(src); err != nil || string(got) != tc.input {
				t.Errorf("source transcript changed: %v", err)
			}
		})
	}
}

func TestCarryResumeWarnsOnUnwritableHistoryAudit56(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to mode-0500 directories")
	}
	for _, tc := range []struct {
		name, blocked string
		existing      bool
	}{
		{"projects", "projects", false},
		{"slug", "projects/project", false},
		{"sanitize existing", "projects/project", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			l := testLauncher(t).runtimeEnv()
			const id = "carry-audit-56"
			const transcript = `{"type":"assistant","message":{"content":[{"type":"thinking","signature":"agy-thought"},{"type":"text","text":"keep"}]}}`
			src := filepath.Join(l.profileDirs, "work", "projects", "project", id+".jsonl")
			extraWrite(t, src, transcript, 0o600)
			dst := filepath.Join(home, ".claude", "projects")
			blocked := filepath.Join(home, ".claude", tc.blocked)
			if err := os.MkdirAll(blocked, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.existing {
				if err := os.Symlink(src, filepath.Join(blocked, id+".jsonl")); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(blocked, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(blocked, 0o700); err != nil {
					t.Error(err)
				}
			})
			if err := l.history().carrySessionFor(id, dst, true); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("carry should return a permission error, got %v", err)
			}
			out, stderr, _ := capturePrepareOutput(t, func() int {
				l.carryResumeSession("absent", dst, true)
				l.carryResumeSession(id, dst, true)
				return 0
			})
			if out != "" || strings.Contains(stderr, "absent") || !strings.Contains(stderr, id) || !strings.Contains(stderr, blocked) {
				t.Fatalf("expected only a named stderr warning: stdout=%q stderr=%q", out, stderr)
			}
		})
	}
}

func TestCarryTranscriptAndSidecarSkipSamePhysicalPath(t *testing.T) {
	backing := realTempDir(t)
	realProj := filepath.Join(backing, "home", ".claude", "projects", "-proj")
	if err := os.MkdirAll(realProj, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasHome := filepath.Join(backing, "alias")
	if err := os.MkdirAll(aliasHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(backing, "home", ".claude"), filepath.Join(aliasHome, ".claude")); err != nil {
		t.Fatal(err)
	}
	const id = "selflink-guard"
	src := filepath.Join(realProj, id+".jsonl")
	dst := filepath.Join(aliasHome, ".claude", "projects", "-proj", id+".jsonl")
	if err := os.WriteFile(src, []byte("{\"type\":\"assistant\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := carryTranscript(src, dst, false); err != nil {
		t.Fatalf("carryTranscript same physical path: %v", err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("carryTranscript replaced real file with symlink")
	}
	srcSidecar := filepath.Join(realProj, id)
	dstSidecar := filepath.Join(aliasHome, ".claude", "projects", "-proj", id)
	if err := carrySessionSidecar(srcSidecar, dstSidecar); err != nil {
		t.Fatalf("carrySessionSidecar same physical path: %v", err)
	}
	sInfo, err := os.Lstat(dstSidecar)
	if err != nil {
		t.Fatal(err)
	}
	if !sInfo.IsDir() || sInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("carrySessionSidecar created symlink instead of keeping dir: mode=%v", sInfo.Mode())
	}
}

func TestResumeHintIncludesModelPermissionAndEffort(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name+".jsonl")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	full := write("full",
		`{"type":"user","permissionMode":"bypassPermissions","sessionId":"sid-1","uuid":"u1","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"hi"}}`+"\n"+
			`{"type":"assistant","effort":"medium","message":{"role":"assistant","model":"gemini-4-carbon","content":[]}}`+"\n")
	toggled := write("toggled",
		`{"type":"user","permissionMode":"bypassPermissions","sessionId":"sid-2","uuid":"u1","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"hi"}}`+"\n"+
			`{"type":"permission-mode","permissionMode":"plan","sessionId":"sid-2"}`+"\n"+
			`{"type":"assistant","effort":"high","message":{"role":"assistant","model":"vendor[beta]","content":[]}}`+"\n")
	defaultMode := write("default",
		`{"type":"user","permissionMode":"default","sessionId":"sid-3","uuid":"u1","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"hi"}}`+"\n")
	noMode := write("nomode",
		`{"type":"user","sessionId":"sid-4","uuid":"u1","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"hi"}}`+"\n")

	for _, tc := range []struct {
		name, sid, transcript string
		flags                 []string
		want                  string
	}{
		{
			name: "bypassPermissions model and effort", sid: "sid-1", transcript: full,
			want: "\nccmorph: resume: ccmorph run llmgate --model gemini-4-carbon --dangerously-skip-permissions --effort medium --resume sid-1\n",
		},
		{
			name: "live transcript mode beats stale launch flag and quotes model", sid: "sid-2", transcript: toggled,
			flags: []string{"--dangerously-skip-permissions"},
			want:  "\nccmorph: resume: ccmorph run llmgate --model 'vendor[beta]' --permission-mode plan --effort high --resume sid-2\n",
		},
		{
			name: "default mode omits permission flag", sid: "sid-3", transcript: defaultMode,
			flags: []string{"--dangerously-skip-permissions"},
			want:  "\nccmorph: resume: ccmorph run llmgate --resume sid-3\n",
		},
		{
			name: "fallback to launch permission flag when transcript lacks permissionMode", sid: "sid-4", transcript: noMode,
			flags: []string{"--dangerously-skip-permissions"},
			want:  "\nccmorph: resume: ccmorph run llmgate --dangerously-skip-permissions --resume sid-4\n",
		},
		{
			name: "fallback supports --permission-mode=bypassPermissions", sid: "sid-4", transcript: noMode,
			flags: []string{"--permission-mode=bypassPermissions"},
			want:  "\nccmorph: resume: ccmorph run llmgate --dangerously-skip-permissions --resume sid-4\n",
		},
		{
			name: "fallback supports --permission-mode plan", sid: "sid-4", transcript: "",
			flags: []string{"--permission-mode", "plan"},
			want:  "\nccmorph: resume: ccmorph run llmgate --permission-mode plan --resume sid-4\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &launcher{run: sessionRunState{ended: tc.sid, endedTranscript: tc.transcript, endedFlags: tc.flags}}
			out, _ := captureStdout(t, func() int { l.runner().resumeHint("llmgate"); return 0 })
			if out != tc.want {
				t.Errorf("got  %q\nwant %q", out, tc.want)
			}
			if l.run.endedFlags != nil {
				t.Errorf("endedFlags not cleared: %v", l.run.endedFlags)
			}
		})
	}
}

func TestSessionFileDeduplicatesLinkedStoresP21(t *testing.T) {
	root := realTempDir(t)
	home := filepath.Join(root, "home[1]")
	t.Setenv("HOME", home)
	l := &launcher{profileDirs: filepath.Join(root, "profiles[2]")}
	native := filepath.Join(home, ".claude", "projects")
	private := filepath.Join(l.profileDirs, "00-private", "projects")
	for _, store := range []string{native, private} {
		dir := filepath.Join(store, "project")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "shared.jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, profile := range []string{"10-alias", "20-alias"} {
		dir := filepath.Join(l.profileDirs, profile)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(native, filepath.Join(dir, "projects")); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := l.runtimeEnv().history().sessionStores(), []string{native, private}; !slices.Equal(got, want) {
		t.Errorf("session stores = %q, want %q", got, want)
	}
	if got, ok := l.runtimeEnv().history().sessionFile("shared"); !ok || got != filepath.Join(native, "project", "shared.jsonl") {
		t.Errorf("native transcript should take precedence: got %q, %v", got, ok)
	}
	if got, ok := l.runtimeEnv().history().sessionFile("missing"); ok || got != "" {
		t.Errorf("missing transcript = %q, %v", got, ok)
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
