package rc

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

func TestResolveRouteSignalHelper(t *testing.T) {
	corePath := os.Getenv("CCMORPH_TEST_RC_SIGNAL_CORE")
	if corePath == "" {
		return
	}
	ctx, stop := launcherSignalContext()
	defer stop()
	if _, err := (&EnvSession{CorePath: corePath}).ResolveRoute(ctx, "p"); err == nil || ctx.Err() != context.Canceled {
		t.Fatalf("ResolveRoute error = %v, signal context error = %v; want failure from signal cancellation", err, ctx.Err())
	}
}

func TestResolveRouteCleansUpChildProcessGroupOnSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			root := t.TempDir()
			readyFile := filepath.Join(root, "ready")
			childFile := filepath.Join(root, "child")
			fakeCore := filepath.Join(root, "fake-core")
			script := "#!/bin/sh\n" +
				"sleep 300 &\n" +
				"echo $! > " + strconv.Quote(childFile) + "\n" +
				"echo $$ > " + strconv.Quote(readyFile) + "\n" +
				"wait\n"
			if err := os.WriteFile(fakeCore, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(os.Args[0], "-test.run=^TestResolveRouteSignalHelper$")
			cmd.Env = []string{"HOME=" + root, "PATH=" + os.Getenv("PATH"), "CCMORPH_TEST_RC_SIGNAL_CORE=" + fakeCore}
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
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

			corePID := waitForRCPIDFile(t, readyFile, hostGrace)
			childPID := waitForRCPIDFile(t, childFile, hostGrace)

			if err := syscall.Kill(cmd.Process.Pid, sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("ResolveRoute helper after %v: %v\n%s", sig, err, &output)
				}
			case <-time.After(hostGrace):
				t.Fatalf("ResolveRoute hung after %v", sig)
			}

			waitForRCProcessGone(t, corePID, "fake ccmorph-core", sig)
			waitForRCProcessGone(t, childPID, "fake bridge child", sig)
		})
	}
}

func waitForRCPIDFile(t *testing.T, path string, timeout time.Duration) int {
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

func waitForRCProcessGone(t *testing.T, pid int, label string, sig syscall.Signal) {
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
