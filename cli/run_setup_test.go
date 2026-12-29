package cli

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func TestPrelaunchDrainsDescendantsOnNormalExit(t *testing.T) {
	dir := t.TempDir()
	hook := filepath.Join(dir, "hook")
	pidFile := filepath.Join(dir, "sleep.pid")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\n/bin/sleep 60 &\nprintf '%s\\n' \"$!\" > \"$CCMORPH_TEST_PRELAUNCH_OUT\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_PRELAUNCH", hook)
	t.Setenv("CCMORPH_TEST_PRELAUNCH_OUT", pidFile)

	prelaunch(t.Context(), &runtimeEnv{profileDirs: dir}, "demo")

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid sleep PID %q", data)
	}
	t.Cleanup(func() {
		if proc.Probe(pid) == proc.Alive {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	// DrainGroup sends SIGKILL; the kernel may not have reaped sleep yet.
	deadline := time.Now().Add(prelaunchGrace)
	for proc.Probe(pid) != proc.Gone {
		if !time.Now().Before(deadline) {
			t.Fatalf("sleep pid %d survived normal prelaunch exit", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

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
		prelaunch(t.Context(), l.runtimeEnv(), "demo")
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
		const hookTimeout = 1500 * time.Millisecond
		const grace = 300 * time.Millisecond
		pidFile := filepath.Join(dir, "pid")
		t.Setenv("CCMORPH_TEST_PRELAUNCH_MODE", "ignore-alrm")
		t.Setenv("CCMORPH_TEST_PRELAUNCH_OUT", pidFile)
		parent := t.Context()
		ctx, expire := context.WithCancel(parent)
		defer expire()
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		cmd := prelaunchCommand(ctx, parent, exe, cwd, filepath.Join(l.profileDirs, "demo"), grace)
		var stderr lockedBuffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		reaped := make(chan struct{})
		go func() {
			defer close(reaped)
			done <- cmd.Wait()
		}()
		defer func() {
			_ = cmd.Process.Kill()
			<-reaped
		}()

		// The child publishes its PID only after installing SIGALRM ignore.
		// Race binary startup does not count toward timeout or grace.
		pid := waitForPIDFile(t, pidFile, done, &stderr)
		if pid != cmd.Process.Pid {
			t.Fatalf("ready PID = %d, want %d", pid, cmd.Process.Pid)
		}
		start := time.Now()
		timer := time.AfterFunc(hookTimeout, expire)
		defer timer.Stop()
		select {
		case err = <-done:
		case <-time.After(prelaunchTimeout):
			t.Fatalf("ready hook did not exit after timeout and grace: %s", stderr.String())
		}
		elapsed := time.Since(start)
		assertSignaled(t, err, syscall.SIGKILL, stderr.String())
		if want := hookTimeout + grace; elapsed < want {
			t.Fatalf("hook exited after %v, before the timeout and grace period (%v)", elapsed, want)
		}
	})
}
