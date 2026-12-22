package adapter

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ClipInstallStep answers from the machine's PATH, the same branch install.sh
// takes (#369): the brew command where Homebrew is there; where it is not, the
// brew command beside the project page, so a brew-first reader gets the command
// the README names even before brew is on this PATH (GH-1041) and everyone else
// still gets the page — one answer per machine for the installer and the core.
func TestClipInstallStep(t *testing.T) {
	brew := t.TempDir()
	if err := os.WriteFile(filepath.Join(brew, "brew"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", brew)
	if got := ClipInstallStep(); got != "brew install cliproxyapi" {
		t.Fatalf("with brew on PATH: %q", got)
	}
	t.Setenv("PATH", t.TempDir())
	const want = "brew install cliproxyapi (or see https://github.com/router-for-me/CLIProxyAPI)"
	if got := ClipInstallStep(); got != want {
		t.Fatalf("without brew on PATH: got %q, want %q", got, want)
	}
}

// TestTranslatorRefusalOnMissingOverride: when CCMORPH_TRANSLATOR points at a
// missing or non-executable binary, serve fails loudly naming that path without
// asking for cliproxyapi.
func TestTranslatorRefusalOnMissingOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	missing := filepath.Join(dir, "missing-translator")
	t.Setenv("CCMORPH_TRANSLATOR", missing)
	swap(t, &freePortFn, func() (int, error) { return 45999, nil })
	stdout := captureStdio(t)
	code, did := exits(t, func() {
		serve(&cliArgs{profile: "demo", reserved: -1}, []Row{row("chat")}, "", "https://gateway", "k", "id", "",
			"/stable/hooks.py", map[string]string{}, map[string]string{}, nil)
	})
	if code != 1 || !did {
		t.Fatalf("missing translator: code=%d didExit=%v", code, did)
	}
	want := "translator not found or not executable: " + missing
	got := stdout()
	if !strings.Contains(got, want) {
		t.Fatalf("translator refusal %q, want it to contain %q", got, want)
	}
	if strings.Contains(got, "cliproxyapi") {
		t.Fatalf("translator refusal unexpectedly mentioned cliproxyapi: %q", got)
	}
}
