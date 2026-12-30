package adapter

import (
	"os"
	"path/filepath"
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
