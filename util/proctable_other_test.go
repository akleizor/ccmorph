//go:build !darwin

package util

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestProcImageAtRequiresReadableExeAndTerminatedCmdline(t *testing.T) {
	const pid = 42
	setup := func(t *testing.T, cmdline []byte, exeTarget string) string {
		t.Helper()
		root := t.TempDir()
		dir := filepath.Join(root, "42")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), cmdline, 0o644); err != nil {
			t.Fatal(err)
		}
		if exeTarget != "" {
			if err := os.Symlink(exeTarget, filepath.Join(dir, "exe")); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}

	t.Run("valid trailing empty argument", func(t *testing.T) {
		root := setup(t, []byte("sh\x00-c\x00a b\x00\x00"), "/bin/sh")
		exe, argv, ok := procImageAt(root, pid)
		if !ok || exe != "/bin/sh" || !slices.Equal(argv, []string{"sh", "-c", "a b", ""}) {
			t.Fatalf("got exe %q argv %q ok=%v", exe, argv, ok)
		}
	})

	t.Run("unreadable executable link", func(t *testing.T) {
		root := setup(t, []byte("sh\x00-c\x00a b\x00"), "")
		if exe, argv, ok := procImageAt(root, pid); ok || exe != "" || argv != nil {
			t.Fatalf("a missing executable link must not answer, got %q %q ok=%v", exe, argv, ok)
		}
	})

	t.Run("unterminated final cmdline argument", func(t *testing.T) {
		root := setup(t, []byte("sh\x00-c\x00tail"), "/bin/sh")
		if exe, argv, ok := procImageAt(root, pid); ok || exe != "" || argv != nil {
			t.Fatalf("an unterminated cmdline must not answer, got %q %q ok=%v", exe, argv, ok)
		}
	})

	t.Run("empty cmdline", func(t *testing.T) {
		if argv, ok := parseProcCmdline(nil); ok || argv != nil {
			t.Fatalf("an empty cmdline must not parse, got %q ok=%v", argv, ok)
		}
	})
}
