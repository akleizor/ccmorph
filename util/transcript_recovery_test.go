package util

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const (
	assistantWithEffort = `{"type":"assistant","effort":"high","message":{"role":"assistant","model":"worked"}}` + "\n"
	assistantNoEffort   = `{"type":"assistant","message":{"role":"assistant","model":"latest"}}` + "\n"
	modelCommand        = `{"type":"user","message":{"role":"user","content":"<command-name>/model</command-name><command-args>chosen</command-args>"}}` + "\n"
)

func TestTranscriptRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, resume, state, effort string
		readable                          bool
	}{
		{"empty", "", "", "", "", true},
		{"latest assistant has no effort", assistantWithEffort + assistantNoEffort, "latest", "worked", "high", true},
		{"latest effort is invalid", assistantWithEffort + strings.Replace(assistantWithEffort, "high", `bad\tvalue`, 1), "worked", "", "", true},
		{"command before assistant", modelCommand + assistantWithEffort + assistantNoEffort, "chosen", "worked", "high", true},
		{"last command after assistant", modelCommand + assistantWithEffort + strings.Replace(modelCommand, "chosen", "last", 1), "last", "worked", "high", true},
		{"empty command overrides", modelCommand + assistantWithEffort + strings.Replace(modelCommand, "chosen", "", 1), "", "worked", "high", true},
		{"multiline command overrides", modelCommand + assistantWithEffort + strings.Replace(modelCommand, "chosen", `bad\r\nargs`, 1), "", "worked", "high", true},
		{"ignore sidechain and synthetic", assistantWithEffort +
			strings.Replace(assistantWithEffort, "worked", "<synthetic>", 1) +
			strings.Replace(assistantWithEffort, `"type"`, `"isSidechain":true,"type"`, 1) +
			strings.Replace(modelCommand, `"type"`, `"isSidechain":true,"type"`, 1), "worked", "worked", "high", true},
		{"invalid UTF-8 before match", "{\"ignored\":\"\xff\"}\n" + assistantWithEffort, "", "", "", false},
		{"invalid UTF-8 after match", assistantWithEffort + "\xff", "", "", "", false},
		{"invalid UTF-8 in long malformed line", strings.Repeat("\x00", 64<<10) + "\xff\n" + assistantWithEffort, "", "", "", false},
		{"valid UTF-8 spanning malformed line fragments", strings.Repeat("\x00", (64<<10)-1) + "界\n" + assistantWithEffort, "worked", "worked", "high", true},
		{"non-object before match", "  []\n" + assistantWithEffort, "", "", "", false},
		{"non-object after match", assistantWithEffort + "null", "", "", "", false},
		{"ignore malformed line", "[]garbage\n{\n" + assistantWithEffort, "worked", "worked", "high", true},
		{"escaped assistant and effort", `{"\u0074ype":"\u0061ssistant","\u0065ffort":"low","message":{"role":"\u0061ssistant","model":"escaped"}}`, "escaped", "escaped", "low", true},
		{"escaped command", assistantWithEffort + `{"type":"user","message":{"role":"user","content":"\u003ccommand-name>/model</command-name><command-args>escaped</command-args>"}}`, "escaped", "worked", "high", true},
		{"slash-escaped command", assistantWithEffort + strings.ReplaceAll(modelCommand, "/", `\/`), "chosen", "worked", "high", true},
		{"long final line", strings.TrimSuffix(strings.Replace(assistantWithEffort, `"effort"`, `"payload":"`+strings.Repeat("x", 64<<10)+`界","effort"`, 1), "\n"), "worked", "worked", "high", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			checkTranscriptRecovery(t, path, tc.resume, tc.state, tc.effort, tc.readable)
		})
	}
}

func TestTranscriptRecoveryOpenGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	regular := filepath.Join(dir, "regular.jsonl")
	if err := os.WriteFile(regular, []byte(assistantWithEffort), 0o600); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.jsonl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{regular, fifo} {
		if err := os.Symlink(filepath.Base(target), target+".link"); err != nil {
			t.Fatal(err)
		}
	}
	checkTranscriptRecovery(t, regular+".link", "worked", "worked", "high", true)
	checkTranscriptRecovery(t, fifo, "", "", "", false)
	checkTranscriptRecovery(t, fifo+".link", "", "", "", false)
}

func checkTranscriptRecovery(t *testing.T, path, resume, model, effort string, readable bool) {
	t.Helper()
	if got, ok := ResumeModel(path); got != resume || ok != readable {
		t.Errorf("ResumeModel = (%q, %v), want (%q, %v)", got, ok, resume, readable)
	}
	if m, e, ok := SessionState(path); m != model || e != effort || ok != (effort != "") {
		t.Errorf("SessionState = (%q, %q, %v), want (%q, %q, %v)", m, e, ok, model, effort, effort != "")
	}
}

func largeRecoveryTranscript(tb testing.TB, lines int) (string, int64) {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "large.jsonl")
	irrelevant := `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("x", 1024) + `"}}` + "\n"
	body := modelCommand + assistantWithEffort + strings.Repeat(irrelevant, lines) + assistantNoEffort
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		tb.Fatal(err)
	}
	return path, int64(len(body))
}

func TestTranscriptRecoverySkipsUnrelatedAllocations(t *testing.T) {
	const extraLines = 4096
	small, _ := largeRecoveryTranscript(t, 0)
	large, _ := largeRecoveryTranscript(t, extraLines)
	for _, scan := range []struct {
		name string
		run  func(string)
	}{
		{"resume model", func(path string) { ResumeModel(path) }},
		{"session state", func(path string) { SessionState(path) }},
	} {
		t.Run(scan.name, func(t *testing.T) {
			base := testing.AllocsPerRun(1, func() { scan.run(small) })
			withUnrelated := testing.AllocsPerRun(1, func() { scan.run(large) })
			if withUnrelated-base >= extraLines {
				t.Errorf("%d irrelevant records added %.0f allocations; want less than one per record", extraLines, withUnrelated-base)
			}
		})
	}
}

func BenchmarkResumeModelLarge(b *testing.B) {
	path, size := largeRecoveryTranscript(b, 8192)
	b.ReportAllocs()
	b.SetBytes(size)
	for b.Loop() {
		if model, ok := ResumeModel(path); model != "chosen" || !ok {
			b.Fatalf("ResumeModel = (%q, %v)", model, ok)
		}
	}
}

func BenchmarkSessionStateLarge(b *testing.B) {
	path, size := largeRecoveryTranscript(b, 8192)
	b.ReportAllocs()
	b.SetBytes(size)
	for b.Loop() {
		if model, effort, ok := SessionState(path); model != "worked" || effort != "high" || !ok {
			b.Fatalf("SessionState = (%q, %q, %v)", model, effort, ok)
		}
	}
}
