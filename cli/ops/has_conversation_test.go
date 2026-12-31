package ops

import (
	"os"
	"path/filepath"
	"testing"
)

// A hop may only resume a session whose transcript holds a conversation Claude
// Code can resume: before the first message the file is empty or holds no record
// with the identity Claude Code resumes by, and --resume on such an id ends the
// session at Claude Code's own "No conversation found" (#288).
func TestHasConversationNeedsARecordClaudeCodeCanResume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	spoken := `{"type":"user","sessionId":"s1","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"user","content":"hi"}}` + "\n"
	for _, c := range []struct {
		name string
		path string
		want bool
	}{
		{"no transcript at all", filepath.Join(dir, "none.jsonl"), false},
		{"an empty transcript", write("empty.jsonl", ""), false},
		{"unparsable lines only", write("plain.jsonl", "first\n"), false},
		{"a record without the session identity", write("sparse.jsonl", `{"type":"user","uuid":"u1","timestamp":"t"}`+"\n"), false},
		{"a record whose identity is blank", write("blank.jsonl", `{"type":"user","sessionId":"","uuid":"","timestamp":""}`+"\n"), false},
		{"a non-object JSON line refuses the transcript", write("array.jsonl", "[]\n"+spoken), false},
		{"unicode-escaped identity key still matches", write("escaped.jsonl", `{"\u0073essionId":"s1","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z"}`+"\n"), true},
		{"the record a first message writes", write("spoken.jsonl", spoken), true},
	} {
		if got := HasConversation(c.path); got != c.want {
			t.Errorf("%s: HasConversation = %v, want %v", c.name, got, c.want)
		}
	}
}

// The transcript reader refuses a plant at the name (#410) but must not refuse
// the file for its size: a conversation's length is the user's, and a cap would
// take the resume line from a long session, its hop's --resume and its
// recovered model. The first cut of #410 capped the read at 256 MiB and did
// exactly that, so this transcript is deliberately larger.
func TestHasConversationKeepsALargeTranscript(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "big.jsonl")
	spoken := `{"type":"user","sessionId":"s1","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"user","content":"hi"}}` + "\n" +
		`{"type":"assistant","sessionId":"s1","uuid":"u2","timestamp":"2026-01-01T00:00:01.000Z","message":{"role":"assistant","model":"chosen-model","content":"hello"}}` + "\n"
	if err := os.WriteFile(p, []byte(spoken), 0o600); err != nil {
		t.Fatal(err)
	}
	// The tail is a hole past any small cap: it parses as no record, and the
	// conversation before it must still count.
	if err := os.Truncate(p, 257<<20); err != nil {
		t.Fatal(err)
	}
	if !HasConversation(p) {
		t.Error("a transcript larger than 256 MiB still holds its conversation")
	}
	if m, ok := ResumeModel(p); !ok || m != "chosen-model" {
		t.Errorf("ResumeModel = %q, %v; want chosen-model, true", m, ok)
	}
}

// A transcript's group bits are the writer's umask, not a verdict on the
// conversation: the session-end channel authenticates its records, but a hop
// and model recovery must read a valid same-owner transcript exactly as they
// did before, 0664 included (#410).
func TestHasConversationReadsATranscriptOthersMayWrite(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "shared.jsonl")
	row := `{"type":"assistant","sessionId":"s1","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"assistant","model":"chosen-model","content":"hello"}}`
	if err := os.WriteFile(p, []byte(row+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o664); err != nil {
		t.Fatal(err)
	}
	if !HasConversation(p) {
		t.Error("a same-owner transcript at mode 0664 still holds its conversation")
	}
	if m, ok := ResumeModel(p); !ok || m != "chosen-model" {
		t.Errorf("ResumeModel = %q, %v; want chosen-model, true", m, ok)
	}
}

func TestResumePermissionMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		name   string
		body   string
		want   string
		wantOK bool
	}{
		{
			name:   "no permission mode recorded",
			body:   `{"type":"user","sessionId":"s1","uuid":"u1","message":{"role":"user","content":"hi"}}` + "\n",
			want:   "",
			wantOK: false,
		},
		{
			name:   "user record permissionMode",
			body:   `{"type":"user","permissionMode":"bypassPermissions","sessionId":"s1","uuid":"u1"}` + "\n",
			want:   "bypassPermissions",
			wantOK: true,
		},
		{
			name: "permission-mode record overrides earlier user mode",
			body: `{"type":"user","permissionMode":"bypassPermissions","sessionId":"s1","uuid":"u1"}` + "\n" +
				`{"type":"permission-mode","permissionMode":"plan","sessionId":"s1"}` + "\n",
			want:   "plan",
			wantOK: true,
		},
		{
			name: "sidechain user record is ignored",
			body: `{"type":"user","permissionMode":"bypassPermissions","sessionId":"s1","uuid":"u1"}` + "\n" +
				`{"type":"user","isSidechain":true,"permissionMode":"default","sessionId":"s1","uuid":"u2"}` + "\n",
			want:   "bypassPermissions",
			wantOK: true,
		},
		{
			name:   "unknown permission mode is rejected",
			body:   `{"type":"permission-mode","permissionMode":"--injected","sessionId":"s1"}` + "\n",
			want:   "",
			wantOK: false,
		},
	} {
		p := write(c.name+".jsonl", c.body)
		got, ok := ResumePermissionMode(p)
		if ok != c.wantOK || got != c.want {
			t.Errorf("%s: ResumePermissionMode = (%q, %v), want (%q, %v)", c.name, got, ok, c.want, c.wantOK)
		}
	}

	// Past the 256 KiB tail fast-path: an earlier record still resolves via full scan.
	big := write("big-perm.jsonl", `{"type":"user","permissionMode":"acceptEdits","sessionId":"s1","uuid":"u1"}`+"\n")
	if err := os.Truncate(big, 300<<10); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResumePermissionMode(big); !ok || got != "acceptEdits" {
		t.Errorf("large transcript ResumePermissionMode = (%q, %v), want (acceptEdits, true)", got, ok)
	}
}

func TestResumeEffort(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		name, body, want string
		wantOK           bool
	}{
		{"no effort", `{"type":"assistant","message":{"role":"assistant","model":"m","content":[]}}` + "\n", "", false},
		{"latest main effort wins",
			`{"type":"assistant","effort":"low","message":{"role":"assistant","model":"m","content":[]}}` + "\n" +
				`{"type":"assistant","effort":"high","message":{"role":"assistant","model":"m","content":[]}}` + "\n" +
				`{"type":"assistant","isSidechain":true,"effort":"low","message":{"role":"assistant","model":"m","content":[]}}` + "\n" +
				`{"type":"assistant","effort":"max","message":{"role":"assistant","model":"<synthetic>","content":[]}}` + "\n",
			"high", true},
		{"flag-shaped effort rejected",
			`{"type":"assistant","effort":"--bad","message":{"role":"assistant","model":"m","content":[]}}` + "\n",
			"", false},
	} {
		p := write(c.name+".jsonl", c.body)
		got, ok := ResumeEffort(p)
		if ok != c.wantOK || got != c.want {
			t.Errorf("%s: ResumeEffort = (%q, %v), want (%q, %v)", c.name, got, ok, c.want, c.wantOK)
		}
	}
	big := write("big-eff.jsonl", `{"type":"assistant","effort":"medium","message":{"role":"assistant","model":"m","content":[]}}`+"\n")
	if err := os.Truncate(big, 300<<10); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResumeEffort(big); !ok || got != "medium" {
		t.Errorf("large transcript ResumeEffort = (%q, %v), want (medium, true)", got, ok)
	}
}
