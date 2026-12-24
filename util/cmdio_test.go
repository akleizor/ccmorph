package util

import (
	"bytes"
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

func TestStartCommandInheritedDescriptorDoesNotBlockWaitOrDrain(t *testing.T) {
	helper := t.TempDir()
	pidPath := filepath.Join(helper, "helper.pid")
	script := fmt.Sprintf(
		"sleep 30 &\nprintf '%%s\\n' \"$!\" > %q\nprintf 'out-line\\n'\nprintf 'err-line\\n' >&2\nexit 0\n",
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

	cmd := exec.Command("/bin/sh", "-c", script)
	var out, errb bytes.Buffer
	pipes, err := StartCommand(cmd, &out, &errb)
	if err != nil {
		t.Fatalf("StartCommand: %v", err)
	}
	waited := make(chan error, 1)
	start := time.Now()
	go func() { waited <- cmd.Wait() }()
	var werr error
	select {
	case werr = <-waited:
	case <-time.After(2 * time.Second):
		killHelper()
		werr = <-waited
		t.Fatalf("cmd.Wait waited %s while a helper held the inherited pipe", time.Since(start))
	}
	if werr != nil {
		t.Fatalf("cmd.Wait: %v", werr)
	}
	b, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("helper pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("helper pid = %q, %v", b, err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("helper pid %d is not alive before drain; scenario did not hold the descriptor: %v", pid, err)
	}
	drainStart := time.Now()
	pipes.Drain(CmdPipeDrainGrace)
	if elapsed := time.Since(drainStart); elapsed > time.Second {
		t.Fatalf("Drain took %s despite bounded grace %s", elapsed, CmdPipeDrainGrace)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		// Still alive: Drain must not have waited for the helper.
	} else if err != nil {
		t.Fatalf("helper died during drain before cleanup: %v", err)
	}
	if !strings.Contains(out.String(), "out-line") {
		t.Fatalf("stdout = %q, want out-line", out.String())
	}
	if !strings.Contains(errb.String(), "err-line") {
		t.Fatalf("stderr = %q, want err-line", errb.String())
	}
}

func TestStartCommandDrainsNormalOutputAndDirectFile(t *testing.T) {
	var out, errb bytes.Buffer
	cmd := exec.Command("/bin/sh", "-c", "printf 'hello-out\\n'; printf 'hello-err\\n' >&2")
	pipes, err := StartCommand(cmd, &out, &errb)
	if err != nil {
		t.Fatalf("StartCommand: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	pipes.Drain(CmdPipeDrainGrace)
	if out.String() != "hello-out\n" || errb.String() != "hello-err\n" {
		t.Fatalf("output = (%q, %q), want (hello-out, hello-err)", out.String(), errb.String())
	}

	path := filepath.Join(t.TempDir(), "direct.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("/bin/sh", "-c", "printf 'direct-out\\n'; printf 'direct-err\\n' >&2")
	pipes, err = StartCommand(cmd, f, f)
	if err != nil {
		f.Close()
		t.Fatalf("StartCommand direct file: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		f.Close()
		t.Fatalf("Wait direct: %v", err)
	}
	pipes.Drain(CmdPipeDrainGrace)
	f.Close()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "direct-out") || !strings.Contains(string(b), "direct-err") {
		t.Fatalf("direct file log = %q, want both streams", b)
	}
}

func TestStartCommandCombinedOrderAndDrain(t *testing.T) {
	var combined bytes.Buffer
	cmd := exec.Command("/bin/sh", "-c", "printf 'combined-out\\n'; printf 'combined-err\\n' >&2")
	pipes, err := StartCommandCombined(cmd, &combined)
	if err != nil {
		t.Fatalf("StartCommandCombined: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	pipes.Drain(CmdPipeDrainGrace)
	if !strings.Contains(combined.String(), "combined-out") || !strings.Contains(combined.String(), "combined-err") {
		t.Fatalf("combined output = %q, want both streams", combined.String())
	}
}

func TestRunCommandOutputCapturesAndBounds(t *testing.T) {
	var errb bytes.Buffer
	cmd := exec.Command("/bin/sh", "-c", "printf 'run-out\\n'; printf 'run-err\\n' >&2")
	out, err := RunCommandOutput(cmd, &errb)
	if err != nil {
		t.Fatalf("RunCommandOutput: %v", err)
	}
	if string(out) != "run-out\n" {
		t.Fatalf("stdout = %q, want run-out", out)
	}
	if !strings.Contains(errb.String(), "run-err") {
		t.Fatalf("stderr = %q, want run-err", errb.String())
	}
}
