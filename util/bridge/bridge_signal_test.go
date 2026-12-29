package bridge

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func TestBridgeStartBannerSignalHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_BRIDGE_BANNER_SIGNAL") != "1" {
		return
	}
	readyFile := os.Getenv("CCMORPH_TEST_READY_FILE")
	authDir := os.Getenv("CCMORPH_TEST_AUTH_DIR")
	logPath := os.Getenv("CCMORPH_TEST_LOG_PATH")
	hooks := GatewayHooks{
		Banner: func(ctx context.Context, _ string) string {
			cmd := exec.CommandContext(ctx, "sh", "-c", `sleep 300 & echo $! > "$1"; wait`, "_", readyFile+".child")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
			cmd.WaitDelay = time.Second
			if err := cmd.Start(); err != nil {
				return ""
			}
			_ = os.WriteFile(readyFile, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600)
			_ = cmd.Wait()
			if ctx.Err() != nil && cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			return ""
		},
	}
	var out, errw bytes.Buffer
	rc := NewBridgeStartVerb(hooks)([]string{"p", "/bin/true", authDir, logPath}, nil, &out, &errw)
	os.Exit(rc)
}

func TestBridgeStartCleansUpTempDirAndBannerChildOnAllFourSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			root := t.TempDir()
			tmpRoot := filepath.Join(root, "tmp")
			authDir := filepath.Join(root, "state", "auth", "p")
			if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(authDir, 0o700); err != nil {
				t.Fatal(err)
			}
			readyFile := filepath.Join(root, "ready")
			logPath := filepath.Join(root, "bridge.log")

			cmd := exec.Command(os.Args[0], "-test.run=^TestBridgeStartBannerSignalHelper$")
			cmd.Env = append(os.Environ(),
				"CCMORPH_TEST_BRIDGE_BANNER_SIGNAL=1",
				"CCMORPH_TEST_READY_FILE="+readyFile,
				"CCMORPH_TEST_AUTH_DIR="+authDir,
				"CCMORPH_TEST_LOG_PATH="+logPath,
				"TMPDIR="+tmpRoot,
			)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			reaped := make(chan struct{})
			go func() {
				defer close(reaped)
				done <- cmd.Wait()
			}()
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-reaped
			})

			bannerPID := waitForPIDFile(t, readyFile, 5*time.Second)
			childPID := waitForPIDFile(t, readyFile+".child", 5*time.Second)

			if err := syscall.Kill(cmd.Process.Pid, sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("expected non-zero exit on %v", sig)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("bridgeStart hung after %v during banner read", sig)
			}

			entries, err := os.ReadDir(tmpRoot)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Fatalf("temp dir leaked after %v: %v", sig, names)
			}
			waitForProcessGone(t, bannerPID, "banner shell", sig)
			waitForProcessGone(t, childPID, "banner grandchild", sig)
		})
	}
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PID file %s", path)
	return 0
}

func waitForProcessGone(t *testing.T, pid int, label string, sig syscall.Signal) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if proc.Probe(pid) == proc.Gone {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("%s pid %d still alive after %v", label, pid, sig)
}

func TestBridgeDrainsDriverGroupAudit20D3(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tail  string
		ready bool
	}{
		{name: "stop after handoff", tail: "wait", ready: true},
		{name: "driver exits before readiness", tail: "exit 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pidFile := filepath.Join(dir, "helper.pid")
			cmd := exec.Command("sh", "-c", `
trap '' TERM
sleep 60 &
printf '%s\n' "$!" > "$1"
`+tc.tail, "_", pidFile)
			t.Cleanup(func() {
				if cmd.Process != nil {
					proc.DrainGroup(cmd.Process.Pid, 0)
				}
			})

			var out, errw bytes.Buffer
			b, ok, err := AcquireBridge(context.Background(), dir, "p", "", func() (string, string, string, string, bool) {
				rc := serveBridge("p", cmd, 1, "key", dir, filepath.Join(dir, "bridge.log"), StopWaitBudget,
					make(chan os.Signal), func() bool {
						_, err := os.Stat(pidFile)
						return tc.ready && err == nil
					}, func(pid int) { bridgeStop(pid, "", "") }, &out, &errw)
				if rc != 0 {
					return "", "", "", "", false
				}
				return strconv.Itoa(cmd.Process.Pid), "1", "key", dir, true
			})
			helperPID := waitForPIDFile(t, pidFile, time.Second)
			if tc.ready {
				if !ok || err != nil {
					t.Fatalf("AcquireBridge: ok=%v, err=%v, stderr=%s", ok, err, &errw)
				}
				defer b.ReleaseContext(t.Context(), "")
				bridgeStop(cmd.Process.Pid, "", "")
			} else if ok || err != ErrBridgeNotStarted || !strings.Contains(errw.String(), "exited before becoming ready") {
				t.Fatalf("AcquireBridge: ok=%v, err=%v, stderr=%s; want driver exit before readiness", ok, err, &errw)
			}
			waitForProcessGone(t, cmd.Process.Pid, "bridge driver", syscall.SIGKILL)
			waitForProcessGone(t, helperPID, "bridge helper", syscall.SIGKILL)
		})
	}
}

func TestBinaryFileVersionKillsDescendantsAfterSuccessfulExit(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "core")
	pidFile := bin + ".pid"
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
sleep 60 </dev/null >/dev/null 2>&1 &
printf '%s\n' "$!" > "$0.pid"
printf 'ccmorph 1.2.3\n'
`), 0o700); err != nil {
		t.Fatal(err)
	}
	version := BinaryFileVersion(bin)
	pid := waitForPIDFile(t, pidFile, time.Second)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if version != "1.2.3" {
		t.Errorf("BinaryFileVersion = %q, want 1.2.3", version)
	}
	waitForProcessGone(t, pid, "version probe descendant", syscall.SIGKILL)
}
