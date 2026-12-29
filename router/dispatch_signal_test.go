package router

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

func TestDispatchSignalHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_ROUTER_DISPATCH_SIGNAL") != "1" {
		return
	}
	var out, errw bytes.Buffer
	code := Main([]string{"dispatch", "--profile", "alpha", "--model", "alpha", "--effort", "medium", "ping"}, strings.NewReader(""), &out, &errw, nil)
	os.Exit(code)
}

func TestDispatchStopsWorkerProcessGroupOnSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			readyFile := filepath.Join(t.TempDir(), "worker.pid")
			childFile := readyFile + ".child"
			body := "sleep 300 &\n" +
				"echo $! > " + strconv.Quote(childFile) + "\n" +
				"echo $$ > " + strconv.Quote(readyFile) + "\n" +
				"wait\n"
			e := worker(t, Config{}, body)

			cmd := exec.Command(os.Args[0], "-test.run=^TestDispatchSignalHelper$")
			cmd.Env = append(os.Environ(),
				"CCMORPH_TEST_ROUTER_DISPATCH_SIGNAL=1",
				"HOME="+e.home,
				"CCMORPH_DIR="+e.state,
				"PATH="+e.root+string(os.PathListSeparator)+os.Getenv("PATH"),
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

			workerPID := waitForRouterPIDFile(t, readyFile, 5*time.Second)
			childPID := waitForRouterPIDFile(t, childFile, 5*time.Second)

			if err := syscall.Kill(cmd.Process.Pid, sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("expected non-zero exit on %v", sig)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("router dispatch hung after %v", sig)
			}

			waitForRouterProcessGone(t, workerPID, "worker", sig)
			waitForRouterProcessGone(t, childPID, "worker grandchild", sig)
		})
	}
}

func waitForRouterPIDFile(t *testing.T, path string, timeout time.Duration) int {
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

func waitForRouterProcessGone(t *testing.T, pid int, label string, sig syscall.Signal) {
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
