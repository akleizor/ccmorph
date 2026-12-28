package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPrelaunchEscalatesPastIgnoredSIGALRM(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	l := &launcher{profileDirs: filepath.Join(dir, "profiles")}

	t.Run("normal hook completes", func(t *testing.T) {
		outFile := filepath.Join(dir, "ran")
		t.Setenv("CCMORPH_PRELAUNCH", exe)
		t.Setenv("CCMORPH_TEST_PRELAUNCH_MODE", "ok")
		t.Setenv("CCMORPH_TEST_PRELAUNCH_OUT", outFile)
		l.runner().prelaunch("demo")
		got, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read hook output: %v", err)
		}
		cwd, _ := os.Getwd()
		want := "prelaunch|" + cwd + "|" + filepath.Join(l.profileDirs, "demo")
		if string(got) != want {
			t.Fatalf("hook output = %q, want %q", string(got), want)
		}
	})

	t.Run("hook ignoring SIGALRM is killed after grace", func(t *testing.T) {
		origTimeout, origGrace := prelaunchTimeout, prelaunchGrace
		prelaunchTimeout, prelaunchGrace = 250*time.Millisecond, 100*time.Millisecond
		t.Cleanup(func() { prelaunchTimeout, prelaunchGrace = origTimeout, origGrace })

		pidFile := filepath.Join(dir, "pid")
		t.Setenv("CCMORPH_PRELAUNCH", exe)
		t.Setenv("CCMORPH_TEST_PRELAUNCH_MODE", "ignore-alrm")
		t.Setenv("CCMORPH_TEST_PRELAUNCH_OUT", pidFile)
		l.runner().prelaunch("demo")

		raw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("hook never started (missing pidfile): %v", err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			t.Fatalf("invalid pid %q: %v", string(raw), err)
		}
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("hook pid %d still alive after prelaunch returned (kill 0 err=%v)", pid, err)
		}
	})
}
