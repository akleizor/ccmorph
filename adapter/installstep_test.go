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

// TestClipInstallStepOnTranslatorRefusal: the adapter's own refusal to start a
// missing translator names the machine's step, the same one the CLI and doctor
// print.
func TestClipInstallStepOnTranslatorRefusal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	brew := t.TempDir()
	if err := os.WriteFile(filepath.Join(brew, "brew"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", brew)
	swap(t, &translatorBinary, func() string { return filepath.Join(dir, "missing-cliproxyapi") })
	swap(t, &freePortFn, func() (int, error) { return 45999, nil })
	stdout := captureStdio(t)
	code, did := exits(t, func() {
		serve(&cliArgs{profile: "demo", reserved: -1}, []Row{row("chat")}, "", "https://gateway", "k", "id", "",
			"/stable/hooks.py", map[string]string{}, map[string]string{}, nil)
	})
	if code != 1 || !did {
		t.Fatalf("missing translator: code=%d didExit=%v", code, did)
	}
	want := "translator not found or not executable: " + filepath.Join(dir, "missing-cliproxyapi") +
		"\nThis endpoint needs cliproxyapi for automatic protocol compatibility.\n  " + ClipInstallStep() +
		"\nPut cliproxyapi on PATH and try again."
	if got := stdout(); !strings.Contains(got, want) {
		t.Fatalf("translator refusal %q, want it to contain %q", got, want)
	}
}
