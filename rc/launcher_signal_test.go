package rc

import (
	"bytes"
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

func TestPrintRouteEnvSignalHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_RC_PRINT_ENV_SIGNAL") != "1" {
		return
	}
	var out, errw bytes.Buffer
	ctx, stop := launcherSignalContext()
	defer stop()
	rt, err := nativeRuntime("", &out, &errw)
	if err != nil {
		os.Exit(RefusalExitCode)
	}
	rt.CorePath = os.Getenv("CCMORPH_TEST_FAKE_CORE")
	if err := execPrintEnv(ctx, NewEnvSession(rt), []string{"--print-route-env", "p"}, &out); err != nil {
		os.Exit(RefusalExitCode)
	}
	os.Exit(0)
}

func TestPrintRouteEnvCleansUpChildProcessGroupOnSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			if err := os.MkdirAll(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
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

			cmd := exec.Command(os.Args[0], "-test.run=^TestPrintRouteEnvSignalHelper$")
			cmd.Env = append(os.Environ(),
				"CCMORPH_TEST_RC_PRINT_ENV_SIGNAL=1",
				"CCMORPH_TEST_FAKE_CORE="+fakeCore,
				"CCMORPH_STATE_DIR="+stateDir,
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

			corePID := waitForRCPIDFile(t, readyFile, 5*time.Second)
			childPID := waitForRCPIDFile(t, childFile, 5*time.Second)

			if err := syscall.Kill(cmd.Process.Pid, sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("expected non-zero exit on %v", sig)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("rc --print-route-env hung after %v", sig)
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
