package adapter

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRunCommandDoesNotWaitOnInheritedOutputDescriptor is the direct surface
// of the broken-route regression: a short command spawns a helper that
// inherits stdout/stderr and exits. runCommand must return on the direct
// child's exit without waiting for the helper's inherited descriptors.
func TestRunCommandDoesNotWaitOnInheritedOutputDescriptor(t *testing.T) {
	helper := t.TempDir()
	pidPath := filepath.Join(helper, "helper.pid")
	script := fmt.Sprintf(
		"sleep 30 &\nprintf '%%s\\n' \"$!\" > %q\nprintf 'child-done\\n'\nprintf 'child-err\\n' >&2\nexit 0\n",
		pidPath)
	killHelper := func() {
		b, err := os.ReadFile(pidPath)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	defer killHelper()

	type result struct {
		out, errText string
		code         int
		elapsed      time.Duration
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		out, errText, code := runCommand(5*time.Second, exec.Command("/bin/sh", "-c", script))
		done <- result{out, errText, code, time.Since(start)}
	}()
	var got result
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		killHelper()
		got = <-done
		t.Fatalf("runCommand waited %s for a helper holding the output pipe; direct child had exited", got.elapsed)
	}
	killHelper()
	if got.elapsed > time.Second {
		t.Fatalf("runCommand took %s, want prompt return despite inherited output descriptor", got.elapsed)
	}
	if got.code != 0 {
		t.Fatalf("runCommand exit = %d, want 0 (out=%q err=%q)", got.code, got.out, got.errText)
	}
	if strings.TrimSpace(got.out) != "child-done" {
		t.Fatalf("stdout = %q, want child-done", got.out)
	}
	if strings.TrimSpace(got.errText) != "child-err" {
		t.Fatalf("stderr = %q, want child-err", got.errText)
	}
}

// TestRunCommandTimeoutDoesNotWaitOnInheritedOutputDescriptor covers the
// timeout branch: killing the direct child cannot unblock os/exec's copy pipe
// while a helper retains it, so the timeout path must still return once
// StartCommand's own drain is closed.
func TestRunCommandTimeoutDoesNotWaitOnInheritedOutputDescriptor(t *testing.T) {
	helper := t.TempDir()
	pidPath := filepath.Join(helper, "helper.pid")
	script := fmt.Sprintf(
		"sleep 30 &\nprintf '%%s\\n' \"$!\" > %q\nprintf 'timeout-marker\\n'\nexec sleep 30\n",
		pidPath)
	killHelper := func() {
		b, err := os.ReadFile(pidPath)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	defer killHelper()

	done := make(chan struct {
		out, errText string
		code         int
		elapsed      time.Duration
	}, 1)
	start := time.Now()
	go func() {
		out, errText, code := runCommand(200*time.Millisecond, exec.Command("/bin/sh", "-c", script))
		done <- struct {
			out, errText string
			code         int
			elapsed      time.Duration
		}{out, errText, code, time.Since(start)}
	}()
	var got struct {
		out, errText string
		code         int
		elapsed      time.Duration
	}
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		killHelper()
		got = <-done
		t.Fatalf("runCommand timeout waited %s for a helper holding the output pipe", got.elapsed)
	}
	killHelper()
	if got.elapsed > time.Second {
		t.Fatalf("runCommand timeout took %s, want bounded prompt return", got.elapsed)
	}
	if got.code != -1 || got.errText != "timed out" {
		t.Fatalf("runCommand timeout = (%d, %q), want (-1, timed out)", got.code, got.errText)
	}
	if !strings.Contains(got.out, "timeout-marker") {
		t.Fatalf("stdout = %q, want timeout-marker captured before kill", got.out)
	}
}
