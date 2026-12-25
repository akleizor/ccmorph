package util

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The model that names a session's warm prompt cache is the last real
// assistant turn's (#1147). Claude Code writes a synthetic assistant record
// when a turn ends in an error or refusal; reading it as the session's model
// matches no route option, so the session's own warm model is priced as a cold
// write. TranscriptModel carries the same edges ResumeModel and SessionState
// apply — assistant type and role, non-sidechain, never "<synthetic>" — and
// answers from the transcript tail so a hook never reads a whole conversation.
func TestTranscriptModelCarriesTheOwnerRules(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	real := `{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[]}}` + "\n"
	synthetic := `{"type":"assistant","message":{"role":"assistant","model":"<synthetic>","content":[]}}` + "\n"
	nonAssistant := `{"type":"system","message":{"role":"system","model":"claude-haiku-5-5"}}` + "\n"
	wrongRole := `{"type":"assistant","message":{"role":"user","model":"claude-haiku-5-5","content":[]}}` + "\n"
	sidechain := `{"type":"assistant","isSidechain":true,"message":{"role":"assistant","model":"claude-haiku-5-5","content":[]}}` + "\n"
	numeric := `{"type":"assistant","message":{"role":"assistant","model":42}}` + "\n"
	for i, c := range []struct {
		name string
		body string
		want string
	}{
		{"a synthetic tail after a real turn", real + synthetic, "claude-opus-5-5"},
		{"a non-assistant record after a real turn", real + nonAssistant, "claude-opus-5-5"},
		{"a wrong-role record after a real turn", real + wrongRole, "claude-opus-5-5"},
		{"a sidechain turn after a real turn", real + sidechain, "claude-opus-5-5"},
		{"a non-string model after a real turn", real + numeric, "claude-opus-5-5"},
		{"a synthetic record alone", synthetic, ""},
		{"a non-assistant record alone", nonAssistant, ""},
		{"a wrong-role record alone", wrongRole, ""},
		{"a sidechain turn alone", sidechain, ""},
		{"a real turn after the tail window", strings.Repeat(
			`{"type":"user","message":{"role":"user","content":"`+strings.Repeat("x", 1000)+`"}}`+"\n", 300) + real,
			"claude-opus-5-5"},
		{"a tail window that opens mid-line", `{"type":"user","message":{"role":"user","content":"` +
			strings.Repeat("x", 300<<10) + `"}}` + "\n" + real, "claude-opus-5-5"},
	} {
		if got := TranscriptModel(write(fmt.Sprintf("%d.jsonl", i), c.body)); got != c.want {
			t.Errorf("%s: TranscriptModel = %q, want %q", c.name, got, c.want)
		}
	}
	if got := TranscriptModel(filepath.Join(dir, "absent.jsonl")); got != "" {
		t.Errorf("an absent transcript: TranscriptModel = %q, want nothing", got)
	}
	fifo := filepath.Join(dir, "fifo.jsonl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TranscriptModel(fifo); got != "" {
		t.Errorf("a FIFO transcript: TranscriptModel = %q, want nothing", got)
	}
}
