package util

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHopProcessTableAndLauncherComm(t *testing.T) {
	t.Parallel()
	for _, want := range []struct {
		base string
		ok   bool
	}{
		{"ccmorph-test", true},
		{"ccmorph", true},
		{"ccmorph-other", false},
		{"claude", false},
		{"zsh", false},
	} {
		if got := IsLauncherComm(want.base); got != want.ok {
			t.Errorf("IsLauncherComm(%q) = %v, want %v", want.base, got, want.ok)
		}
	}
	if got := resolvePSCommand(os.Getpid(), "plain args"); got != "plain args" {
		t.Errorf("resolvePSCommand plain = %q", got)
	}
	if got := resolvePSCommand(os.Getpid(), "[self]"); got == "" || got == "[self]" {
		t.Errorf("resolvePSCommand bracketed self = %q, want argv", got)
	}
	if got := resolvePSCommand(-1, "[dead]"); got != "[dead]" {
		t.Errorf("resolvePSCommand dead = %q", got)
	}
	seenSelf := false
	if !WalkProcessTable(context.Background(), func(pid, _ int, _, _ string) {
		if pid == os.Getpid() {
			seenSelf = true
		}
	}) || !seenSelf {
		t.Fatalf("WalkProcessTable did not see self pid %d", os.Getpid())
	}
}

func TestWalkProcessTableIsOneWalk(t *testing.T) {
	orig := sysctlTable
	walks := 0
	sysctlTable = func() (map[int]psRow, bool) { walks++; return orig() }
	t.Cleanup(func() { sysctlTable = orig })

	seenSelf := false
	ok := WalkProcessTable(context.Background(), func(pid, _ int, _, _ string) {
		if pid == os.Getpid() {
			seenSelf = true
		}
	})
	if !ok || !seenSelf {
		t.Fatalf("WalkProcessTable ok=%v seenSelf=%v", ok, seenSelf)
	}
	if walks != 1 {
		t.Fatalf("WalkProcessTable read the process table %d times, want 1", walks)
	}
}

// ps truncates its command column to COLUMNS whenever the reader exports it;
// psOutput must pass -ww so long command lines stay intact (#2179).
func TestProcessTableReadsPastACallerWidthLimit(t *testing.T) {
	t.Setenv("COLUMNS", "80")
	orig := sysctlTable
	sysctlTable = func() (map[int]psRow, bool) { return nil, false }
	t.Cleanup(func() { sysctlTable = orig })
	profile := "rw" + strconv.Itoa(os.Getpid())
	long := filepath.Join(t.TempDir(), strings.Repeat("d", 70), "ccmorph")
	cmd := holdProc(t, os.Args[0], filepath.Join(t.TempDir(), ".p.bridge.users"), long, "--internal", "adapter", profile)
	table := processTableWithin(context.Background())
	got := table[cmd.Process.Pid].args
	if !strings.Contains(got, profile) {
		t.Fatalf("ps truncated args at COLUMNS=80: got %q, want substring %q", got, profile)
	}
}

// A ps that stalls past a caller's deadline must be killed with the context (GH-515).
func TestProcessTableEndsAPsStalledPastItsBound(t *testing.T) {
	orig := sysctlTable
	sysctlTable = func() (map[int]psRow, bool) { return nil, false }
	t.Cleanup(func() { sysctlTable = orig })

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "ps.pid")
	script := "#!/bin/sh\necho $$ > '" + pidFile + "'\nexec /bin/sleep 30\n"
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	// Allow startup under contention, but require the call to finish well
	// before the fake ps could exit on its own.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if got := processTableWithin(ctx); got != nil {
		t.Fatalf("stalled ps returned %v, want nil", got)
	}
	if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled ps returned before the deadline: context error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stalled ps took %v, want at most 5s", elapsed)
	}

	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("the fake ps never recorded its pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid fake ps pid %q: %v", b, err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("the stalled ps (pid %d) was not reaped before return: %v", pid, err)
	}
}
