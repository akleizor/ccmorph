//go:build !darwin

package util

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func TestKernelThreadAtReadsLinuxFlags(t *testing.T) {
	root := t.TempDir()
	write := func(pid int, stat string) {
		t.Helper()
		dir := filepath.Join(root, strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// After the closing parenthesis: state, ppid, pgrp, session, tty_nr,
	// tpgid, flags. PF_KTHREAD is 0x00200000.
	write(42, "42 (kthreadd) S 2 0 0 0 -1 2097152 0 0 0\n")
	write(43, "43 (sleep) S 2 0 0 0 -1 4194624 0 0 0\n")
	write(44, "44 (name with ) paren) S 2 0 0 0 -1 2097152 0 0 0\n")
	write(45, "45 (broken) S 2 0\n")
	if !kernelThreadAt(root, 42) {
		t.Fatal("a process with PF_KTHREAD set must be recognized")
	}
	if kernelThreadAt(root, 43) {
		t.Fatal("a user process must not be read as a kernel thread")
	}
	if !kernelThreadAt(root, 44) {
		t.Fatal("a comm containing a parenthesis must still be parsed")
	}
	if kernelThreadAt(root, 45) || kernelThreadAt(root, 1<<30) {
		t.Fatal("a malformed or absent stat must not be read as a kernel thread")
	}
}

func TestKernelThreadAndZombieStopArgvRetryAtOnce(t *testing.T) {
	root := t.TempDir()
	for pid, stat := range map[int]string{
		42: "42 (kthreadd) S 2 0 0 0 -1 2097152 0 0 0\n",
		43: "43 (gone) Z 2 0 0 0 -1 4194624 0 0 0\n",
	} {
		dir := filepath.Join(root, strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		for _, pid := range []int{42, 43} {
			start := time.Now()
			if argv, ok := argvOfAt(root, pid); ok || argv != nil {
				t.Fatalf("pid %d: an empty settled cmdline must not answer, got %q ok=%v", pid, argv, ok)
			}
			if waited := time.Since(start); waited != 0 {
				t.Fatalf("pid %d: an empty settled cmdline must stop the retry at once, waited %v", pid, waited)
			}
		}
	})
}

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
