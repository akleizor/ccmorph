package util

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

func TestProcImageRoundTripsARealProcessArgv(t *testing.T) {
	if runtime.GOOS != "darwin" {
		if _, err := os.Stat("/proc/self/cmdline"); err != nil {
			t.Skipf("/proc is not readable here: %v", err)
		}
	}
	cmd := exec.Command("/bin/sh", "-c", "read x")
	cmd.Args = []string{"/x/my sh", "-c", "read x", "a b", "", "  two  spaces  ", "--session-id"}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if waited {
			return
		}
		cmd.Process.Kill()
		stdin.Close()
		cmd.Wait()
	})

	// The kernel may not publish the new process image immediately after Start.
	deadline := time.Now().Add(500 * time.Millisecond)
	exe, argv, ok := ProcImage(cmd.Process.Pid)
	for (!ok || !slices.Equal(argv, cmd.Args)) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		exe, argv, ok = ProcImage(cmd.Process.Pid)
	}
	if !ok {
		t.Fatal("a live child's image and argv must be readable")
	}
	if !filepath.IsAbs(exe) {
		t.Fatalf("the executable image must be an absolute path, got %q", exe)
	}
	if exe == cmd.Args[0] {
		t.Fatalf("the executable image must come from the kernel, not argv[0]: both %q", exe)
	}
	if !slices.Equal(argv, cmd.Args) {
		t.Fatalf("argv round-trip: got %q, want %q", argv, cmd.Args)
	}

	cmd.Process.Kill()
	stdin.Close()
	cmd.Wait()
	waited = true
	if exe, argv, ok := ProcImage(cmd.Process.Pid); ok || exe != "" || argv != nil {
		t.Fatalf("a reaped pid must not answer with an image or argv, got %q %q ok=%v", exe, argv, ok)
	}
	if exe, argv, ok := ProcImage(1 << 30); ok || exe != "" || argv != nil {
		t.Fatalf("an absent pid must not answer with an image or argv, got %q %q ok=%v", exe, argv, ok)
	}
}

func TestProcImageRejectsAnAbsentPid(t *testing.T) {
	exe, argv, ok := ProcImage(1 << 30)
	if ok || exe != "" || argv != nil {
		t.Fatalf("an absent pid must not answer with an image or argv, got %q %q ok=%v", exe, argv, ok)
	}
}
